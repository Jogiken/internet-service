// Package controller implements the PBA allocation control-plane logic that
// used to live directly in cmd/pba-manager/main.go: claim/finalize/release
// of port-block leases, request_id idempotency caching, and reconcile
// against the agent's view of active VICI SAs.
//
// It is deliberately independent of nftables and VICI (see
// docs/containerization-migration.md §10 Phase 1 item 2): those are agent
// concerns. The Controller talks to Redis (via internal/redisstore) and
// PostgreSQL (via internal/pglog) directly, and exposes both an in-process
// Go API (used by cmd/pba-manager's legacy allocate/release/reconcile/daemon
// subcommands) and an HTTP API (see http.go) consumed by pba-agent through
// internal/api.Client.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"jogiken.com/internet/pba-manager/internal/allocator"
	"jogiken.com/internet/pba-manager/internal/api"
	"jogiken.com/internet/pba-manager/internal/config"
	poolmetrics "jogiken.com/internet/pba-manager/internal/metrics/pool"
	"jogiken.com/internet/pba-manager/internal/pglog"
	"jogiken.com/internet/pba-manager/internal/redisstore"
)

// ErrAllocationInProgress is returned when a concurrent allocate for the
// same VPN IP is still mid-flight (claimed but not yet finalized). Callers
// should treat this as retryable (HTTP 409 at the API layer).
var ErrAllocationInProgress = errors.New("allocation already in progress for this vpn_ip")

// ValidationError wraps an input validation failure. The HTTP layer maps it
// to 400 Bad Request.
type ValidationError struct{ Err error }

func (e *ValidationError) Error() string { return e.Err.Error() }
func (e *ValidationError) Unwrap() error { return e.Err }

func invalid(format string, a ...interface{}) error {
	return &ValidationError{Err: fmt.Errorf(format, a...)}
}

// redisStore is the subset of *redisstore.Store the controller depends on.
// It exists so tests can substitute a fake without a real Redis server.
type redisStore interface {
	ClaimLease(ctx context.Context, vpnIP, username, clientIP string) (redisstore.Lease, bool, error)
	AbortClaim(ctx context.Context, vpnIP string) error
	FinalizeLease(ctx context.Context, l redisstore.Lease) error
	GetLease(ctx context.Context, vpnIP string) (redisstore.Lease, error)
	ConditionalDeleteLease(ctx context.Context, vpnIP string, generation int64) (int, error)
	ReturnSlots(ctx context.Context, ip string, portStart, portEnd int) error
	SetUserVPN(ctx context.Context, username, vpnIP string) error
	DeleteUserVPN(ctx context.Context, username string) error
	ListAllLeases(ctx context.Context) ([]redisstore.Lease, error)
	FreeRatio(ctx context.Context) (float64, error)
	AllocSlots(ctx context.Context, n int) (ip string, portStart, portEnd int, err error)
	ActiveLeaseCount(ctx context.Context) (int, error)
	InitPools(ctx context.Context) error
	GetCachedResponse(ctx context.Context, requestID string) ([]byte, bool, error)
	SetCachedResponse(ctx context.Context, requestID string, data []byte) error
}

// pgStore is the subset of *pglog.PGLog the controller depends on.
type pgStore interface {
	InsertSession(ctx context.Context, s pglog.Session) (int64, error)
	CloseSession(ctx context.Context, id int64) error
	ListOpenSessions(ctx context.Context) ([]pglog.OpenSession, error)
}

// Controller holds allocation state and dependencies. It is safe for
// concurrent use; all cross-step atomicity is provided by Redis Lua scripts
// in internal/redisstore, not by in-process locking.
type Controller struct {
	store redisStore
	pg    pgStore
	cfg   *config.Config
	token string
}

// New builds a Controller. token is the bearer token required by the HTTP
// API (see http.go); it is ignored by the in-process Allocate/Release/
// Reconcile methods, so callers that only need in-process access (e.g. the
// legacy `daemon`/`allocate`/`release`/`reconcile` CLI subcommands) may pass
// an empty string.
func New(store *redisstore.Store, pg *pglog.PGLog, cfg *config.Config, token string) *Controller {
	return &Controller{store: store, pg: pg, cfg: cfg, token: token}
}

// ---------- validation ----------

func validateAllocateRequest(req api.AllocateRequest) error {
	if strings.TrimSpace(req.Username) == "" {
		return invalid("username is required")
	}
	if len(req.Username) > 253 {
		return invalid("username too long (max 253 bytes)")
	}
	if net.ParseIP(req.VpnIP) == nil {
		return invalid("vpn_ip is not a valid IP address")
	}
	if req.ClientIP != "" && net.ParseIP(req.ClientIP) == nil {
		return invalid("client_ip is not a valid IP address")
	}
	if strings.TrimSpace(req.RequestID) == "" {
		return invalid("request_id is required")
	}
	return nil
}

func validateReleaseRequest(req api.ReleaseRequest) error {
	if net.ParseIP(req.VpnIP) == nil {
		return invalid("vpn_ip is not a valid IP address")
	}
	if strings.TrimSpace(req.RequestID) == "" {
		return invalid("request_id is required")
	}
	if req.Generation < 0 {
		return invalid("generation must be >= 0")
	}
	return nil
}

// ---------- conversions ----------

func toAPILease(l redisstore.Lease) api.Lease {
	return api.Lease{
		Username:    l.Username,
		VpnIP:       l.VpnIP,
		PublicIP:    l.PublicIP,
		PortStart:   l.PortStart,
		PortEnd:     l.PortEnd,
		ClientIP:    l.ClientIP,
		PgSessionID: l.PgSessionID,
		ConnectedAt: l.ConnectedAt,
		Generation:  l.Generation,
	}
}

func toAPILeases(leases []redisstore.Lease) []api.Lease {
	out := make([]api.Lease, 0, len(leases))
	for _, l := range leases {
		out = append(out, toAPILease(l))
	}
	return out
}

// ---------- idempotency cache ----------

const idempotencyLogPrefix = "controller: idempotency cache"

func (c *Controller) getCached(ctx context.Context, requestID string, out interface{}) bool {
	if requestID == "" {
		return false
	}
	data, ok, err := c.store.GetCachedResponse(ctx, requestID)
	if err != nil {
		log.Printf("WARNING: %s get %s: %v", idempotencyLogPrefix, requestID, err)
		return false
	}
	if !ok {
		return false
	}
	if err := json.Unmarshal(data, out); err != nil {
		log.Printf("WARNING: %s unmarshal %s: %v", idempotencyLogPrefix, requestID, err)
		return false
	}
	return true
}

func (c *Controller) setCached(ctx context.Context, requestID string, v interface{}) {
	if requestID == "" {
		return
	}
	data, err := json.Marshal(v)
	if err != nil {
		log.Printf("WARNING: %s marshal %s: %v", idempotencyLogPrefix, requestID, err)
		return
	}
	if err := c.store.SetCachedResponse(ctx, requestID, data); err != nil {
		log.Printf("WARNING: %s set %s: %v", idempotencyLogPrefix, requestID, err)
	}
}

// ---------- allocate ----------

// Allocate claims a port block for req.VpnIP, or returns the existing lease
// if one is already active (idempotent per §5). Concurrent allocate calls
// for the same VPN IP that lose the claim race return the winner's lease;
// calls that race a still-in-flight (not yet finalized) claim return
// ErrAllocationInProgress.
func (c *Controller) Allocate(ctx context.Context, req api.AllocateRequest) (api.Lease, error) {
	if err := validateAllocateRequest(req); err != nil {
		return api.Lease{}, err
	}

	var cached api.Lease
	if c.getCached(ctx, req.RequestID, &cached) {
		return cached, nil
	}

	claimed, isNew, err := c.store.ClaimLease(ctx, req.VpnIP, req.Username, req.ClientIP)
	if err != nil {
		return api.Lease{}, fmt.Errorf("claim %s: %w", req.VpnIP, err)
	}
	if !isNew {
		if claimed.Status == redisstore.StatusPending {
			return api.Lease{}, ErrAllocationInProgress
		}
		lease := toAPILease(claimed)
		c.setCached(ctx, req.RequestID, lease)
		log.Printf("audit: allocate request_id=%s username=%s vpn_ip=%s -> existing lease %s:%d-%d gen=%d",
			req.RequestID, req.Username, req.VpnIP, lease.PublicIP, lease.PortStart, lease.PortEnd, lease.Generation)
		return lease, nil
	}

	generation := claimed.Generation
	lease, err := c.completeAllocation(ctx, req, generation)
	if err != nil {
		if abortErr := c.store.AbortClaim(ctx, req.VpnIP); abortErr != nil {
			log.Printf("WARNING: abort claim %s after allocate failure: %v", req.VpnIP, abortErr)
		}
		return api.Lease{}, err
	}

	poolmetrics.AllocationsTotal.Inc()
	poolmetrics.ActiveLeases.Inc()

	resp := toAPILease(lease)
	c.setCached(ctx, req.RequestID, resp)
	log.Printf("audit: allocate request_id=%s username=%s vpn_ip=%s -> %s:%d-%d gen=%d",
		req.RequestID, req.Username, req.VpnIP, lease.PublicIP, lease.PortStart, lease.PortEnd, generation)
	return resp, nil
}

// completeAllocation performs the slot-alloc + PG insert + finalize
// sequence for a freshly claimed (pending) lease. On any failure it
// compensates what it already did (PG close / slot return) but leaves the
// pending claim itself for the caller to abort.
func (c *Controller) completeAllocation(ctx context.Context, req api.AllocateRequest, generation int64) (redisstore.Lease, error) {
	freeRatio, err := c.store.FreeRatio(ctx)
	if err != nil {
		return redisstore.Lease{}, fmt.Errorf("free ratio: %w", err)
	}
	n := allocator.DetermineN(freeRatio, c.cfg.AdaptiveTiers, c.cfg.MinSlotSize)

	pubIP, portStart, portEnd, err := c.store.AllocSlots(ctx, n)
	if err != nil {
		return redisstore.Lease{}, fmt.Errorf("alloc slots: %w", err)
	}

	now := time.Now().UTC()
	sessionID, err := c.pg.InsertSession(ctx, pglog.Session{
		Username:    req.Username,
		VpnIP:       req.VpnIP,
		PublicIP:    pubIP,
		PortStart:   portStart,
		PortEnd:     portEnd,
		ClientIP:    req.ClientIP,
		ConnectedAt: now,
	})
	if err != nil {
		if retErr := c.store.ReturnSlots(ctx, pubIP, portStart, portEnd); retErr != nil {
			log.Printf("WARNING: return slots after PG insert error: %v", retErr)
		}
		return redisstore.Lease{}, fmt.Errorf("insert session: %w", err)
	}

	lease := redisstore.Lease{
		Username:    req.Username,
		VpnIP:       req.VpnIP,
		PublicIP:    pubIP,
		PortStart:   portStart,
		PortEnd:     portEnd,
		ClientIP:    req.ClientIP,
		PgSessionID: sessionID,
		ConnectedAt: now,
		Generation:  generation,
	}
	if err := c.store.FinalizeLease(ctx, lease); err != nil {
		if clErr := c.pg.CloseSession(ctx, sessionID); clErr != nil {
			log.Printf("WARNING: close PG session %d after Redis finalize error: %v", sessionID, clErr)
		}
		if retErr := c.store.ReturnSlots(ctx, pubIP, portStart, portEnd); retErr != nil {
			log.Printf("WARNING: return slots after Redis finalize error: %v", retErr)
		}
		return redisstore.Lease{}, fmt.Errorf("finalize lease: %w", err)
	}
	if err := c.store.SetUserVPN(ctx, req.Username, req.VpnIP); err != nil {
		log.Printf("WARNING: set user->vpn mapping for %s: %v", req.Username, err)
	}
	return lease, nil
}

// ---------- release ----------

type releaseCacheEntry struct {
	Done bool `json:"done"`
}

// Release releases the lease for req.VpnIP if req.Generation matches its
// current generation (or is 0, meaning unconditional - used by reconcile).
// A generation mismatch is treated as a stale, already-superseded request
// and is a no-op, not an error (§5/§12): it must never delete a newer lease.
func (c *Controller) Release(ctx context.Context, req api.ReleaseRequest) error {
	if err := validateReleaseRequest(req); err != nil {
		return err
	}

	var cached releaseCacheEntry
	if c.getCached(ctx, req.RequestID, &cached) {
		return nil
	}

	lease, err := c.store.GetLease(ctx, req.VpnIP)
	if err != nil {
		// No lease at all: already released, idempotent no-op.
		c.setCached(ctx, req.RequestID, releaseCacheEntry{Done: true})
		return nil
	}

	result, err := c.store.ConditionalDeleteLease(ctx, req.VpnIP, req.Generation)
	if err != nil {
		return fmt.Errorf("conditional delete %s: %w", req.VpnIP, err)
	}

	switch result {
	case 1:
		if clErr := c.pg.CloseSession(ctx, lease.PgSessionID); clErr != nil {
			log.Printf("WARNING: PG close session %d failed (abuse log may be incomplete): %v", lease.PgSessionID, clErr)
		}
		if retErr := c.store.ReturnSlots(ctx, lease.PublicIP, lease.PortStart, lease.PortEnd); retErr != nil {
			log.Printf("WARNING: return slots %s: %v", req.VpnIP, retErr)
		}
		if delErr := c.store.DeleteUserVPN(ctx, lease.Username); delErr != nil {
			log.Printf("WARNING: delete user->vpn %s: %v", lease.Username, delErr)
		}
		poolmetrics.ReleasesTotal.Inc()
		poolmetrics.ActiveLeases.Dec()
	case -1:
		log.Printf("release: generation mismatch for %s (request generation=%d, current=%d); ignoring stale release",
			req.VpnIP, req.Generation, lease.Generation)
	case 0:
		// Already gone (race with another release/reconcile). No-op.
	}

	c.setCached(ctx, req.RequestID, releaseCacheEntry{Done: true})
	log.Printf("audit: release request_id=%s vpn_ip=%s generation=%d result=%d", req.RequestID, req.VpnIP, req.Generation, result)
	return nil
}

// ---------- reconcile ----------

// Reconcile brings Redis/PostgreSQL state in line with activeSAs, the
// agent's current snapshot of active VICI IKE SAs:
//
//   - leases with no corresponding active SA are released unconditionally
//   - active SAs with no corresponding lease are allocated
//   - PG sessions left open with no active lease at all (half-open state
//     from a crash between InsertSession and FinalizeLease) are closed and
//     their ports returned to the pool
//
// It returns the resulting active lease set and updates pool metrics.
func (c *Controller) Reconcile(ctx context.Context, activeSAs []api.SAInfo) ([]api.Lease, error) {
	activeVPNIPs := make(map[string]api.SAInfo, len(activeSAs))
	for _, sa := range activeSAs {
		activeVPNIPs[sa.VpnIP] = sa
	}

	leases, err := c.store.ListAllLeases(ctx)
	if err != nil {
		return nil, fmt.Errorf("list leases: %w", err)
	}

	for _, l := range leases {
		if _, ok := activeVPNIPs[l.VpnIP]; ok {
			continue
		}
		log.Printf("reconcile: releasing stale lease for %s (%s)", l.VpnIP, l.Username)
		result, err := c.store.ConditionalDeleteLease(ctx, l.VpnIP, 0)
		if err != nil {
			log.Printf("WARNING: reconcile delete lease %s: %v", l.VpnIP, err)
			continue
		}
		if result != 1 {
			continue
		}
		if err := c.pg.CloseSession(ctx, l.PgSessionID); err != nil {
			log.Printf("WARNING: PG close session %d: %v", l.PgSessionID, err)
		}
		if err := c.store.ReturnSlots(ctx, l.PublicIP, l.PortStart, l.PortEnd); err != nil {
			log.Printf("WARNING: return slots %s: %v", l.VpnIP, err)
		}
		if err := c.store.DeleteUserVPN(ctx, l.Username); err != nil {
			log.Printf("WARNING: delete user %s: %v", l.Username, err)
		}
		poolmetrics.ReleasesTotal.Inc()
		poolmetrics.ActiveLeases.Dec()
	}

	leaseByVPN := make(map[string]redisstore.Lease, len(leases))
	for _, l := range leases {
		leaseByVPN[l.VpnIP] = l
	}

	for vpnIP, sa := range activeVPNIPs {
		if _, ok := leaseByVPN[vpnIP]; ok {
			continue
		}
		log.Printf("reconcile: allocating missing lease for %s (%s)", vpnIP, sa.Username)
		reqID := ""
		if sa.IKEUniqueID != "" {
			reqID = "reconcile:" + sa.IKEUniqueID
		}
		if _, err := c.Allocate(ctx, api.AllocateRequest{
			Username: sa.Username, VpnIP: vpnIP, ClientIP: sa.ClientIP, RequestID: reqID,
		}); err != nil {
			log.Printf("WARNING: reconcile allocate %s: %v", vpnIP, err)
		}
	}

	finalLeases, err := c.store.ListAllLeases(ctx)
	if err != nil {
		return nil, fmt.Errorf("reload leases: %w", err)
	}

	c.repairOrphanedPGSessions(ctx, finalLeases)

	if freeRatio, err := c.store.FreeRatio(ctx); err != nil {
		log.Printf("WARNING: reconcile free ratio: %v", err)
	} else {
		total := allocator.TotalSlots(c.cfg.PublicIPs, c.cfg.PortStart, c.cfg.PortEnd, c.cfg.MinSlotSize)
		poolmetrics.FreeRatio.Set(freeRatio)
		poolmetrics.TotalSlots.Set(float64(total))
		poolmetrics.FreeSlots.Set(freeRatio * float64(total))
	}
	poolmetrics.ActiveLeases.Set(float64(len(finalLeases)))

	log.Printf("reconcile: done (%d active leases)", len(finalLeases))
	return toAPILeases(finalLeases), nil
}

// repairOrphanedPGSessions closes PG sessions marked open that have no
// matching active Redis lease (matched by public_ip:port_start-port_end,
// since that tuple is unique to a lease's lifetime and is set atomically
// with the PG row it corresponds to). It returns their ports to the pool so
// they are not permanently stranded.
func (c *Controller) repairOrphanedPGSessions(ctx context.Context, finalLeases []redisstore.Lease) {
	activeRanges := make(map[string]bool, len(finalLeases))
	for _, l := range finalLeases {
		activeRanges[rangeKey(l.PublicIP, l.PortStart, l.PortEnd)] = true
	}

	openSessions, err := c.pg.ListOpenSessions(ctx)
	if err != nil {
		log.Printf("WARNING: reconcile list open PG sessions: %v", err)
		return
	}
	for _, os := range openSessions {
		key := rangeKey(os.PublicIP, os.PortStart, os.PortEnd)
		if activeRanges[key] {
			continue
		}
		log.Printf("reconcile: closing orphaned PG session %d (%s %s) with no active lease", os.ID, os.Username, key)
		if err := c.pg.CloseSession(ctx, os.ID); err != nil {
			log.Printf("WARNING: reconcile close orphan session %d: %v", os.ID, err)
			continue
		}
		if err := c.store.ReturnSlots(ctx, os.PublicIP, os.PortStart, os.PortEnd); err != nil {
			log.Printf("WARNING: reconcile return orphan slots %s: %v", key, err)
		}
	}
}

func rangeKey(publicIP string, portStart, portEnd int) string {
	return fmt.Sprintf("%s:%d-%d", publicIP, portStart, portEnd)
}

// ---------- leases (read-only) ----------

// ListLeases returns all currently active leases.
func (c *Controller) ListLeases(ctx context.Context) ([]api.Lease, error) {
	leases, err := c.store.ListAllLeases(ctx)
	if err != nil {
		return nil, err
	}
	return toAPILeases(leases), nil
}

// ---------- init pools ----------

// InitPools flushes and re-populates the Redis port pools. It is a
// package-level function (not a Controller method) because it only needs
// the Redis store, not PostgreSQL - callers such as `pba-manager init-redis`
// should not need a PostgreSQL connection just to (re)build the pool.
//
// Per §5, it refuses to run while any active lease exists unless force is
// true: re-initializing the pool out from under active leases would hand
// out already-in-use ports.
func InitPools(ctx context.Context, s *redisstore.Store, force bool) error {
	if !force {
		n, err := s.ActiveLeaseCount(ctx)
		if err != nil {
			return fmt.Errorf("check active leases: %w", err)
		}
		if shouldBlockInit(n, force) {
			return fmt.Errorf("refusing to init pools: %d active lease(s) exist (use --force to override)", n)
		}
	}
	return s.InitPools(ctx)
}

// shouldBlockInit is the pure guard predicate behind InitPools: refuse
// whenever active leases exist, unless force overrides it.
func shouldBlockInit(activeLeaseCount int, force bool) bool {
	return !force && activeLeaseCount > 0
}

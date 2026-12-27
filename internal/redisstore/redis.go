package redisstore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/redis/go-redis/v9"
	"jogiken.com/internet/pba-manager/internal/allocator"
	"jogiken.com/internet/pba-manager/internal/config"
)

var ErrPoolExhausted = errors.New("port pool exhausted")
var ErrMaintenance = errors.New("port pool maintenance in progress")
var ErrLeaseNotFound = errors.New("lease not found")

// pendingClaimTTL bounds how long a claimed-but-not-finalized lease can
// block further allocation attempts for the same VPN IP. If the controller
// crashes between ClaimLease and FinalizeLease/AbortClaim, the pending
// placeholder expires on its own instead of leaking forever. FinalizeLease
// calls PERSIST to remove this TTL once the lease becomes active.
const pendingClaimTTL = 30 * time.Second

// idempotencyTTL bounds how long a cached allocate/release response is kept
// for request_id-based retries (§5 of docs/containerization-migration.md).
const idempotencyTTL = 10 * time.Minute
const maintenanceTTL = 5 * time.Minute

// Lease statuses stored in the "status" hash field.
const (
	StatusPending = "pending"
	StatusActive  = "active"
)

type Lease struct {
	Username    string
	VpnIP       string
	PublicIP    string
	PortStart   int
	PortEnd     int
	ClientIP    string
	PgSessionID int64
	ConnectedAt time.Time
	// Generation is a monotonically increasing per-VPN-IP counter minted at
	// claim time. Release only takes effect when the caller-supplied
	// generation matches.
	Generation int64
	// Status is "pending" for a claimed-but-not-yet-finalized lease, or
	// "active" once FinalizeLease has populated the remaining fields. It is
	// internal bookkeeping and is not part of the api.Lease wire type.
	Status string
}

type Store struct {
	client *redis.Client
	cfg    *config.Config
}

func New(cfg *config.Config) (*Store, error) {
	c := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Addr,
		Username: cfg.Redis.Username,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &Store{client: c, cfg: cfg}, nil
}

func (s *Store) Close() error {
	return s.client.Close()
}

// InitPools flushes all pba:pool:* keys and re-populates them from scratch.
func (s *Store) InitPools(ctx context.Context, force bool) error {
	token := strconv.FormatInt(time.Now().UnixNano(), 10)
	locked, err := s.client.SetNX(ctx, "pba:maintenance:init", token, maintenanceTTL).Result()
	if err != nil {
		return fmt.Errorf("acquire pool maintenance lock: %w", err)
	}
	if !locked {
		return ErrMaintenance
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.client.Eval(releaseCtx, releaseMaintenanceLuaScript, []string{"pba:maintenance:init"}, token).Err()
	}()

	if !force {
		n, err := s.ActiveLeaseCount(ctx)
		if err != nil {
			return fmt.Errorf("check leases while maintenance lock held: %w", err)
		}
		if n > 0 {
			return fmt.Errorf("refusing to init pools: %d active or pending lease(s) exist", n)
		}
	}

	pipe := s.client.Pipeline()
	for _, ip := range s.cfg.PublicIPs {
		key := allocator.PoolKey(ip)
		pipe.Del(ctx, key)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("del pool keys: %w", err)
	}

	starts := allocator.SlotStarts(s.cfg.PortStart, s.cfg.PortEnd, s.cfg.MinSlotSize)
	for _, ip := range s.cfg.PublicIPs {
		key := allocator.PoolKey(ip)
		members := make([]redis.Z, len(starts))
		for i, ps := range starts {
			members[i] = redis.Z{Score: float64(ps), Member: strconv.Itoa(ps)}
		}
		if err := s.client.ZAdd(ctx, key, members...).Err(); err != nil {
			return fmt.Errorf("zadd pool %s: %w", ip, err)
		}
	}
	return nil
}

// FreeRatio returns the ratio of free slots to total slots.
func (s *Store) FreeRatio(ctx context.Context) (float64, error) {
	poolKeys := allocator.AllPoolKeys(s.cfg.PublicIPs)
	total := allocator.TotalSlots(s.cfg.PublicIPs, s.cfg.PortStart, s.cfg.PortEnd, s.cfg.MinSlotSize)
	if total == 0 {
		return 0, nil
	}
	pipe := s.client.Pipeline()
	cmds := make([]*redis.IntCmd, len(poolKeys))
	for i, k := range poolKeys {
		cmds[i] = pipe.ZCard(ctx, k)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, fmt.Errorf("zcard pipeline: %w", err)
	}
	var free int64
	for _, cmd := range cmds {
		free += cmd.Val()
	}
	return float64(free) / float64(total), nil
}

// AllocSlots tries to allocate N consecutive slots using the Lua script.
// It halves N on failure until N reaches 1; returns ErrPoolExhausted if
// no allocation is possible.
func (s *Store) AllocSlots(ctx context.Context, N int) (ip string, portStart, portEnd int, err error) {
	poolKeys := allocator.AllPoolKeys(s.cfg.PublicIPs)
	for n := N; n >= 1; n /= 2 {
		result, evalErr := s.client.Eval(ctx, allocator.AllocLuaScript, poolKeys,
			strconv.Itoa(n), strconv.Itoa(s.cfg.MinSlotSize)).Result()
		if evalErr != nil && !errors.Is(evalErr, redis.Nil) {
			return "", 0, 0, fmt.Errorf("alloc lua (N=%d): %w", n, evalErr)
		}
		if evalErr == nil && result != nil {
			parts, ok := result.([]interface{})
			if !ok || len(parts) != 3 {
				return "", 0, 0, fmt.Errorf("unexpected lua result format")
			}
			ipStr, _ := parts[0].(string)
			psStr, _ := parts[1].(string)
			peStr, _ := parts[2].(string)
			ps, _ := strconv.Atoi(psStr)
			pe, _ := strconv.Atoi(peStr)
			return ipStr, ps, pe, nil
		}
	}
	return "", 0, 0, ErrPoolExhausted
}

// ReturnSlots returns a contiguous port range back to the pool.
func (s *Store) ReturnSlots(ctx context.Context, ip string, portStart, portEnd int) error {
	if err := s.validatePoolRange(ip, portStart, portEnd); err != nil {
		return err
	}
	key := allocator.PoolKey(ip)
	slotSize := s.cfg.MinSlotSize
	var members []redis.Z
	for p := portStart; p <= portEnd; p += slotSize {
		members = append(members, redis.Z{Score: float64(p), Member: strconv.Itoa(p)})
	}
	if err := s.client.ZAdd(ctx, key, members...).Err(); err != nil {
		return fmt.Errorf("zadd return slots %s %d-%d: %w", ip, portStart, portEnd, err)
	}
	return nil
}

func leaseKey(vpnIP string) string    { return "pba:lease:vpn:" + vpnIP }
func genKey(vpnIP string) string      { return "pba:gen:" + vpnIP }
func userKey(username string) string  { return "pba:user:" + username }
func idemKey(requestID string) string { return "pba:idem:" + requestID }

const deleteUserVPNLuaScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
`

const releaseMaintenanceLuaScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
`

// ClaimLuaScript atomically claims the lease slot for a VPN IP.
//
// KEYS[1] = lease hash key (pba:lease:vpn:<ip>)
// KEYS[2] = generation counter key (pba:gen:<vpn_ip>)
// KEYS[3] = pool maintenance lock key
// ARGV[1] = username
// ARGV[2] = vpn_ip
// ARGV[3] = client_ip
// ARGV[4] = connected_at (RFC3339, used as the placeholder timestamp)
// ARGV[5] = pending claim TTL in milliseconds
//
// If the lease hash does not yet exist, it is created with status "pending"
// and a freshly minted generation (via INCR), and returns {"new", "<gen>"}.
// A TTL is set so that a crash between claim and finalize does not
// permanently block this VPN IP.
//
// If the lease hash already exists (pending from a concurrent/prior claim,
// or already active), nothing is changed and {"existing"} is returned; the
// caller re-reads the hash with HGETALL to decide how to respond (§5:
// allocate is idempotent - an existing active lease is simply returned).
const ClaimLuaScript = `
if redis.call('EXISTS', KEYS[3]) == 1 then
    return {'maintenance'}
end
local exists = redis.call('EXISTS', KEYS[1])
if exists == 1 then
    return {'existing'}
end
local gen = redis.call('INCR', KEYS[2])
redis.call('HSET', KEYS[1],
    'username', ARGV[1],
    'vpn_ip', ARGV[2],
    'client_ip', ARGV[3],
    'generation', tostring(gen),
    'status', 'pending',
    'connected_at', ARGV[4])
redis.call('PEXPIRE', KEYS[1], ARGV[5])
return {'new', tostring(gen)}
`

// FinalizeLuaScript atomically turns the exact pending generation into an
// active lease. A timed-out worker must never be able to overwrite a newer
// claim created for the same VPN IP.
const FinalizeLuaScript = `
local exists = redis.call('EXISTS', KEYS[1])
if exists == 0 then
    return 0
end
local cur = redis.call('HGET', KEYS[1], 'generation')
local status = redis.call('HGET', KEYS[1], 'status')
if cur ~= ARGV[1] or status ~= 'pending' then
    return -1
end
redis.call('HSET', KEYS[1],
    'username', ARGV[2],
    'vpn_ip', ARGV[3],
    'public_ip', ARGV[4],
    'port_start', ARGV[5],
    'port_end', ARGV[6],
    'client_ip', ARGV[7],
    'pg_session_id', ARGV[8],
    'connected_at', ARGV[9],
    'status', 'active')
redis.call('PERSIST', KEYS[1])
return 1
`

// AbortClaimLuaScript removes only the pending generation owned by the
// caller. It deliberately refuses to delete active leases or newer claims.
const AbortClaimLuaScript = `
local exists = redis.call('EXISTS', KEYS[1])
if exists == 0 then
    return 0
end
local cur = redis.call('HGET', KEYS[1], 'generation')
local status = redis.call('HGET', KEYS[1], 'status')
if cur ~= ARGV[1] or status ~= 'pending' then
    return -1
end
redis.call('DEL', KEYS[1])
return 1
`

// ReleaseLuaScript conditionally deletes a lease hash.
//
// KEYS[1] = lease hash key
// ARGV[1] = expected positive generation as a string
//
// Returns (as an integer):
//
//	 1  = deleted
//	 0  = lease did not exist (already gone; idempotent no-op)
//	-1  = lease exists but its generation did not match ARGV[1] (a stale
//	      release request for an already-superseded lease; must NOT delete
//	      the newer lease - see §5/§12 of docs/containerization-migration.md)
const ReleaseLuaScript = `
local exists = redis.call('EXISTS', KEYS[1])
if exists == 0 then
    return 0
end
local cur = redis.call('HGET', KEYS[1], 'generation')
if cur ~= ARGV[1] then
    return -1
end
redis.call('DEL', KEYS[1])
return 1
`

// ClaimLease atomically claims (or returns the existing) lease for vpnIP.
// isNew is true if a new "pending" placeholder was created by this call; the
// caller must then either FinalizeLease it (on success) or AbortClaim it (on
// failure) to avoid leaving a lingering pending claim (bounded by
// pendingClaimTTL regardless).
//
// When isNew is false, the returned Lease reflects the current hash
// contents. Its Status field distinguishes an already-active lease
// (safe to return to the caller as-is, per the §5 idempotency contract)
// from a still-pending one belonging to a concurrent in-flight claim.
func (s *Store) ClaimLease(ctx context.Context, vpnIP, username, clientIP string) (lease Lease, isNew bool, err error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.client.Eval(ctx, ClaimLuaScript,
		[]string{leaseKey(vpnIP), genKey(vpnIP), "pba:maintenance:init"},
		username, vpnIP, clientIP, now, strconv.Itoa(int(pendingClaimTTL/time.Millisecond)),
	).Result()
	if err != nil {
		return Lease{}, false, fmt.Errorf("claim lua %s: %w", vpnIP, err)
	}
	parts, ok := res.([]interface{})
	if !ok || len(parts) == 0 {
		return Lease{}, false, fmt.Errorf("unexpected claim result format for %s", vpnIP)
	}
	status, _ := parts[0].(string)
	switch status {
	case "new":
		genStr, _ := parts[1].(string)
		gen, _ := strconv.ParseInt(genStr, 10, 64)
		return Lease{
			Username: username, VpnIP: vpnIP, ClientIP: clientIP,
			Generation: gen, Status: StatusPending,
		}, true, nil
	case "existing":
		l, gerr := s.GetLease(ctx, vpnIP)
		if gerr != nil {
			return Lease{}, false, gerr
		}
		return l, false, nil
	case "maintenance":
		return Lease{}, false, ErrMaintenance
	default:
		return Lease{}, false, fmt.Errorf("unexpected claim status %q for %s", status, vpnIP)
	}
}

// FinalizeLease fills in the remaining lease fields and flips status to
// "active", clearing the pending-claim TTL. It must be called with the same
// Generation returned by the preceding ClaimLease.
func (s *Store) FinalizeLease(ctx context.Context, l Lease) error {
	key := leaseKey(l.VpnIP)
	res, err := s.client.Eval(ctx, FinalizeLuaScript, []string{key},
		strconv.FormatInt(l.Generation, 10), l.Username, l.VpnIP, l.PublicIP,
		strconv.Itoa(l.PortStart), strconv.Itoa(l.PortEnd), l.ClientIP,
		strconv.FormatInt(l.PgSessionID, 10), l.ConnectedAt.Format(time.RFC3339),
	).Int()
	if err != nil {
		return fmt.Errorf("finalize lease %s: %w", l.VpnIP, err)
	}
	if res != 1 {
		return fmt.Errorf("finalize lease %s generation %d refused: pending claim missing or superseded", l.VpnIP, l.Generation)
	}
	return nil
}

// AbortClaim deletes a pending claim that failed before FinalizeLease,
// freeing the VPN IP for a new allocation attempt.
func (s *Store) AbortClaim(ctx context.Context, vpnIP string, generation int64) error {
	if _, err := s.client.Eval(ctx, AbortClaimLuaScript, []string{leaseKey(vpnIP)},
		strconv.FormatInt(generation, 10)).Result(); err != nil {
		return fmt.Errorf("abort claim %s generation %d: %w", vpnIP, generation, err)
	}
	return nil
}

func (s *Store) GetLease(ctx context.Context, vpnIP string) (Lease, error) {
	m, err := s.client.HGetAll(ctx, leaseKey(vpnIP)).Result()
	if err != nil {
		return Lease{}, fmt.Errorf("hgetall lease %s: %w", vpnIP, err)
	}
	if len(m) == 0 {
		return Lease{}, fmt.Errorf("%w for %s", ErrLeaseNotFound, vpnIP)
	}
	l, err := parseLease(m)
	if err != nil {
		return Lease{}, err
	}
	if l.VpnIP != vpnIP {
		return Lease{}, fmt.Errorf("lease key/hash VPN IP mismatch: key=%s hash=%s", vpnIP, l.VpnIP)
	}
	if err := s.validateLeaseConfig(l); err != nil {
		return Lease{}, err
	}
	return l, nil
}

// ConditionalDeleteLease deletes the lease for vpnIP if its stored
// generation matches. It returns 1 (deleted), 0 (already gone) or -1
// (generation mismatch, not deleted).
func (s *Store) ConditionalDeleteLease(ctx context.Context, vpnIP string, generation int64) (int, error) {
	if generation <= 0 {
		return 0, fmt.Errorf("release generation must be positive")
	}
	res, err := s.client.Eval(ctx, ReleaseLuaScript, []string{leaseKey(vpnIP)}, strconv.FormatInt(generation, 10)).Result()
	if err != nil {
		return 0, fmt.Errorf("release lua %s: %w", vpnIP, err)
	}
	n, ok := res.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected release result format for %s", vpnIP)
	}
	return int(n), nil
}

// GetCachedResponse returns a previously cached idempotent response body for
// requestID, if any.
func (s *Store) GetCachedResponse(ctx context.Context, requestID string) ([]byte, bool, error) {
	v, err := s.client.Get(ctx, idemKey(requestID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get cached response %s: %w", requestID, err)
	}
	return v, true, nil
}

// SetCachedResponse caches an idempotent response body for requestID with
// the standard idempotency TTL.
func (s *Store) SetCachedResponse(ctx context.Context, requestID string, data []byte) error {
	if err := s.client.Set(ctx, idemKey(requestID), data, idempotencyTTL).Err(); err != nil {
		return fmt.Errorf("set cached response %s: %w", requestID, err)
	}
	return nil
}

// ActiveLeaseCount returns the number of active or pending lease keys. The
// InitPools guard must count pending claims too, or it could reset the pool
// underneath an allocation that has not finalized yet.
func (s *Store) ActiveLeaseCount(ctx context.Context) (int, error) {
	count := 0
	iter := s.client.Scan(ctx, 0, "pba:lease:vpn:*", 0).Iterator()
	for iter.Next(ctx) {
		count++
	}
	if err := iter.Err(); err != nil {
		return 0, fmt.Errorf("scan leases: %w", err)
	}
	return count, nil
}

func (s *Store) SetUserVPN(ctx context.Context, username, vpnIP string) error {
	if err := s.client.Set(ctx, userKey(username), vpnIP, 0).Err(); err != nil {
		return fmt.Errorf("set user %s: %w", username, err)
	}
	return nil
}

func (s *Store) GetUserVPN(ctx context.Context, username string) (string, error) {
	v, err := s.client.Get(ctx, userKey(username)).Result()
	if err != nil {
		return "", fmt.Errorf("get user %s: %w", username, err)
	}
	return v, nil
}

func (s *Store) DeleteUserVPN(ctx context.Context, username, vpnIP string) error {
	if err := s.client.Eval(ctx, deleteUserVPNLuaScript, []string{userKey(username)}, vpnIP).Err(); err != nil {
		return fmt.Errorf("del user %s: %w", username, err)
	}
	return nil
}

// ListAllLeases returns all currently active leases by scanning
// pba:lease:vpn:* keys. Leases still in "pending" status (claimed but not
// yet finalized, or a crashed claim awaiting its TTL) are excluded: they are
// not yet safe to expose via nft/PG/API consumers.
func (s *Store) ListAllLeases(ctx context.Context) ([]Lease, error) {
	var keys []string
	iter := s.client.Scan(ctx, 0, "pba:lease:vpn:*", 0).Iterator()
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return nil, fmt.Errorf("scan leases: %w", err)
	}
	leases := make([]Lease, 0, len(keys))
	for _, k := range keys {
		m, err := s.client.HGetAll(ctx, k).Result()
		if err != nil {
			return nil, fmt.Errorf("hgetall %s: %w", k, err)
		}
		if len(m) == 0 {
			continue // deleted between SCAN and HGETALL
		}
		l, err := parseLease(m)
		if err != nil {
			return nil, fmt.Errorf("parse lease %s: %w", k, err)
		}
		if l.Status != StatusActive {
			continue
		}
		if k != leaseKey(l.VpnIP) {
			return nil, fmt.Errorf("lease key/hash VPN IP mismatch: key=%s hash=%s", k, l.VpnIP)
		}
		if err := s.validateLeaseConfig(l); err != nil {
			return nil, fmt.Errorf("validate lease %s: %w", k, err)
		}
		for _, existing := range leases {
			if existing.PublicIP == l.PublicIP && l.PortStart <= existing.PortEnd && existing.PortStart <= l.PortEnd {
				return nil, fmt.Errorf("overlapping active lease ranges on %s: %d-%d and %d-%d",
					l.PublicIP, existing.PortStart, existing.PortEnd, l.PortStart, l.PortEnd)
			}
		}
		leases = append(leases, l)
	}
	return leases, nil
}

// FlushPBA removes all pba:pool:*, pba:lease:vpn:*, and pba:user:* keys.
func (s *Store) FlushPBA(ctx context.Context) error {
	patterns := []string{"pba:pool:*", "pba:lease:vpn:*", "pba:user:*"}
	for _, pat := range patterns {
		iter := s.client.Scan(ctx, 0, pat, 0).Iterator()
		for iter.Next(ctx) {
			if err := s.client.Del(ctx, iter.Val()).Err(); err != nil {
				return fmt.Errorf("del %s: %w", iter.Val(), err)
			}
		}
		if err := iter.Err(); err != nil {
			return fmt.Errorf("scan %s: %w", pat, err)
		}
	}
	return nil
}

// parseLease is deliberately lenient about missing numeric/time fields: a
// "pending" lease (see ClaimLease) only has username/vpn_ip/client_ip/
// generation/status/connected_at populated, and callers that read it back
// (e.g. ClaimLease's "existing" branch) must not fail just because the
// pool/PG fields are not filled in yet.
func parseLease(m map[string]string) (Lease, error) {
	if len(m) == 0 {
		return Lease{}, fmt.Errorf("lease not found")
	}
	status := m["status"]
	if status == "" {
		status = StatusActive // backward-compat: pre-generation leases had no status field
	}
	if status != StatusPending && status != StatusActive {
		return Lease{}, fmt.Errorf("invalid lease status %q", status)
	}
	connAt, _ := time.Parse(time.RFC3339, m["connected_at"])
	l := Lease{
		Username:    m["username"],
		VpnIP:       m["vpn_ip"],
		PublicIP:    m["public_ip"],
		PortStart:   atoiOrZero(m["port_start"]),
		PortEnd:     atoiOrZero(m["port_end"]),
		ClientIP:    m["client_ip"],
		PgSessionID: atoi64OrZero(m["pg_session_id"]),
		ConnectedAt: connAt,
		Generation:  atoi64OrZero(m["generation"]),
		Status:      status,
	}
	vpnIP := net.ParseIP(l.VpnIP)
	if strings.TrimSpace(l.Username) == "" || len(l.Username) > 64 ||
		strings.IndexFunc(l.Username, unicode.IsControl) >= 0 ||
		vpnIP == nil || vpnIP.To4() == nil || vpnIP.String() != l.VpnIP || l.Generation <= 0 || l.ConnectedAt.IsZero() {
		return Lease{}, fmt.Errorf("invalid common lease fields")
	}
	if l.ClientIP != "" && net.ParseIP(l.ClientIP) == nil {
		return Lease{}, fmt.Errorf("invalid lease client IP")
	}
	if status == StatusActive {
		publicIP := net.ParseIP(l.PublicIP)
		if publicIP == nil || publicIP.To4() == nil ||
			l.PortStart < 1 || l.PortEnd > 65535 || l.PortStart > l.PortEnd ||
			l.PgSessionID <= 0 {
			return Lease{}, fmt.Errorf("invalid active lease fields")
		}
	}
	return l, nil
}

func (s *Store) validateLeaseConfig(l Lease) error {
	_, vpnNetwork, err := net.ParseCIDR(s.cfg.VPNPrefix)
	if err != nil || !vpnNetwork.Contains(net.ParseIP(l.VpnIP)) {
		return fmt.Errorf("VPN IP %s is outside configured prefix %s", l.VpnIP, s.cfg.VPNPrefix)
	}
	if l.Status == StatusActive {
		return s.validatePoolRange(l.PublicIP, l.PortStart, l.PortEnd)
	}
	return nil
}

func (s *Store) validatePoolRange(publicIP string, portStart, portEnd int) error {
	if s.cfg.MinSlotSize <= 0 {
		return fmt.Errorf("configured min_slot_size must be positive")
	}
	ip := net.ParseIP(publicIP)
	allowed := false
	for _, configured := range s.cfg.PublicIPs {
		if ip != nil && ip.Equal(net.ParseIP(configured)) {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("public IP %q is not in the configured pool", publicIP)
	}
	if portStart < s.cfg.PortStart || portEnd > s.cfg.PortEnd || portStart > portEnd ||
		(portStart-s.cfg.PortStart)%s.cfg.MinSlotSize != 0 ||
		(portEnd-portStart+1)%s.cfg.MinSlotSize != 0 {
		return fmt.Errorf("port range %d-%d is outside or misaligned with the configured pool", portStart, portEnd)
	}
	return nil
}

func atoiOrZero(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func atoi64OrZero(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"jogiken.com/internet/pba-manager/internal/api"
	"jogiken.com/internet/pba-manager/internal/config"
	"jogiken.com/internet/pba-manager/internal/pglog"
	"jogiken.com/internet/pba-manager/internal/redisstore"
)

// ---------- fakes (no Redis/PostgreSQL required) ----------

// fakeStore is an in-memory stand-in for *redisstore.Store that mirrors the
// atomicity contract of the real Lua-backed implementation closely enough
// to exercise Controller's claim/conditional-release/idempotency logic.
type fakeStore struct {
	leases          map[string]redisstore.Lease
	gen             map[string]int64
	cache           map[string][]byte
	freeRatio       float64
	allocIP         string
	allocPortStart  int
	allocPortEnd    int
	allocErr        error
	initPoolsCalled bool
	allocCalls      int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		leases:         map[string]redisstore.Lease{},
		gen:            map[string]int64{},
		cache:          map[string][]byte{},
		freeRatio:      1.0,
		allocIP:        "203.0.113.32",
		allocPortStart: 1024,
		allocPortEnd:   1535,
	}
}

func (f *fakeStore) ClaimLease(ctx context.Context, vpnIP, username, clientIP string) (redisstore.Lease, bool, error) {
	if existing, ok := f.leases[vpnIP]; ok {
		return existing, false, nil
	}
	f.gen[vpnIP]++
	pending := redisstore.Lease{
		Username: username, VpnIP: vpnIP, ClientIP: clientIP,
		Generation: f.gen[vpnIP], Status: redisstore.StatusPending,
	}
	f.leases[vpnIP] = pending
	return pending, true, nil
}

func (f *fakeStore) AbortClaim(ctx context.Context, vpnIP string, generation int64) error {
	if l, ok := f.leases[vpnIP]; ok && l.Generation == generation && l.Status == redisstore.StatusPending {
		delete(f.leases, vpnIP)
	}
	return nil
}

func (f *fakeStore) FinalizeLease(ctx context.Context, l redisstore.Lease) error {
	cur, ok := f.leases[l.VpnIP]
	if !ok || cur.Generation != l.Generation || cur.Status != redisstore.StatusPending {
		return errors.New("claim superseded")
	}
	l.Status = redisstore.StatusActive
	f.leases[l.VpnIP] = l
	return nil
}

func (f *fakeStore) GetLease(ctx context.Context, vpnIP string) (redisstore.Lease, error) {
	l, ok := f.leases[vpnIP]
	if !ok {
		return redisstore.Lease{}, fmt.Errorf("%w for %s", redisstore.ErrLeaseNotFound, vpnIP)
	}
	return l, nil
}

func (f *fakeStore) ConditionalDeleteLease(ctx context.Context, vpnIP string, generation int64) (int, error) {
	l, ok := f.leases[vpnIP]
	if !ok {
		return 0, nil
	}
	if generation != 0 && l.Generation != generation {
		return -1, nil
	}
	delete(f.leases, vpnIP)
	return 1, nil
}

func (f *fakeStore) ReturnSlots(ctx context.Context, ip string, portStart, portEnd int) error {
	return nil
}
func (f *fakeStore) SetUserVPN(ctx context.Context, username, vpnIP string) error { return nil }
func (f *fakeStore) DeleteUserVPN(ctx context.Context, username, vpnIP string) error {
	return nil
}

func (f *fakeStore) ListAllLeases(ctx context.Context) ([]redisstore.Lease, error) {
	var out []redisstore.Lease
	for _, l := range f.leases {
		if l.Status == redisstore.StatusActive {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakeStore) FreeRatio(ctx context.Context) (float64, error) { return f.freeRatio, nil }

func (f *fakeStore) AllocSlots(ctx context.Context, n int) (string, int, int, error) {
	f.allocCalls++
	if f.allocErr != nil {
		return "", 0, 0, f.allocErr
	}
	return f.allocIP, f.allocPortStart, f.allocPortEnd, nil
}

func (f *fakeStore) ActiveLeaseCount(ctx context.Context) (int, error) {
	return len(f.leases), nil
}

func (f *fakeStore) InitPools(ctx context.Context, force bool) error {
	f.initPoolsCalled = true
	return nil
}

func (f *fakeStore) GetCachedResponse(ctx context.Context, requestID string) ([]byte, bool, error) {
	v, ok := f.cache[requestID]
	return v, ok, nil
}

func (f *fakeStore) SetCachedResponse(ctx context.Context, requestID string, data []byte) error {
	f.cache[requestID] = data
	return nil
}

type fakePG struct {
	nextID int64
	closed map[int64]int
}

func newFakePG() *fakePG { return &fakePG{closed: map[int64]int{}} }

func (f *fakePG) InsertSession(ctx context.Context, s pglog.Session) (int64, error) {
	f.nextID++
	return f.nextID, nil
}

func (f *fakePG) CloseSession(ctx context.Context, id int64) error {
	f.closed[id]++
	return nil
}

func (f *fakePG) ListOpenSessions(ctx context.Context) ([]pglog.OpenSession, error) {
	return nil, nil
}

func testConfig() *config.Config {
	return &config.Config{
		VPNPrefix:     "100.64.1.0/24",
		PublicIPs:     []string{"203.0.113.32"},
		PortStart:     1024,
		PortEnd:       65535,
		MinSlotSize:   512,
		AdaptiveTiers: []config.Tier{{FreeRatioMin: 0, BlockSize: 512}},
	}
}

func newTestController() (*Controller, *fakeStore, *fakePG) {
	fs := newFakeStore()
	fpg := newFakePG()
	ctl := &Controller{store: fs, pg: fpg, cfg: testConfig(), token: "test-token"}
	return ctl, fs, fpg
}

// ---------- validation ----------

func TestValidateAllocateRequest(t *testing.T) {
	cases := []struct {
		name    string
		req     api.AllocateRequest
		wantErr bool
	}{
		{"valid", api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", ClientIP: "203.0.113.1", RequestID: "r1"}, false},
		{"valid no client ip", api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", RequestID: "r1"}, false},
		{"empty username", api.AllocateRequest{Username: "", VpnIP: "100.64.1.1", RequestID: "r1"}, true},
		{"whitespace username", api.AllocateRequest{Username: "   ", VpnIP: "100.64.1.1", RequestID: "r1"}, true},
		{"bad vpn ip", api.AllocateRequest{Username: "alice", VpnIP: "not-an-ip", RequestID: "r1"}, true},
		{"bad client ip", api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", ClientIP: "not-an-ip", RequestID: "r1"}, true},
		{"missing request id", api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAllocateRequest(tc.req)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateAllocateRequest(%+v) error = %v, wantErr %v", tc.req, err, tc.wantErr)
			}
			if err != nil {
				var verr *ValidationError
				if !errors.As(err, &verr) {
					t.Errorf("expected *ValidationError, got %T", err)
				}
			}
		})
	}
}

func TestValidateReleaseRequest(t *testing.T) {
	cases := []struct {
		name    string
		req     api.ReleaseRequest
		wantErr bool
	}{
		{"valid conditional", api.ReleaseRequest{VpnIP: "100.64.1.1", Generation: 3, RequestID: "r1"}, false},
		{"zero generation", api.ReleaseRequest{VpnIP: "100.64.1.1", Generation: 0, RequestID: "r1"}, true},
		{"bad vpn ip", api.ReleaseRequest{VpnIP: "nope", RequestID: "r1"}, true},
		{"missing request id", api.ReleaseRequest{VpnIP: "100.64.1.1"}, true},
		{"negative generation", api.ReleaseRequest{VpnIP: "100.64.1.1", Generation: -1, RequestID: "r1"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateReleaseRequest(tc.req)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateReleaseRequest(%+v) error = %v, wantErr %v", tc.req, err, tc.wantErr)
			}
		})
	}
}

// ---------- allocate ----------

func TestAllocate_NewClaim_Success(t *testing.T) {
	ctl, fs, fpg := newTestController()
	ctx := context.Background()

	lease, err := ctl.Allocate(ctx, api.AllocateRequest{
		Username: "alice", VpnIP: "100.64.1.1", ClientIP: "203.0.113.1", RequestID: "req-1",
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if lease.PublicIP != fs.allocIP || lease.PortStart != fs.allocPortStart || lease.PortEnd != fs.allocPortEnd {
		t.Errorf("unexpected lease: %+v", lease)
	}
	if lease.Generation != 1 {
		t.Errorf("Generation = %d, want 1", lease.Generation)
	}
	if fpg.nextID != 1 {
		t.Errorf("expected exactly one PG session inserted, nextID=%d", fpg.nextID)
	}
}

func TestAllocate_IdempotentSameRequestID_DoesNotReallocate(t *testing.T) {
	ctl, fs, fpg := newTestController()
	ctx := context.Background()
	req := api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", ClientIP: "203.0.113.1", RequestID: "same-request"}

	first, err := ctl.Allocate(ctx, req)
	if err != nil {
		t.Fatalf("first Allocate: %v", err)
	}
	second, err := ctl.Allocate(ctx, req)
	if err != nil {
		t.Fatalf("second Allocate: %v", err)
	}
	// Compare fields individually rather than the whole struct: the cached
	// response round-trips through JSON, which strips time.Time's
	// monotonic reading, so a direct == on ConnectedAt would spuriously
	// differ even for the same instant.
	if first.PublicIP != second.PublicIP || first.PortStart != second.PortStart ||
		first.PortEnd != second.PortEnd || first.Generation != second.Generation ||
		!first.ConnectedAt.Equal(second.ConnectedAt) {
		t.Errorf("retried allocate with same request_id returned different lease: %+v vs %+v", first, second)
	}
	if fs.allocCalls != 1 {
		t.Errorf("AllocSlots called %d times, want 1 (second call should hit idempotency cache)", fs.allocCalls)
	}
	if fpg.nextID != 1 {
		t.Errorf("expected exactly one PG session inserted across retries, nextID=%d", fpg.nextID)
	}
}

func TestAllocate_ExistingActiveLease_DifferentRequestID_ReturnsExisting(t *testing.T) {
	ctl, fs, _ := newTestController()
	ctx := context.Background()

	first, err := ctl.Allocate(ctx, api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", RequestID: "req-a"})
	if err != nil {
		t.Fatalf("first Allocate: %v", err)
	}

	second, err := ctl.Allocate(ctx, api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", RequestID: "req-b"})
	if err != nil {
		t.Fatalf("second Allocate: %v", err)
	}
	if first.PublicIP != second.PublicIP || first.PortStart != second.PortStart || first.Generation != second.Generation {
		t.Errorf("second allocate for already-leased vpn_ip returned a different lease: %+v vs %+v", first, second)
	}
	if fs.allocCalls != 1 {
		t.Errorf("AllocSlots called %d times, want 1 (vpn_ip already has an active lease)", fs.allocCalls)
	}
}

func TestAllocate_ExistingActiveLease_DifferentUserIsRejected(t *testing.T) {
	ctl, _, _ := newTestController()
	ctx := context.Background()
	if _, err := ctl.Allocate(ctx, api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", RequestID: "req-a"}); err != nil {
		t.Fatalf("first Allocate: %v", err)
	}
	_, err := ctl.Allocate(ctx, api.AllocateRequest{Username: "bob", VpnIP: "100.64.1.1", RequestID: "req-b"})
	if !errors.Is(err, ErrLeaseIdentityMismatch) {
		t.Fatalf("different user err = %v, want ErrLeaseIdentityMismatch", err)
	}
}

func TestAllocate_PendingClaim_ReturnsConflict(t *testing.T) {
	ctl, fs, _ := newTestController()
	ctx := context.Background()

	// Simulate a claim that is in-flight (claimed but not yet finalized),
	// e.g. from a concurrent request that has not reached FinalizeLease yet.
	fs.leases["100.64.1.1"] = redisstore.Lease{
		VpnIP: "100.64.1.1", Username: "alice", Generation: 1, Status: redisstore.StatusPending,
	}

	_, err := ctl.Allocate(ctx, api.AllocateRequest{Username: "alice", VpnIP: "100.64.1.1", RequestID: "req-x"})
	if !errors.Is(err, ErrAllocationInProgress) {
		t.Errorf("Allocate against a pending claim: err = %v, want ErrAllocationInProgress", err)
	}
}

func TestAllocate_InvalidRequest_ReturnsValidationError(t *testing.T) {
	ctl, _, _ := newTestController()
	_, err := ctl.Allocate(context.Background(), api.AllocateRequest{Username: "", VpnIP: "100.64.1.1", RequestID: "r1"})
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Errorf("Allocate with empty username: err = %v, want *ValidationError", err)
	}
}

func TestAllocate_RejectsVPNIPOutsideConfiguredPrefix(t *testing.T) {
	ctl, _, _ := newTestController()
	_, err := ctl.Allocate(context.Background(), api.AllocateRequest{
		Username: "alice", VpnIP: "100.64.2.1", RequestID: "outside-prefix",
	})
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("Allocate outside prefix error = %v, want *ValidationError", err)
	}
}

func TestReconcileRejectsConflictingIdentityForSameVPNIP(t *testing.T) {
	ctl, _, _ := newTestController()
	_, err := ctl.Reconcile(context.Background(), []api.SAInfo{
		{Username: "alice", VpnIP: "100.64.1.10", ClientIP: "203.0.113.1"},
		{Username: "bob", VpnIP: "100.64.1.10", ClientIP: "203.0.113.2"},
	})
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("Reconcile conflict error = %v, want *ValidationError", err)
	}
}

// ---------- release ----------

func TestRelease_GenerationMismatch_DoesNotDeleteNewerLease(t *testing.T) {
	ctl, fs, _ := newTestController()
	ctx := context.Background()

	fs.leases["100.64.1.1"] = redisstore.Lease{
		VpnIP: "100.64.1.1", Username: "alice", PublicIP: "203.0.113.32",
		PortStart: 1024, PortEnd: 1535, Generation: 5, Status: redisstore.StatusActive,
	}

	// A stale release for generation 3 (an old, since-superseded lease)
	// must not remove the current generation-5 lease.
	if err := ctl.Release(ctx, api.ReleaseRequest{VpnIP: "100.64.1.1", Generation: 3, RequestID: "rel-1"}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, ok := fs.leases["100.64.1.1"]; !ok {
		t.Error("stale-generation release deleted a newer lease")
	}
}

func TestRelease_GenerationMatch_Deletes(t *testing.T) {
	ctl, fs, fpg := newTestController()
	ctx := context.Background()

	fs.leases["100.64.1.1"] = redisstore.Lease{
		VpnIP: "100.64.1.1", Username: "alice", PublicIP: "203.0.113.32",
		PortStart: 1024, PortEnd: 1535, PgSessionID: 42, Generation: 5, Status: redisstore.StatusActive,
	}

	if err := ctl.Release(ctx, api.ReleaseRequest{VpnIP: "100.64.1.1", Generation: 5, RequestID: "rel-2"}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, ok := fs.leases["100.64.1.1"]; ok {
		t.Error("matching-generation release did not delete the lease")
	}
	if fpg.closed[42] != 1 {
		t.Errorf("expected PG session 42 to be closed exactly once, got %d", fpg.closed[42])
	}
}

func TestRelease_Idempotent_SameRequestIDOnlyClosesOnce(t *testing.T) {
	ctl, fs, fpg := newTestController()
	ctx := context.Background()

	fs.leases["100.64.1.1"] = redisstore.Lease{
		VpnIP: "100.64.1.1", Username: "alice", PgSessionID: 7, Generation: 1, Status: redisstore.StatusActive,
	}

	req := api.ReleaseRequest{VpnIP: "100.64.1.1", Generation: 1, RequestID: "same-release"}
	if err := ctl.Release(ctx, req); err != nil {
		t.Fatalf("first Release: %v", err)
	}
	if err := ctl.Release(ctx, req); err != nil {
		t.Fatalf("retried Release: %v", err)
	}
	if fpg.closed[7] != 1 {
		t.Errorf("PG session 7 closed %d times, want 1 (retry should hit idempotency cache)", fpg.closed[7])
	}
}

func TestRelease_NoLease_IsNoOp(t *testing.T) {
	ctl, _, _ := newTestController()
	if err := ctl.Release(context.Background(), api.ReleaseRequest{VpnIP: "100.64.1.9", Generation: 1, RequestID: "rel-4"}); err != nil {
		t.Errorf("Release on nonexistent lease should be a no-op, got error: %v", err)
	}
}

func TestReconcile_ReplacesLeaseWhenVPNIPIdentityChanges(t *testing.T) {
	ctl, fs, fpg := newTestController()
	fs.gen["100.64.1.10"] = 5
	fs.leases["100.64.1.10"] = redisstore.Lease{
		Username: "alice", VpnIP: "100.64.1.10", PublicIP: "203.0.113.32",
		PortStart: 1024, PortEnd: 1535, PgSessionID: 42, Generation: 5,
		ConnectedAt: time.Now().UTC(), Status: redisstore.StatusActive,
	}

	leases, err := ctl.Reconcile(context.Background(), []api.SAInfo{{
		Username: "bob", VpnIP: "100.64.1.10", ClientIP: "198.51.100.20", IKEUniqueID: "99",
	}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(leases) != 1 || leases[0].Username != "bob" || leases[0].Generation != 6 {
		t.Fatalf("leases = %+v, want replacement owned by bob at generation 6", leases)
	}
	if fpg.closed[42] != 1 {
		t.Fatalf("old PG session close count = %d, want 1", fpg.closed[42])
	}
}

// ---------- InitPools guard ----------

// InitPools itself takes a concrete *redisstore.Store (it only needs the
// Redis pool operations, not the full Controller/PostgreSQL dependency set;
// see its doc comment), which requires a live Redis connection to
// construct. So here we test the guard predicate it is built on directly,
// against a fakeStore-derived active lease count, to exercise the "active
// lease exists -> block unless force" contract without a Redis server.
func TestShouldBlockInit(t *testing.T) {
	fs := newFakeStore()
	fs.leases["100.64.1.1"] = redisstore.Lease{VpnIP: "100.64.1.1", Status: redisstore.StatusActive}

	n, err := fs.ActiveLeaseCount(context.Background())
	if err != nil {
		t.Fatalf("ActiveLeaseCount: %v", err)
	}
	if n != 1 {
		t.Fatalf("ActiveLeaseCount = %d, want 1", n)
	}
	if !shouldBlockInit(n, false) {
		t.Error("expected guard to block init with 1 active lease and force=false")
	}
	if shouldBlockInit(n, true) {
		t.Error("expected guard to allow init with force=true")
	}
	if shouldBlockInit(0, false) {
		t.Error("expected guard to allow init with 0 active leases")
	}
}

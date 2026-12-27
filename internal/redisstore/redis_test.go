package redisstore

import (
	"strings"
	"testing"
	"time"

	"jogiken.com/internet/pba-manager/internal/config"
)

// These tests cover only the pure, Redis-independent parts of the claim /
// conditional-release design (§5 of docs/containerization-migration.md): the
// Lua script contracts themselves, and the Go-side parsing helpers that
// interpret their results. No Redis server is required.

func TestClaimLuaScript_AtomicExistsCheckBeforeClaim(t *testing.T) {
	script := ClaimLuaScript
	if !strings.Contains(script, "EXISTS") {
		t.Errorf("claim script must check EXISTS before claiming, got:\n%s", script)
	}
	if !strings.Contains(script, "INCR") {
		t.Errorf("claim script must mint a generation via INCR, got:\n%s", script)
	}
	if !strings.Contains(script, "'status', 'pending'") {
		t.Errorf("claim script must mark newly claimed leases as pending, got:\n%s", script)
	}
	if !strings.Contains(script, "PEXPIRE") {
		t.Errorf("claim script must set a TTL on the pending placeholder, got:\n%s", script)
	}
	if !strings.Contains(script, "'existing'") || !strings.Contains(script, "'new'") {
		t.Errorf("claim script must distinguish new vs existing claims in its return value, got:\n%s", script)
	}
}

func TestValidatePoolRangeRejectsUnconfiguredOrMisalignedRange(t *testing.T) {
	s := &Store{cfg: &config.Config{
		PublicIPs: []string{"203.0.113.1"}, PortStart: 1024, PortEnd: 65535, MinSlotSize: 512,
	}}
	if err := s.validatePoolRange("203.0.113.1", 1024, 1535); err != nil {
		t.Fatalf("valid range rejected: %v", err)
	}
	for _, tc := range []struct {
		ip         string
		start, end int
	}{
		{"203.0.113.2", 1024, 1535},
		{"203.0.113.1", 1025, 1536},
		{"203.0.113.1", 1024, 1534},
		{"203.0.113.1", 512, 1023},
	} {
		if err := s.validatePoolRange(tc.ip, tc.start, tc.end); err == nil {
			t.Errorf("validatePoolRange(%q, %d, %d) succeeded, want error", tc.ip, tc.start, tc.end)
		}
	}
}

func TestReleaseLuaScript_ConditionalOnGeneration(t *testing.T) {
	script := ReleaseLuaScript
	if !strings.Contains(script, "HGET") || !strings.Contains(script, "generation") {
		t.Errorf("release script must compare the stored generation field, got:\n%s", script)
	}
	if strings.Contains(script, "ARGV[1] ~= '0'") {
		t.Errorf("release script must never provide an unconditional generation-0 bypass, got:\n%s", script)
	}
	if !strings.Contains(script, "DEL") {
		t.Errorf("release script must delete the lease on match, got:\n%s", script)
	}
	if !strings.Contains(script, "-1") {
		t.Errorf("release script must signal a generation mismatch distinctly, got:\n%s", script)
	}
}

func TestFinalizeAndAbortScriptsRequirePendingGeneration(t *testing.T) {
	for name, script := range map[string]string{"finalize": FinalizeLuaScript, "abort": AbortClaimLuaScript} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(script, "generation") || !strings.Contains(script, "pending") {
				t.Fatalf("%s script must verify generation and pending status:\n%s", name, script)
			}
		})
	}
}

func TestParseLease_TolerantOfPendingPlaceholder(t *testing.T) {
	// A "pending" claim only has these fields set (see ClaimLuaScript); the
	// remaining fields (public_ip, port_start/end, pg_session_id) are absent
	// until FinalizeLease runs. parseLease must not error on this.
	m := map[string]string{
		"username":     "alice",
		"vpn_ip":       "100.64.1.5",
		"client_ip":    "203.0.113.9",
		"generation":   "3",
		"status":       StatusPending,
		"connected_at": time.Now().UTC().Format(time.RFC3339),
	}
	l, err := parseLease(m)
	if err != nil {
		t.Fatalf("parseLease on pending placeholder returned error: %v", err)
	}
	if l.Status != StatusPending {
		t.Errorf("Status = %q, want %q", l.Status, StatusPending)
	}
	if l.Generation != 3 {
		t.Errorf("Generation = %d, want 3", l.Generation)
	}
	if l.PortStart != 0 || l.PortEnd != 0 || l.PgSessionID != 0 {
		t.Errorf("expected zero-valued unfinalized fields, got PortStart=%d PortEnd=%d PgSessionID=%d",
			l.PortStart, l.PortEnd, l.PgSessionID)
	}
}

func TestParseLease_ActiveLeaseRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	m := map[string]string{
		"username":      "bob",
		"vpn_ip":        "100.64.1.6",
		"public_ip":     "203.0.113.32",
		"port_start":    "1024",
		"port_end":      "1535",
		"client_ip":     "203.0.113.10",
		"pg_session_id": "42",
		"connected_at":  now.Format(time.RFC3339),
		"generation":    "1",
		"status":        StatusActive,
	}
	l, err := parseLease(m)
	if err != nil {
		t.Fatalf("parseLease: %v", err)
	}
	if l.PublicIP != "203.0.113.32" || l.PortStart != 1024 || l.PortEnd != 1535 {
		t.Errorf("unexpected parsed fields: %+v", l)
	}
	if l.PgSessionID != 42 {
		t.Errorf("PgSessionID = %d, want 42", l.PgSessionID)
	}
	if !l.ConnectedAt.Equal(now) {
		t.Errorf("ConnectedAt = %v, want %v", l.ConnectedAt, now)
	}
	if l.Status != StatusActive {
		t.Errorf("Status = %q, want %q", l.Status, StatusActive)
	}
}

func TestParseLease_MissingStatusDefaultsActive(t *testing.T) {
	// Backward compatibility: leases written before the generation/status
	// fields existed should still be treated as active.
	m := map[string]string{
		"username":      "carol",
		"vpn_ip":        "100.64.1.7",
		"public_ip":     "203.0.113.33",
		"port_start":    "2048",
		"port_end":      "2559",
		"pg_session_id": "7",
		"generation":    "1",
		"connected_at":  time.Now().UTC().Format(time.RFC3339),
	}
	l, err := parseLease(m)
	if err != nil {
		t.Fatalf("parseLease: %v", err)
	}
	if l.Status != StatusActive {
		t.Errorf("Status = %q, want default %q", l.Status, StatusActive)
	}
}

func TestParseLease_EmptyMapErrors(t *testing.T) {
	if _, err := parseLease(map[string]string{}); err == nil {
		t.Error("expected error for empty lease map")
	}
}

func TestKeyHelpers(t *testing.T) {
	if got := leaseKey("100.64.1.1"); got != "pba:lease:vpn:100.64.1.1" {
		t.Errorf("leaseKey = %q", got)
	}
	if got := genKey("100.64.1.1"); got != "pba:gen:100.64.1.1" {
		t.Errorf("genKey = %q", got)
	}
	if got := userKey("alice"); got != "pba:user:alice" {
		t.Errorf("userKey = %q", got)
	}
	if got := idemKey("req-123"); got != "pba:idem:req-123" {
		t.Errorf("idemKey = %q", got)
	}
}

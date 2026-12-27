package strongswan

import (
	"testing"

	"github.com/strongswan/govici/vici"
)

func TestExtractFromMessageUsesAuthenticatedEAPIdentityAndIPv4VIP(t *testing.T) {
	m := vici.NewMessage()
	for key, value := range map[string]interface{}{
		"uniqueid":      "42",
		"remote-eap-id": "alice",
		"remote-id":     "untrusted-ike-id",
		"remote-host":   "198.51.100.10",
		"remote-vips":   []string{"2001:db8::1", "100.64.1.10"},
	} {
		if err := m.Set(key, value); err != nil {
			t.Fatalf("Set(%s): %v", key, err)
		}
	}
	got := extractFromMessage(m)
	if got.Username != "alice" || got.VpnIP != "100.64.1.10" || got.ClientIP != "198.51.100.10" || got.IKEUniqueID != "42" {
		t.Fatalf("extractFromMessage() = %+v", got)
	}
}

func TestExtractFromMessageDoesNotTrustRemoteIDAsUsername(t *testing.T) {
	m := vici.NewMessage()
	if err := m.Set("remote-id", "attacker-selected-id"); err != nil {
		t.Fatal(err)
	}
	if err := m.Set("remote-vips", []string{"100.64.1.10"}); err != nil {
		t.Fatal(err)
	}
	if got := extractFromMessage(m); got.Username != "" {
		t.Fatalf("username = %q, want empty without remote-eap-id", got.Username)
	}
}

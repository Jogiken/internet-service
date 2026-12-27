package nft

import (
	"strings"
	"testing"

	"jogiken.com/internet/pba-manager/internal/api"
)

func TestBuildScript(t *testing.T) {
	leases := []api.Lease{
		{VpnIP: "100.64.1.1", PublicIP: "203.0.113.32", PortStart: 1024, PortEnd: 5119},
		{VpnIP: "100.64.1.2", PublicIP: "203.0.113.32", PortStart: 5120, PortEnd: 9215},
	}
	script, err := buildScript("ip nat", "pba", "ens3", leases)
	if err != nil {
		t.Fatal(err)
	}

	wantLines := []string{
		`flush chain ip nat pba`,
		`add rule ip nat pba ip saddr 100.64.1.1 oifname "ens3" meta l4proto { tcp, udp } snat to 203.0.113.32:1024-5119`,
		`add rule ip nat pba ip saddr 100.64.1.2 oifname "ens3" meta l4proto { tcp, udp } snat to 203.0.113.32:5120-9215`,
	}
	for _, want := range wantLines {
		if !strings.Contains(script, want) {
			t.Errorf("script missing line %q\ngot:\n%s", want, script)
		}
	}
}

func TestBuildScriptEmpty(t *testing.T) {
	script, err := buildScript("ip nat", "pba", "ens3", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "flush chain ip nat pba") {
		t.Errorf("expected flush line, got: %s", script)
	}
	if strings.Contains(script, "add rule") {
		t.Errorf("unexpected add rule in empty lease script")
	}
}

func TestBuildScriptRejectsInjectedLease(t *testing.T) {
	_, err := buildScript("ip nat", "pba", "ens3", []api.Lease{{
		VpnIP: "100.64.1.1\nadd table ip owned", PublicIP: "203.0.113.1", PortStart: 1024, PortEnd: 1535,
	}})
	if err == nil {
		t.Fatal("expected injected VPN IP to be rejected")
	}
}

package nft

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"

	"jogiken.com/internet/pba-manager/internal/api"
)

// Regenerate flushes and rebuilds the pba chain from the given lease list.
// It writes a single nft script to nft -f - stdin.
//
// Only the given chain is flushed and re-populated; the surrounding table
// (and any other tables, notably Docker's own) is never touched. See
// docs/containerization-migration.md §4.
func Regenerate(table, chain, iface string, leases []api.Lease) error {
	script := buildScript(table, chain, iface, leases)
	return runNft(script)
}

func buildScript(table, chain, iface string, leases []api.Lease) string {
	var b strings.Builder
	fmt.Fprintf(&b, "flush chain %s %s\n", table, chain)
	for _, l := range leases {
		// Port-range SNAT requires a protocol match; cover TCP and UDP together.
		fmt.Fprintf(&b, "add rule %s %s ip saddr %s oifname %q meta l4proto { tcp, udp } snat to %s:%d-%d\n",
			table, chain, l.VpnIP, iface, l.PublicIP, l.PortStart, l.PortEnd)
		// ICMP has no ports; translate source IP only.
		fmt.Fprintf(&b, "add rule %s %s ip saddr %s oifname %q meta l4proto icmp snat to %s\n",
			table, chain, l.VpnIP, iface, l.PublicIP)
	}
	return b.String()
}

func runNft(script string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = bytes.NewBufferString(script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nft: %w\nstderr: %s\nscript:\n%s", err, stderr.String(), script)
	}
	return nil
}

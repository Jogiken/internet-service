package nft

import (
	"bytes"
	"fmt"
	"net"
	"os/exec"
	"regexp"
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
	script, err := buildScript(table, chain, iface, leases)
	if err != nil {
		return err
	}
	return runNft(script)
}

var nftIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
var interfaceName = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

func buildScript(table, chain, iface string, leases []api.Lease) (string, error) {
	tableParts := strings.Fields(table)
	if len(tableParts) != 2 || tableParts[0] != "ip" || !nftIdentifier.MatchString(tableParts[1]) {
		return "", fmt.Errorf("invalid nftables table %q", table)
	}
	if !nftIdentifier.MatchString(chain) {
		return "", fmt.Errorf("invalid nftables chain %q", chain)
	}
	if iface == "" || len(iface) > 15 || !interfaceName.MatchString(iface) {
		return "", fmt.Errorf("invalid external interface %q", iface)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "flush chain ip %s %s\n", tableParts[1], chain)
	for _, l := range leases {
		vpnIP := net.ParseIP(l.VpnIP)
		publicIP := net.ParseIP(l.PublicIP)
		if vpnIP == nil || vpnIP.To4() == nil || publicIP == nil || publicIP.To4() == nil {
			return "", fmt.Errorf("lease contains non-IPv4 address: vpn=%q public=%q", l.VpnIP, l.PublicIP)
		}
		if l.PortStart < 1 || l.PortEnd > 65535 || l.PortStart > l.PortEnd {
			return "", fmt.Errorf("lease contains invalid port range %d-%d", l.PortStart, l.PortEnd)
		}
		// Port-range SNAT requires a protocol match; cover TCP and UDP together.
		fmt.Fprintf(&b, "add rule ip %s %s ip saddr %s oifname %q meta l4proto { tcp, udp } snat to %s:%d-%d\n",
			tableParts[1], chain, vpnIP.String(), iface, publicIP.String(), l.PortStart, l.PortEnd)
	}
	return b.String(), nil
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

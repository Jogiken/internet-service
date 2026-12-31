// Package smoke は、VM の土台が後の試験に使えることを確かめる。
package smoke

import (
	"os"
	"strings"
	"testing"

	"jogiken.com/internet/pba-manager/test/vm/vmtest"
)

func TestMain(m *testing.M) { vmtest.Main(m) }

const (
	addrA = "192.0.2.1"
	addrB = "192.0.2.2"
)

// pair は、veth でつないだ 2 つの名前空間を作る。
func pair(t *testing.T) (a, b vmtest.NS) {
	t.Helper()
	a, b = vmtest.NewNS(t), vmtest.NewNS(t)
	vmtest.Connect(t,
		vmtest.End{NS: a, Iface: "eth0", Addr: addrA + "/24"},
		vmtest.End{NS: b, Iface: "eth0", Addr: addrB + "/24"})
	return a, b
}

func expectPing(t *testing.T, ns vmtest.NS, addr string, want bool, when string) {
	t.Helper()
	if got := ns.Ping(t, addr); got != want {
		t.Fatalf("%s: ping の成否 = %v、期待 = %v", when, got, want)
	}
}

func TestDebian13Kernel(t *testing.T) {
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(release), "+deb13") {
		t.Errorf("Debian 13 のカーネルではない: %s", release)
	}
	if os.Geteuid() != 0 {
		t.Error("root で動いていない")
	}
}

func TestConnectAndBlock(t *testing.T) {
	a, b := pair(t)
	expectPing(t, a, addrB, true, "遮断する前")
	b.Nft(t, `table inet block {
		chain input { type filter hook input priority filter; ip saddr `+addrA+` drop; }
	}`)
	expectPing(t, a, addrB, false, "遮断中")
	b.Run(t, "nft", "delete", "table", "inet", "block")
	expectPing(t, a, addrB, true, "遮断をやめた後")
}

// 後の試験で使う nftables の式を、カーネルが受け付けることだけを確かめる。
func TestNftablesFeatures(t *testing.T) {
	vmtest.NewNS(t).Nft(t, `table ip features {
		set conn_limit { type ipv4_addr; size 65535; flags dynamic; }
		map snat_map {
			type ipv4_addr : interval ipv4_addr . inet_service
			elements = { 192.0.2.10 : 203.0.113.1 . 1024-2047 }
		}
		chain forward {
			type filter hook forward priority filter; policy drop;
			meta ipsec missing drop
			rt ipsec missing drop
			ct state new add @conn_limit { ip saddr ct count over 100 } drop
			tcp flags syn tcp option maxseg size > 1360 tcp option maxseg size set 1360
			ip daddr 198.51.100.0/24 reject with icmp admin-prohibited
			meta mark set 0x1 accept
		}
		chain postrouting {
			type nat hook postrouting priority srcnat;
			meta l4proto { tcp, udp } snat ip to ip saddr map @snat_map
		}
	}`)
}

func TestConntrack(t *testing.T) {
	a, b := pair(t)
	b.Nft(t, `table inet track {
		chain input { type filter hook input priority filter; ct state new,established accept; }
	}`)
	expectPing(t, a, addrB, true, "追跡中")
	list := func() string { return b.Run(t, "conntrack", "-L", "-s", addrA) }
	if out := list(); !strings.Contains(out, "src="+addrA) {
		t.Fatalf("接続が記録されていない:\n%s", out)
	}
	b.Run(t, "conntrack", "-D", "-s", addrA)
	if out := list(); strings.Contains(out, "src="+addrA) {
		t.Fatalf("消した接続が残っている:\n%s", out)
	}
}

// ESP を通った ping だけを受け取る設定にし、暗号化の前後で成否が変わることを確かめる。
func TestXfrmESP(t *testing.T) {
	a, b := pair(t)
	b.Nft(t, `table inet esp_only {
		chain input { type filter hook input priority filter; icmp type echo-request meta ipsec missing drop; }
	}`)
	expectPing(t, a, addrB, false, "ESP の設定前")

	key := "0x" + strings.Repeat("11", 20)
	for _, ns := range []vmtest.NS{a, b} {
		for _, d := range []struct{ src, dst, spi string }{{addrA, addrB, "0x1001"}, {addrB, addrA, "0x1002"}} {
			ns.Run(t, "ip", "xfrm", "state", "add", "src", d.src, "dst", d.dst, "proto", "esp", "spi", d.spi,
				"reqid", "1", "mode", "transport", "aead", "rfc4106(gcm(aes))", key, "128")
			dir := "out"
			if (ns == a) != (d.src == addrA) {
				dir = "in"
			}
			ns.Run(t, "ip", "xfrm", "policy", "add", "src", d.src, "dst", d.dst, "dir", dir,
				"tmpl", "proto", "esp", "reqid", "1", "mode", "transport")
		}
	}
	expectPing(t, a, addrB, true, "ESP の設定後")
}

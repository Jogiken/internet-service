// Package nat は、口が 1 つだけの VPN サーバーで、NAT と遮断のルールが設計どおりに動くことを確かめる。
package nat

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"jogiken.com/internet/pba-manager/test/vm/vmtest"
)

// 大きさの違うブロックを、すき間なく並べたもの。
var (
	block512  = block{1024, 1535}
	block1024 = block{1536, 2559}
	block4096 = block{2560, 6655}
)

var networks = []string{"tcp", "udp"}

func TestSourceIsAssignedPort(t *testing.T) {
	t.Parallel()
	l := newLab(t, block512)
	u := l.users[0]
	for _, network := range networks {
		// OS が選ぶポート、well-known port、割当の両端とそのすぐ外側、離れたポート。
		for _, sport := range []int{0, 1, 500, 1023, 1024, 1535, 1536, 65535} {
			u.mustConnect(t, network, sport, server1)
		}
	}
	l.checkPackets(t)
}

func TestAdjacentBlocks(t *testing.T) {
	t.Parallel()
	l := newLab(t, block512, block1024, block4096)
	// どの端末も、すべての境界の前後のポートを同時に使う。ほかの人の範囲にあるポートも含む。
	var sports []int
	for _, edge := range []int{1024, 1536, 2560, 6656} {
		for sport := edge - 20; sport < edge+20; sport++ {
			sports = append(sports, sport)
		}
	}
	for _, network := range networks {
		owner := map[netip.AddrPort]*user{}
		for _, sport := range sports {
			for _, u := range l.users {
				f := u.mustConnect(t, network, sport, server1)
				if other := owner[f.src]; other != nil {
					t.Errorf("%s の %s を %s と %s が同時に使った", network, f.src, other.inner, u.inner)
				}
				owner[f.src] = u
			}
		}
	}
	l.checkPackets(t)
}

func TestBlockExhaustion(t *testing.T) {
	for _, network := range networks {
		t.Run(network, func(t *testing.T) {
			t.Parallel()
			l := newLab(t, block512, block1024)
			u := l.users[0]
			used := map[netip.AddrPort]bool{}
			record := func(f flow) {
				if used[f.src] {
					t.Errorf("同じ宛先への通信に、%s が 2 回使われた", f.src)
				}
				used[f.src] = true
			}

			// 1 本ずつ増やし、初めて失敗するところを調べる。
			for len(used) <= 512 {
				f, err := u.connect(t, network, 0, server1, time.Second)
				if err != nil {
					break
				}
				record(f)
			}
			t.Logf("%d 本目で初めて失敗した", len(used)+1)
			// カーネルは空きを全部は調べないので、512 本より手前で失敗する。何本目になるかは
			// 乱数で変わる。半分は 494 本までに、1% は 454 本までに失敗し、30 万回の試算での
			// 最小は 383 本だった。
			if len(used) < 350 {
				t.Errorf("%d 本しか張れない", len(used))
			}

			// 同時に大量に張っても、範囲からはみ出さない。
			results := make(chan flow)
			var wg sync.WaitGroup
			for range 200 {
				wg.Go(func() {
					if f, err := u.connect(t, network, 0, server1, time.Second); err == nil {
						results <- f
					}
				})
			}
			go func() { wg.Wait(); close(results) }()
			for f := range results {
				record(f)
			}
			t.Logf("最終的に %d 本が張れた", len(used))
			if len(used) > 512 {
				t.Errorf("512 ポートで %d 本が張れた", len(used))
			}
			for src := range used {
				if !u.block.contains(src) {
					t.Errorf("割当の範囲外の %s が使われた", src)
				}
			}

			// 隣のブロックの利用者には影響しない。
			l.users[1].mustConnect(t, network, 0, server1)
			// 宛先が違えば、使用中のポートを使い回せる。
			reused := 0
			for range 100 {
				if used[u.mustConnect(t, network, 0, server2).src] {
					reused++
				}
			}
			if reused == 0 {
				t.Error("違う宛先への通信で、ポートが使い回されていない")
			}
			l.checkPackets(t)
		})
	}
}

// 遮断されるはずの通信が出ないことと、対応するルールだけを外すと出ることを確かめる。
func TestForbiddenTraffic(t *testing.T) {
	const missingIPsec, notLeased, blockedDst, onlyTCPAndUDP = "meta ipsec missing drop",
		"ip saddr != @leased drop", "ip daddr @blocked_dst reject", "meta l4proto != { tcp, udp }"

	// left は、dst への通信が gw から平文で出たかを調べる。
	left := func(t *testing.T, l *lab, dst, proto string) func() bool {
		return func() bool {
			return slices.ContainsFunc(l.packets(t), func(p packet) bool {
				return p.dst.String() == dst && p.proto == proto
			})
		}
	}
	// udpTo は、最初の利用者から dst へ UDP を送る試験を作る。
	udpTo := func(dst string) func(*testing.T, *lab) (func(), func() bool) {
		return func(t *testing.T, l *lab) (func(), func() bool) {
			u := l.users[0]
			return func() { send(t, u.ns, u.inner+":0", dst+":80") }, left(t, l, dst, "udp")
		}
	}

	for _, test := range []struct {
		name, rule string
		block      block
		// prepare は、通信を送る関数と、それが届いたかを調べる関数を返す。
		prepare func(*testing.T, *lab) (attempt func(), arrived func() bool)
	}{
		{"割当のない利用者", notLeased, block{}, udpTo("192.0.2.10")},
		// 割当がまだ残っている、切断した直後の利用者のアドレスを名乗る。SA がある間は、
		// このルールがなくても、カーネルが IPsec のポリシーに反する通信として捨てる。
		{"IPsec を通らないなりすまし", missingIPsec, block512, func(t *testing.T, l *lab) (func(), func() bool) {
			victim := l.users[0]
			l.disconnect(t, victim)
			attacker := vmtest.NewNS(t)
			l.attach(t, attacker, "attacker", "203.0.113.66")
			ip(t, attacker, "addr add "+victim.inner+"/32 dev lo\nroute add default via "+gwAddr)
			return func() { send(t, attacker, victim.inner+":0", server1) }, left(t, l, "192.0.2.10", "udp")
		}},
		{"利用者どうし", blockedDst, block512, func(t *testing.T, l *lab) (func(), func() bool) {
			from, to := l.users[0], l.users[1]
			var conn net.PacketConn
			var listenErr error
			if err := errors.Join(to.ns.Do(func() { conn, listenErr = net.ListenPacket("udp4", to.inner+":80") }), listenErr); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			return func() { send(t, from.ns, from.inner+":0", to.inner+":80") }, func() bool {
				conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				_, _, err := conn.ReadFrom(make([]byte, 100))
				return err == nil
			}
		}},
		{"10.0.0.0/8", blockedDst, block512, udpTo("10.1.2.3")},
		{"100.64.0.0/10", blockedDst, block512, udpTo("100.127.2.3")},
		{"169.254.0.0/16", blockedDst, block512, udpTo("169.254.169.254")},
		{"172.16.0.0/12", blockedDst, block512, udpTo("172.31.2.3")},
		{"192.168.0.0/16", blockedDst, block512, udpTo("192.168.2.3")},
		{"ping", onlyTCPAndUDP, block512, func(t *testing.T, l *lab) (func(), func() bool) {
			return func() { l.users[0].ns.Ping(t, "192.0.2.10") }, left(t, l, "192.0.2.10", "icmp")
		}},
		{"GRE", onlyTCPAndUDP, block512, func(t *testing.T, l *lab) (func(), func() bool) {
			return func() {
				conn, err := dial(l.users[0].ns, "ip4:47", l.users[0].inner+":0", "192.0.2.10", patience)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if _, err := conn.Write([]byte{0, 0, 8, 0}); err != nil {
					t.Fatal(err)
				}
			}, left(t, l, "192.0.2.10", "gre")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			l := newLab(t, test.block, block1024)
			attempt, arrived := test.prepare(t, l)
			attempt()
			expect(t, false, "通信が届く", arrived)
			if packets := l.packets(t); len(packets) != 0 {
				t.Errorf("gw から出た通信がある: %+v", packets)
			}
			l.load(t, without(t, pbaRules, test.rule), hostRules)
			attempt()
			expect(t, true, "対照: ルールを外すと通信が届く", arrived)
		})
	}
}

// プライベートアドレスへの接続は、端末を待たせないよう、すぐに拒否を返す。
func TestBlockedDestinationIsRejectedQuickly(t *testing.T) {
	t.Parallel()
	l := newLab(t, block512)
	began := time.Now()
	_, err := l.users[0].connect(t, "tcp", 0, "10.1.2.3:80", patience)
	if !errors.Is(err, syscall.EHOSTUNREACH) {
		t.Errorf("接続の結果 = %v、期待 = %v", err, syscall.EHOSTUNREACH)
	}
	// 拒否が届かなければ、最初の再送（1 秒後）より後になる。
	if took := time.Since(began); took > 900*time.Millisecond {
		t.Errorf("拒否が分かるまでに %s かかった", took)
	}
}

func TestConnectionLimit(t *testing.T) {
	const limit = 20
	for _, network := range networks {
		t.Run(network, func(t *testing.T) {
			t.Parallel()
			l := newLab(t, block512, block1024)
			u, other := l.users[0], l.users[1]
			l.load(t, replace(t, pbaRules, "ct count over 8192", fmt.Sprintf("ct count over %d", limit)), hostRules)

			var flows []flow
			for range limit {
				flows = append(flows, u.mustConnect(t, network, 0, server1))
			}
			// 宛先を変えても、上限は 1 人分の合計で効く。
			for _, dst := range []string{server1, server2} {
				if _, err := u.connect(t, network, 0, dst, time.Second); err == nil {
					t.Errorf("上限の %d 本を超えて %s につながった", limit, dst)
				}
			}
			for range limit / 2 {
				other.mustConnect(t, network, 0, server1)
			}
			// 上限に達しても、すでにある通信は続く。
			l.reply(t, network, flows[0].src)
			if _, err := readAnswer(flows[0], patience); err != nil {
				t.Errorf("上限に達した後、前からの通信が止まった: %v", err)
			}
			if network == "tcp" {
				// 閉じた TCP は数えないので、閉じればすぐに次を張れる。
				flows[0].Close()
				expect(t, true, "接続を 1 本閉じると、新しい接続を張れる", func() bool {
					_, err := u.connect(t, network, 0, server1, time.Second)
					return err == nil
				})
			}
			l.checkPackets(t)

			l.load(t, without(t, pbaRules, "ct count over"), hostRules)
			for range limit {
				u.mustConnect(t, network, 0, server1)
			}
		})
	}
}

// 途中に MTU の小さい線があっても、「大きすぎる」という ICMP エラーが端末に届き、通信できる。
func TestPathMTUDiscovery(t *testing.T) {
	t.Parallel()
	const mtu, size = 1200, 200_000
	l := newLab(t, block512)
	u := l.users[0]
	far := vmtest.NewNS(t)
	vmtest.Connect(t,
		vmtest.End{NS: l.server, Iface: "far", Addr: "198.51.100.1/24"},
		vmtest.End{NS: far, Iface: "eth0", Addr: "198.51.100.2/24"})
	// 相手自身の MTU は 1500 のままにする。小さくすると、相手が知らせる MSS も小さくなり、
	// 大きいパケットが送られない。
	ip(t, l.server, fmt.Sprintf("link set far mtu %d", mtu))
	l.server.Run(t, "sysctl", "-qw", "net.ipv4.ip_forward=1")
	ip(t, far, "route add default via 198.51.100.1")

	var listener net.Listener
	var listenErr error
	if err := errors.Join(far.Do(func() { listener, listenErr = net.Listen("tcp4", "198.51.100.2:80") }), listenErr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	received := make(chan int, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf, total := make([]byte, 64<<10), 0
				for total < size {
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					total += n
				}
				received <- total
			}()
		}
	}()
	upload := func() {
		t.Helper()
		conn, err := dial(u.ns, "tcp", u.inner+":0", "198.51.100.2:80", patience)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetWriteDeadline(time.Now().Add(patience))
		go conn.Write(make([]byte, size))
	}
	arrived := func() bool { return len(received) > 0 }
	learned := func() bool {
		route := u.ns.Run(t, "ip", "route", "get", "198.51.100.2", "from", u.inner)
		return strings.Contains(route, fmt.Sprintf("mtu %d", mtu))
	}

	// 端末は一度知った MTU を覚えるので、対照を先に試す。
	l.load(t, pbaRules, replace(t, hostRules, `iifname "eth0" ct state established,related accept`,
		`iifname "eth0" ct state established accept`))
	upload()
	expect(t, false, "対照: ICMP エラーを通さなくても、大きいデータが届く", arrived)
	if learned() {
		t.Error("対照: ICMP エラーを通していないのに、端末が経路の MTU を知っている")
	}

	l.load(t, pbaRules, hostRules)
	upload()
	expect(t, true, "大きいデータが届く", arrived)
	expect(t, true, "端末が経路の MTU を知る", learned)
}

// 端末が出す ICMP エラーも、元の通信と同じ公開 IP に変換されて外へ出る。
func TestICMPErrorFromUser(t *testing.T) {
	t.Parallel()
	l := newLab(t, block512)
	f := l.users[0].mustConnect(t, "udp", 0, server1)
	f.Close()
	l.reply(t, "udp", f.src)
	want := packet{src: netip.MustParseAddr(publicIP), dst: netip.MustParseAddr("192.0.2.10"), proto: "icmp",
		port: 3<<8 | 3} // 種別 3、コード 3: ポートに届かない
	expect(t, true, fmt.Sprintf("ICMP エラーが出る: %+v", want), func() bool {
		return slices.Contains(l.packets(t), want)
	})
}

func TestMSSClamp(t *testing.T) {
	t.Parallel()
	const mss = 1360
	l := newLab(t, block512)
	u := l.users[0]
	// 両端で、受け取った SYN に書かれた MSS を記録する。
	ends := []struct {
		ns   vmtest.NS
		rule string // この向きの MSS を下げるルール
	}{
		{l.server, "ip saddr 100.64.0.0/16 tcp flags syn"},
		{u.ns, "ip daddr 100.64.0.0/16 tcp flags syn"},
	}
	for _, end := range ends {
		end.ns.Nft(t, `table ip mss {
			set seen { typeof tcp option maxseg size; size 100; flags dynamic; }
			chain input {
				type filter hook input priority filter;
				tcp flags & syn == syn update @seen { tcp option maxseg size }
			}
		}`)
	}
	// seen は、新しく接続したときに届いた MSS を返す。
	seen := func(ns vmtest.NS) int {
		t.Helper()
		ns.Run(t, "nft", "flush", "set", "ip", "mss", "seen")
		u.mustConnect(t, "tcp", 0, server1)
		_, after, _ := strings.Cut(ns.Run(t, "nft", "list", "set", "ip", "mss", "seen"), "elements = {")
		var got int
		if _, err := fmt.Sscan(after, &got); err != nil {
			t.Fatalf("MSS を読めない: %v", err)
		}
		return got
	}

	for _, end := range ends {
		l.load(t, pbaRules, hostRules)
		if got := seen(end.ns); got != mss {
			t.Errorf("%q の向きの MSS = %d、期待 = %d", end.rule, got, mss)
		}
		l.load(t, without(t, pbaRules, end.rule), hostRules)
		if got := seen(end.ns); got <= mss {
			t.Errorf("対照: %q を外しても MSS が %d のまま", end.rule, got)
		}
	}

	// もともと小さい MSS は、上げない。
	ip(t, u.ns, "route change default via "+gwAddr+" src "+u.inner+" advmss 1000")
	l.load(t, pbaRules, hostRules)
	if got := seen(l.server); got != 1000 {
		t.Errorf("小さい MSS が %d に変わった。期待 = 1000", got)
	}
}

func TestNothingLeavesWithoutPBATable(t *testing.T) {
	t.Parallel()
	l := newLab(t, block512)
	u := l.users[0]
	existing := u.mustConnect(t, "udp", 0, server1)
	// 前からの通信と、新しい通信の両方を送る。
	attempt := func() {
		if _, err := existing.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		send(t, u.ns, u.inner+":0", server2)
	}
	left := func(dst string) func() bool {
		return func() bool {
			return slices.ContainsFunc(l.packets(t), func(p packet) bool { return p.dst.String() == dst })
		}
	}

	l.gw.Run(t, "nft", "delete", "table", "ip", "pba")
	l.forgetPackets(t)
	attempt()
	expect(t, false, "ip pba テーブルがないのに、通信が出る", func() bool { return len(l.packets(t)) > 0 })

	l.gw.Nft(t, "delete table inet pba_host\n"+replace(t, hostRules, "meta mark 0x1 oifname", "oifname"))
	attempt()
	expect(t, true, "対照: 印を確かめないと、前からの通信が出る", left("192.0.2.10"))
	expect(t, true, "対照: 印を確かめないと、新しい通信が出る", left("192.0.2.20"))
}

// 切断した直後は、暗号化の設定が NAT の設定より先に消える。
// その間にサーバーから届いた返事を、平文のまま外に出さない。
func TestNoPlaintextAfterDisconnect(t *testing.T) {
	for _, network := range networks {
		t.Run(network, func(t *testing.T) {
			t.Parallel()
			l := newLab(t, block512, block1024)
			gone, other := l.users[0], l.users[1]
			goneFlow := gone.mustConnect(t, network, 0, server1)
			otherFlow := other.mustConnect(t, network, 0, server1)
			leaked := func() bool {
				return slices.ContainsFunc(l.packets(t), func(p packet) bool { return p.dst.String() == gone.inner })
			}

			l.disconnect(t, gone)
			l.reply(t, network, goneFlow.src)
			expect(t, false, "サーバーからの返事が平文で出る", leaked)
			l.reply(t, network, otherFlow.src)
			if _, err := readAnswer(otherFlow, patience); err != nil {
				t.Errorf("ほかの人に返事が届かない: %v", err)
			}
			l.checkPackets(t)

			l.load(t, pbaRules, without(t, hostRules, "rt ipsec missing drop"))
			l.reply(t, network, goneFlow.src)
			expect(t, true, "対照: ルールを外すと、サーバーからの返事が平文で出る", leaked)
		})
	}
}

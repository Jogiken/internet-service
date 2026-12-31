package nat

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"jogiken.com/internet/pba-manager/test/vm/vmtest"
)

func TestMain(m *testing.M) { vmtest.Main(m) }

const (
	gwAddr   = "203.0.113.2"
	publicIP = "203.0.113.32"
	// 外のサーバーは、違う宛先として使えるように 2 つのアドレスを持つ。
	server1 = "192.0.2.10:80"
	server2 = "192.0.2.20:80"
	// 届いてほしい通信を待つ時間と、届かないことを確かめるために待つ時間。
	patience = 5 * time.Second
	silence  = 500 * time.Millisecond
)

var (
	//go:embed pba.nft
	pbaRules string
	//go:embed host.nft
	hostRules string
)

// block は、利用者に割り当てるポートの範囲。ゼロ値は「割当なし」を表す。
type block struct{ first, last uint16 }

func (b block) contains(src netip.AddrPort) bool {
	return src.Addr().String() == publicIP && b.first <= src.Port() && src.Port() <= b.last
}

// lab は、1 つのセグメントに VPN サーバー（gw）、外のサーバー、利用者の端末を置いたもの。
// gw の口は eth0 だけなので、ESP も、変換した後の通信も、同じ口を通る。
//
//	端末 ==ESP==> gw（eth0）--公開 IP に変換--> server
type lab struct {
	gw, server vmtest.NS
	users      []*user

	mu sync.Mutex
	// replies は、server に届いた通信の相手（"tcp 203.0.113.32:1024" の形）に返信する関数。
	replies map[string]func() error
}

type user struct {
	ns           vmtest.NS
	outer, inner string
	spi          int
	block        block
}

// newLab は、利用者ごとに ESP トンネルを張り、設計どおりのルールを読み込む。
func newLab(t *testing.T, blocks ...block) *lab {
	t.Helper()
	l := &lab{gw: vmtest.NewNS(t), server: vmtest.NewNS(t), replies: map[string]func() error{}}
	// server は、全員がつながるブリッジを兼ねる。
	ip(t, l.server, `
		link add br0 type bridge
		addr add 203.0.113.200/24 dev br0
		link set br0 up
		addr add 192.0.2.10/32 dev lo
		addr add 192.0.2.20/32 dev lo`)
	l.attach(t, l.gw, "gw", gwAddr)
	ip(t, l.gw, `
		link add pba-pub type dummy
		link set pba-pub up
		addr add `+publicIP+`/32 dev pba-pub
		route add default via 203.0.113.200`)
	l.gw.Run(t, "sysctl", "-qw", "net.ipv4.ip_forward=1")

	for i, b := range blocks {
		u := &user{
			ns:    vmtest.NewNS(t),
			outer: fmt.Sprintf("203.0.113.%d", 101+i),
			inner: fmt.Sprintf("100.64.1.%d", 10+i),
			spi:   0x1000 + 0x10*i,
			block: b,
		}
		l.users = append(l.users, u)
		l.attach(t, u.ns, fmt.Sprintf("user%d", i), u.outer)
		ip(t, u.ns, `
			addr add `+u.inner+`/32 dev lo
			route add default via `+gwAddr+` src `+u.inner)
		ip(t, l.gw, u.states("add")+u.policies("add", "in", "fwd", "out"))
		ip(t, u.ns, u.states("add")+u.policies("add", "out", "", "in"))
	}

	l.watch(t)
	l.serve(t, server1)
	l.serve(t, server2)
	l.load(t, pbaRules, hostRules)
	return l
}

// attach は、ns の eth0 をセグメントにつなぐ。
func (l *lab) attach(t *testing.T, ns vmtest.NS, port, addr string) {
	t.Helper()
	vmtest.Connect(t, vmtest.End{NS: ns, Iface: "eth0", Addr: addr + "/24"}, vmtest.End{NS: l.server, Iface: port})
	ip(t, l.server, "link set "+port+" master br0")
}

// ip は、ip コマンドの続きを 1 行に 1 つ書いたものを、まとめて実行する。
func ip(t *testing.T, ns vmtest.NS, lines string) {
	t.Helper()
	cmd := ns.Command("ip", "-batch", "-")
	cmd.Stdin = strings.NewReader(lines)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ip -batch: %v\n%s\n%s", err, lines, out)
	}
}

// states は、行きと帰りの SA を追加または削除する。
func (u *user) states(verb string) string {
	var key string
	if verb == "add" {
		key = " mode tunnel reqid " + strconv.Itoa(u.spi) + " aead rfc4106(gcm(aes)) 0x" + strings.Repeat("11", 20) + " 128"
	}
	return fmt.Sprintf("\nxfrm state %s src %s dst %s proto esp spi %d%s", verb, u.outer, gwAddr, u.spi, key) +
		fmt.Sprintf("\nxfrm state %s src %s dst %s proto esp spi %d%s", verb, gwAddr, u.outer, u.spi+1, key)
}

// policies は、端末から gw への通信に使う 2 つの向きと、gw から端末への向きのポリシーを
// 追加または削除する。空の向きは飛ばす。
func (u *user) policies(verb, up, upForward, down string) string {
	var lines string
	for _, p := range []struct{ dir, src, dst, from, to string }{
		{up, u.inner + "/32", "0.0.0.0/0", u.outer, gwAddr},
		{upForward, u.inner + "/32", "0.0.0.0/0", u.outer, gwAddr},
		{down, "0.0.0.0/0", u.inner + "/32", gwAddr, u.outer},
	} {
		if p.dir == "" {
			continue
		}
		lines += fmt.Sprintf("\nxfrm policy %s src %s dst %s dir %s", verb, p.src, p.dst, p.dir)
		if verb == "add" {
			lines += fmt.Sprintf(" tmpl src %s dst %s proto esp reqid %d mode tunnel", p.from, p.to, u.spi)
		}
	}
	return lines
}

// disconnect は、gw から利用者の SA とポリシーを消す。NAT の設定は残る。
func (l *lab) disconnect(t *testing.T, u *user) {
	t.Helper()
	ip(t, l.gw, u.policies("delete", "in", "fwd", "out")+u.states("delete"))
}

// load は、gw のルールを入れ替え、利用者の割当を入れる。
func (l *lab) load(t *testing.T, pba, host string) {
	t.Helper()
	rules := "table ip pba\ndelete table ip pba\ntable inet pba_host\ndelete table inet pba_host\n" + pba + host
	for _, u := range l.users {
		if u.block != (block{}) {
			rules += fmt.Sprintf("add element ip pba snat_map { %s : %s . %d-%d }\nadd element ip pba leased { %s }\n",
				u.inner, publicIP, u.block.first, u.block.last, u.inner)
		}
	}
	l.gw.Nft(t, rules)
}

// replace は、ルールの中に 1 つだけある old を new に変える。
// ルールの書き方が変わって何も変えられなくなったら、テストを止める。
func replace(t *testing.T, rules, old, new string) string {
	t.Helper()
	if n := strings.Count(rules, old); n != 1 {
		t.Fatalf("ルールに %q が %d 個ある", old, n)
	}
	return strings.Replace(rules, old, new, 1)
}

// without は、part を含むただ 1 つの行を外す。
func without(t *testing.T, rules, part string) string {
	t.Helper()
	for line := range strings.Lines(rules) {
		if strings.Contains(line, part) {
			return replace(t, replace(t, rules, part, part), line, "")
		}
	}
	t.Fatalf("ルールに %q がない", part)
	return ""
}

// packet は、gw の eth0 から平文で出た通信の種類。
// port は送信元ポート。TCP と UDP 以外では、ヘッダーの最初の 2 バイトが入る。
type packet struct {
	src, dst netip.Addr
	proto    string
	port     uint16
}

// watch は、gw の eth0 から出た ESP 以外の IPv4 パケットを、線の反対側ですべて記録する。
// 試験の対象と同じカーネルの判断に頼らないよう、server の側で見る。
func (l *lab) watch(t *testing.T) {
	t.Helper()
	l.server.Nft(t, `table netdev watch {
		set packets {
			typeof ip saddr . ip daddr . ip protocol . th sport
			size 65535
			flags dynamic
		}
		chain ingress {
			type filter hook ingress device "gw" priority 0;
			ip protocol != esp update @packets { ip saddr . ip daddr . ip protocol . th sport }
		}
	}`)
}

// packets は、これまでに gw から出た通信の一覧を返す。
func (l *lab) packets(t *testing.T) []packet {
	t.Helper()
	out := l.server.Run(t, "nft", "-j", "list", "set", "netdev", "watch", "packets")
	var list struct {
		Nftables []struct {
			Set struct {
				Elem []struct{ Concat [4]any }
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var packets []packet
	for _, object := range list.Nftables {
		for _, elem := range object.Set.Elem {
			port, err := strconv.ParseUint(fmt.Sprint(elem.Concat[3]), 10, 16)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			packets = append(packets, packet{
				src:   netip.MustParseAddr(fmt.Sprint(elem.Concat[0])),
				dst:   netip.MustParseAddr(fmt.Sprint(elem.Concat[1])),
				proto: fmt.Sprint(elem.Concat[2]),
				port:  uint16(port),
			})
		}
	}
	return packets
}

func (l *lab) forgetPackets(t *testing.T) {
	t.Helper()
	l.server.Run(t, "nft", "flush", "set", "netdev", "watch", "packets")
}

// checkPackets は、gw から出た平文が、どれも誰かに割り当てた公開 IP とポートからの
// TCP か UDP だったことを確かめる。接続できなかった通信の分も含む。
func (l *lab) checkPackets(t *testing.T) {
	t.Helper()
	packets := l.packets(t)
	if len(packets) == 0 {
		t.Error("gw から出た通信が 1 つも記録されていない")
	}
	for _, p := range packets {
		assigned := slices.ContainsFunc(l.users, func(u *user) bool {
			return u.block.contains(netip.AddrPortFrom(p.src, p.port))
		})
		if !assigned || (p.proto != "tcp" && p.proto != "udp") {
			t.Errorf("割当の範囲外の通信が出た: %+v", p)
		}
	}
}

// serve は、相手から見た送信元を答えるサーバーを、TCP と UDP の両方で動かす。
func (l *lab) serve(t *testing.T, addr string) {
	t.Helper()
	var tcp net.Listener
	var udp net.PacketConn
	var tcpErr, udpErr error
	err := l.server.Do(func() {
		tcp, tcpErr = net.Listen("tcp4", addr)
		udp, udpErr = net.ListenPacket("udp4", addr)
	})
	if err := cmp.Or(err, tcpErr, udpErr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tcp.Close(); udp.Close() })

	answer := func(network string, client net.Addr, write func([]byte) (int, error)) {
		reply := func() error { _, err := write([]byte(client.String())); return err }
		l.mu.Lock()
		l.replies[network+" "+client.String()] = reply
		l.mu.Unlock()
		reply()
	}
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				answer("tcp", conn.RemoteAddr(), conn.Write)
				io.Copy(io.Discard, conn)
			}()
		}
	}()
	go func() {
		buf := make([]byte, 1500)
		for {
			_, client, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			answer("udp", client, func(b []byte) (int, error) { return udp.WriteTo(b, client) })
		}
	}()
}

// reply は、前に届いた通信の相手に、server からもう一度送る。
func (l *lab) reply(t *testing.T, network string, client netip.AddrPort) {
	t.Helper()
	l.mu.Lock()
	reply := l.replies[network+" "+client.String()]
	l.mu.Unlock()
	if reply == nil {
		t.Fatalf("%s %s からの通信を受けていない", network, client)
	}
	if err := reply(); err != nil {
		t.Fatal(err)
	}
}

// flow は、端末と外のサーバーとの間で成立した通信。src は、サーバーから見た送信元。
type flow struct {
	net.Conn
	src netip.AddrPort
}

// connect は、端末の VPN アドレスから通信を始め、サーバーの答えを待つ。
// 成立した通信は、テストが終わるまで開いたままにする。sport が 0 なら、端末の OS が選ぶ。
func (u *user) connect(t *testing.T, network string, sport int, dst string, timeout time.Duration) (flow, error) {
	conn, err := dial(u.ns, network, net.JoinHostPort(u.inner, strconv.Itoa(sport)), dst, timeout)
	if err != nil {
		return flow{}, err
	}
	t.Cleanup(func() { conn.Close() })
	if network == "udp" {
		if _, err := conn.Write([]byte("x")); err != nil {
			return flow{}, err
		}
	}
	src, err := readAnswer(conn, timeout)
	return flow{conn, src}, err
}

// readAnswer は、サーバーの答え（サーバーから見た送信元）を 1 つ読む。
func readAnswer(conn net.Conn, timeout time.Duration) (netip.AddrPort, error) {
	conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 100)
	n, err := conn.Read(buf)
	if err != nil {
		return netip.AddrPort{}, err
	}
	return netip.ParseAddrPort(string(buf[:n]))
}

// mustConnect は、通信が成立し、送信元が利用者の割当に収まることを確かめる。
func (u *user) mustConnect(t *testing.T, network string, sport int, dst string) flow {
	t.Helper()
	f, err := u.connect(t, network, sport, dst, patience)
	if err != nil {
		t.Fatalf("%s の %s（送信元ポート %d）が %s に届かない: %v", u.inner, network, sport, dst, err)
	}
	if !u.block.contains(f.src) {
		t.Errorf("%s の %s（送信元ポート %d）の送信元が %s になった。割当は %s の %d-%d",
			u.inner, network, sport, f.src, publicIP, u.block.first, u.block.last)
	}
	return f
}

func dial(ns vmtest.NS, network, src, dst string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: timeout}
	switch local := netip.MustParseAddrPort(src); network {
	case "tcp":
		d.LocalAddr = net.TCPAddrFromAddrPort(local)
	case "udp":
		d.LocalAddr = net.UDPAddrFromAddrPort(local)
	}
	var conn net.Conn
	var dialErr error
	err := ns.Do(func() { conn, dialErr = d.Dial(network, dst) })
	return conn, cmp.Or(err, dialErr)
}

// send は、返事を待たずに UDP を 1 つ送る。
func send(t *testing.T, ns vmtest.NS, src, dst string) {
	t.Helper()
	conn, err := dial(ns, "udp", src, dst, patience)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
}

// expect は、want が true なら happened が成り立つまで待ち、
// false ならしばらく待っても成り立たないことを確かめる。
func expect(t *testing.T, want bool, what string, happened func() bool) {
	t.Helper()
	if !want {
		time.Sleep(silence)
		if happened() {
			t.Errorf("起きてはいけない: %s", what)
		}
		return
	}
	for deadline := time.Now().Add(patience); !happened(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("起きなかった: %s", what)
		}
	}
}

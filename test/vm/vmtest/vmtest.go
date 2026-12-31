// Package vmtest は、VM の中で動かすテストの共通部品。
package vmtest

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// Main は、VM の中でだけテストを動かす。ネットワークの設定を変えるので、
// go test ./... で手元や CI のマシンを直接書き換えないようにする。
// VM で動かすテストのパッケージは、TestMain から必ずこれを呼ぶ。
func Main(m *testing.M) {
	if os.Getenv("PBA_VM_TEST") != "1" {
		fmt.Println("VM の外なので動かさない。go run ./test/vm を使う。")
		return
	}
	os.Exit(m.Run())
}

// NS は、ネットワーク名前空間の名前。
type NS string

var nsCount atomic.Int32

// NewNS は、空の名前空間を作る。テストが終わると消える。
func NewNS(t testing.TB) NS {
	t.Helper()
	ns := NS(fmt.Sprintf("vmtest%d", nsCount.Add(1)))
	run(t, exec.Command("ip", "netns", "add", string(ns)))
	t.Cleanup(func() { run(t, exec.Command("ip", "netns", "del", string(ns))) })
	ns.Run(t, "ip", "link", "set", "lo", "up")
	return ns
}

// Command は、名前空間の中で動くコマンドを作る。
func (ns NS) Command(args ...string) *exec.Cmd {
	return exec.Command("ip", append([]string{"netns", "exec", string(ns)}, args...)...)
}

// Run は、名前空間の中でコマンドを動かし、出力を返す。失敗したらテストを止める。
func (ns NS) Run(t testing.TB, args ...string) string {
	t.Helper()
	return run(t, ns.Command(args...))
}

// Do は、名前空間の中で f を動かす。f の中で開いたソケットは、f が終わった後も
// その名前空間に属する。f は別の goroutine で動くので、中で t.Fatal を呼ばない。
func (ns NS) Do(f func()) error {
	done := make(chan error, 1)
	go func() {
		// 解除せずに終わることで、名前空間を変えたスレッドを使い回させない。
		runtime.LockOSThread()
		err := ns.enter()
		if err == nil {
			f()
		}
		done <- err
	}()
	return <-done
}

// enter は、今のスレッドを名前空間に移す。
func (ns NS) enter() error {
	// amd64 の syscall パッケージには setns の番号がなく、Mac でのビルドには CLONE_NEWNET がない。
	const cloneNewNet = 0x40000000
	setns := map[string]uintptr{"amd64": 308, "arm64": 268}[runtime.GOARCH]
	file, err := os.Open("/run/netns/" + string(ns))
	if err != nil {
		return err
	}
	defer file.Close()
	if _, _, errno := syscall.Syscall(setns, file.Fd(), cloneNewNet, 0); errno != 0 {
		return fmt.Errorf("setns %s: %w", ns, errno)
	}
	return nil
}

// Nft は、名前空間に nftables のルールを読み込む。
func (ns NS) Nft(t testing.TB, ruleset string) {
	t.Helper()
	cmd := ns.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	run(t, cmd)
}

// Ping は、名前空間から addr に ping が通るかを返す。
// 応答がない以外の理由で失敗したら、テストを止める。
func (ns NS) Ping(t testing.TB, addr string) bool {
	t.Helper()
	cmd := ns.Command("ping", "-n", "-c", "2", "-i", "0.2", "-W", "1", addr)
	out, err := cmd.CombinedOutput()
	if err != nil && cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
	}
	return err == nil
}

// End は、2 つの名前空間をつなぐ線の片側。Addr は 192.0.2.1/24 の形で書く。
// 空なら、アドレスを付けない。
type End struct {
	NS    NS
	Iface string
	Addr  string
}

// Connect は、2 つの名前空間を veth でつなぐ。
func Connect(t testing.TB, a, b End) {
	t.Helper()
	run(t, exec.Command("ip", "link", "add", a.Iface, "netns", string(a.NS),
		"type", "veth", "peer", "name", b.Iface, "netns", string(b.NS)))
	for _, end := range []End{a, b} {
		if end.Addr != "" {
			end.NS.Run(t, "ip", "addr", "add", end.Addr, "dev", end.Iface)
		}
		end.NS.Run(t, "ip", "link", "set", end.Iface, "up")
	}
}

func run(t testing.TB, cmd *exec.Cmd) string {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
	}
	return string(out)
}

# VM のテスト

Debian 13 の公式 cloud image を QEMU で起動し、その中で root として Go のテストを動かす。コンテナはホストのカーネルを使うので、本番と同じ Debian のカーネルでの動作はこのテストで確かめる。

## 動かし方

リポジトリのルートで動かす。手元の Mac でも CI でも同じコマンドを使う。

```bash
go run ./test/vm
```

必要なものは Go と QEMU だけである。

| 環境 | QEMU | 仮想化 |
|---|---|---|
| Mac（Apple Silicon） | `brew install qemu` | HVF |
| Linux（amd64） | `apt install qemu-system-x86` | KVM。`/dev/kvm` を読み書きできること |

仮想化が使えないときは、遅いエミュレーションに切り替えずに失敗する。VM の CPU はホストと同じなので、Mac では arm64、CI では amd64 のカーネルを確かめることになる。

```bash
go run ./test/vm -run TestXfrmESP          # テストを選ぶ
go run ./test/vm ./test/vm/tests/smoke     # パッケージを選ぶ
go run ./test/vm -timeout 3m -logs /tmp/vm-logs  # 制限時間とログの場所を変える
```

- 1 つでもテストが失敗すると、終了コードが 0 以外になる。VM が起動しない場合、途中で落ちた場合、制限時間（既定は 5 分）を過ぎた場合、`-run` に合うテストが 1 つもない場合も同じである。
- 失敗すると、テストの出力（`test.log`）と VM のコンソール（`console.log`）を残し、その場所を表示する。CI では `vm-logs` という名前の artifact になる。
- VM への変更は、終了すると消える。中断しても、自分が起動した VM だけを止める。

## 仕組み

1. `image.go` で固定した版のイメージを用意する。キャッシュ（Mac は `~/Library/Caches/internet-service-vm`、Linux は `~/.cache/internet-service-vm`）にあっても、毎回チェックサムを確かめる。
2. テストを Linux 用にビルドし、`guest.sh` と一緒に読み取り専用のディスクとして VM に渡す。
3. VM の中で cloud-init が `guest.sh` を動かす。パッケージを入れ、すべてのテストを動かし、結果をホストに返して電源を切る。

カーネルの版は、イメージの版で決まる。パッケージは実行のたびに Debian のリポジトリから入れるので、VM からインターネットに出られる必要がある。

使っているのは `genericcloud` のイメージで、カーネルは `linux-image-cloud` である。通常の `linux-image` より、含まれるドライバーが少ない。

## テストの足し方

1. `test/vm/tests/` の下に、名前の重ならないパッケージを作る。`test/vm/tests/` の下のテストは、すべて自動で動く。
2. `TestMain` から `vmtest.Main` を呼ぶ。`go test ./...` でも読み込まれるため、これがないと VM の外で設定を変えてしまう。
3. 必要なパッケージを `guest.sh` の `packages` に足す。サービスは自動では起動しないので、テストの中で起動する。

```go
package nat

import (
	"testing"

	"jogiken.com/internet/pba-manager/test/vm/vmtest"
)

func TestMain(m *testing.M) { vmtest.Main(m) }

func TestExample(t *testing.T) {
	client, server := vmtest.NewNS(t), vmtest.NewNS(t)
	vmtest.Connect(t,
		vmtest.End{NS: client, Iface: "eth0", Addr: "192.0.2.1/24"},
		vmtest.End{NS: server, Iface: "eth0", Addr: "192.0.2.2/24"})
	server.Nft(t, `table inet example { }`)
	if !client.Ping(t, "192.0.2.2") {
		t.Error("通信できない")
	}
}
```

- 名前空間は、テストが終わると消える。VM 全体の設定（sysctl など）を変えたときは、テストの中で元に戻す。
- 「通信できない」ことを確かめるときは、遮断を外すと通ることも確かめる。別の理由で通らないだけの場合に気付けるようにするためである。
- VM に渡るのはテストの実行ファイルだけである。設定ファイルなどを使うときは `go:embed` で埋め込む。
- 名前空間の中でサーバーなどを動かすときは、`ns.Command` で `*exec.Cmd` を作る。
- 名前空間の中で Go のソケットを開くときは、`ns.Do` を使う。

## イメージの版の更新

`image.go` の `imageBase` とファイル名の版を変え、同じ場所にある `SHA512SUMS` から 2 つのチェックサムを写す。

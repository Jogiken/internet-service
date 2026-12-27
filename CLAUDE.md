# 作業の決まり

このリポジトリは v2 に作り直している途中で、1 本の PR を 1 つのセッションで作る。会話、コミット、PR の説明は日本語で書く。

## PR

- 1 つの PR では 1 つのことだけをする。テストと自動生成を除いて 400 行までを目安とし、超えそうなら分ける。
- どの PR をマージした時点でも、`main` のビルドとテストが通るようにする。
- 機能のテストは、その機能と同じ PR に入れる。
- 新しい仕組みは現行のものと並べて作り、置き換えが済んでから古いものを消す。追加と削除を同じ PR に混ぜない。

## 設計書

v2 の設計書は Git に入れていない。元のチェックアウト（`git worktree list` の先頭）の `docs/redesign.md` にある。

- 読むだけにする。書き換えたり、コピーをコミットしたりしない。
- 設計と食い違う点を見つけたら、勝手に変えずに報告する。

## 公開リポジトリに書かないもの

このリポジトリは公開されている。実際のアドレス、ホスト名、学内の構成を、コード、コメント、コミット、PR の説明に書かない。例には RFC 5737 のアドレス（`192.0.2.0/24`、`198.51.100.0/24`、`203.0.113.0/24`）や `example.ac.jp` を使う。

## CI と同じ検査

PR を出す前に、リポジトリのルートで動かす。`gofmt` と `go mod tidy` は、何も表示されなければよい。

```bash
gofmt -l .
go mod tidy -diff
go vet ./...
go build ./...
go test -race -count=1 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
```

DB のテストは本物の PostgreSQL 17 を使い、`PBA_TEST_PG_DSN` がなければ飛ばされる（CI では失敗する）。上の検査の前に次のように起動し、終わったら `docker rm -f pba-test-pg` で消す。名前かポート（55432）がほかと重なるときは変え、自分で起動したものだけを消す。

```bash
docker run --rm -d --name pba-test-pg -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1:55432:5432 postgres:17
export PBA_TEST_PG_DSN='postgres://postgres@127.0.0.1:55432/postgres?sslmode=disable'
```

DB を使うテストは、`internal/pgtest` でテストごとに空のデータベースを作る。

シェルスクリプトか PHP を変えたときは、次も動かす。

```bash
git ls-files -z '*.sh' | xargs -0 docker run --rm -v "$PWD:/mnt" koalaman/shellcheck:v0.9.0 --severity=warning
git ls-files -z '*.php' | xargs -0 -n1 docker run --rm -v "$PWD:/app" -w /app php:8.3-cli-alpine php -l
```

govulncheck の版を変えるときは、`.github/workflows/ci.yml` とこのファイルの両方をそろえる。

// Package pgtest は、本物の PostgreSQL を使うテストに空のデータベースを用意する。
package pgtest

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// EnvDSN は、データベースを作れるユーザーの接続先を URL 形式で渡す環境変数。
const EnvDSN = "PBA_TEST_PG_DSN"

// New は、このテストだけが使う空のデータベースを作り、その DSN を返す。
// データベースはテストの終わりに消す。
//
// 接続先が渡されていなければテストを飛ばす。ただし CI では失敗させる。
// GitHub Actions は環境変数 CI を必ず設定するので、設定漏れで飛ばされることはない。
func New(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv(EnvDSN)
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s must be set in CI", EnvDSN)
		}
		t.Skipf("%s is not set", EnvDSN)
	}
	u, err := url.Parse(dsn)
	if err != nil || !strings.HasPrefix(u.Scheme, "postgres") {
		t.Fatalf("%s must be a postgres:// URL", EnvDSN)
	}

	name := "pba_test_" + strings.ToLower(rand.Text())
	exec := func(sql string) {
		t.Helper()
		// 後片付けのときには t.Context() が取り消されているので使わない。
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("connect to %s: %v", EnvDSN, err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("CREATE DATABASE " + name)
	t.Cleanup(func() { exec("DROP DATABASE " + name + " WITH (FORCE)") })

	u.Path = "/" + name
	return u.String()
}

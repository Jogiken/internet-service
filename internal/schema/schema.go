// Package schema は v2 の PostgreSQL スキーマと、その適用を受け持つ。
//
// スキーマを変えるときは migrations/ に次の番号の SQL ファイルを足す。
// 適用済みのファイルは書き換えない。1 ファイルを 1 トランザクションで適用するので、
// ファイルの中に BEGIN、COMMIT、ROLLBACK は書かない。
package schema

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var embedded embed.FS

// lockKey は migrate どうしを直列にする advisory lock の番号。
// 値に意味はないが、ほかの用途の advisory lock と重ねてはいけない。
const lockKey int64 = 0x7062612d6d696772 // "pba-migr"

var fileName = regexp.MustCompile(`^([0-9]{4})_[a-z0-9_]+\.sql$`)

type migration struct {
	version  int
	name     string
	sql      string
	checksum string
}

// Migrate は未適用のマイグレーションを番号順に適用し、適用したファイル名を返す。
// 途中で失敗したときは、それまでに適用できたものとエラーの両方を返す。
func Migrate(ctx context.Context, dsn string) ([]string, error) {
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		return nil, err
	}
	return migrate(ctx, dsn, sub)
}

func migrate(ctx context.Context, dsn string, fsys fs.FS) ([]string, error) {
	known, err := load(fsys)
	if err != nil {
		return nil, err
	}
	if dsn == "" {
		return nil, errors.New("postgres DSN is required")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// パーサーのエラーには、パスワードを含む DSN が入ることがある。
		return nil, errors.New("invalid postgres DSN")
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	// advisory lock はセッション単位で取るので、接続を閉じれば必ず外れる。
	defer conn.Close(context.WithoutCancel(ctx))

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		return nil, fmt.Errorf("acquire migration lock: %w", err)
	}
	if _, err := conn.Exec(ctx, `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    integer     PRIMARY KEY,
    name       text        NOT NULL,
    checksum   text        NOT NULL,  -- ファイルの SHA-256
    applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
)`); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	pending, err := findPending(ctx, conn, known)
	if err != nil {
		return nil, err
	}

	var applied []string
	for _, m := range pending {
		if err := apply(ctx, conn, m); err != nil {
			return applied, fmt.Errorf("apply %s: %w", m.name, err)
		}
		applied = append(applied, m.name)
	}
	return applied, nil
}

// load はマイグレーションを番号順に読む。番号は 1 から始まる連番でなければならない。
func load(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".") // ファイル名の順に返る
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		match := fileName.FindStringSubmatch(e.Name())
		if match == nil {
			return nil, fmt.Errorf("migration %s: name must look like 0001_name.sql", e.Name())
		}
		version, err := strconv.Atoi(match[1])
		if err != nil {
			return nil, fmt.Errorf("migration %s: %w", e.Name(), err)
		}
		if want := len(out) + 1; version != want {
			return nil, fmt.Errorf("migration %s: expected number %04d (duplicate or missing number)", e.Name(), want)
		}
		sql, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, fmt.Errorf("migration %s: %w", e.Name(), err)
		}
		sum := sha256.Sum256(sql)
		out = append(out, migration{version, e.Name(), string(sql), hex.EncodeToString(sum[:])})
	}
	if len(out) == 0 {
		return nil, errors.New("no migrations found")
	}
	return out, nil
}

// findPending は適用済みの記録を known と照合し、まだ適用していないものを返す。
func findPending(ctx context.Context, conn *pgx.Conn, known []migration) ([]migration, error) {
	rows, err := conn.Query(ctx, `SELECT version, name, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	applied, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m migration, err error) {
		err = row.Scan(&m.version, &m.name, &m.checksum)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	for i, a := range applied {
		if a.version > len(known) {
			return nil, fmt.Errorf("database has migration %s, but this binary only knows up to %04d; use a newer binary", a.name, len(known))
		}
		if a.version != i+1 {
			return nil, fmt.Errorf("database has migration %s, but %04d is not recorded as applied", a.name, i+1)
		}
		if a.checksum != known[i].checksum {
			return nil, fmt.Errorf("migration %s was changed after it had been applied", known[i].name)
		}
	}
	return known[len(applied):], nil
}

// apply は 1 ファイルの変更と適用済みの記録を、同じトランザクションで確定する。
func apply(ctx context.Context, conn *pgx.Conn, m migration) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// 引数がないので simple protocol になり、複数の文をまとめて送れる。
		if _, err := tx.Exec(ctx, m.sql); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
			m.version, m.name, m.checksum)
		return err
	})
}

package schema

import (
	"context"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"jogiken.com/internet/pba-manager/internal/pgtest"
)

func files(nameAndSQL ...string) fs.FS {
	m := fstest.MapFS{}
	for i := 0; i < len(nameAndSQL); i += 2 {
		m[nameAndSQL[i]] = &fstest.MapFile{Data: []byte(nameAndSQL[i+1])}
	}
	return m
}

func connect(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func queryStrings(t *testing.T, conn *pgx.Conn, sql string) []string {
	t.Helper()
	rows, err := conn.Query(context.Background(), sql)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// snapshot は、テーブルと索引の実体と、適用の記録を並べて返す。
// xmin は行を書き換えると変わるので、同じ値での上書きも見つかる。
func snapshot(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	return append(
		queryStrings(t, conn, `SELECT format('%s %s %s %s', relname, oid, relfilenode, xmin)
			FROM pg_class WHERE relnamespace = 'public'::regnamespace ORDER BY relname`),
		queryStrings(t, conn, `SELECT format('%s %s %s', m, m.xmin, m.ctid) FROM schema_migrations m ORDER BY version`)...)
}

func mustMigrate(t *testing.T, dsn string, fsys fs.FS, want ...string) {
	t.Helper()
	applied, err := migrate(t.Context(), dsn, fsys)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(applied, want) {
		t.Fatalf("applied %q, want %q", applied, want)
	}
}

func wantMigrateError(t *testing.T, dsn string, fsys fs.FS, wantErr string, wantApplied ...string) {
	t.Helper()
	applied, err := migrate(t.Context(), dsn, fsys)
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("error %v, want one containing %q", err, wantErr)
	}
	if !reflect.DeepEqual(applied, wantApplied) {
		t.Fatalf("applied %q, want %q", applied, wantApplied)
	}
}

func TestLoad(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fsys    fs.FS
		wantErr string
	}{
		{"ok", files("0001_a.sql", "", "0002_b.sql", ""), ""},
		{"empty", files(), "no migrations"},
		{"bad name", files("1_a.sql", ""), "name must look like"},
		{"not sql", files("0001_a.sql", "", "README.md", ""), "name must look like"},
		{"does not start at 1", files("0002_a.sql", ""), "expected number 0001"},
		{"duplicate", files("0001_a.sql", "", "0001_b.sql", ""), "expected number 0002"},
		{"gap", files("0001_a.sql", "", "0003_c.sql", ""), "expected number 0002"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(tc.fsys)
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestMigrateRejectsBadDSN(t *testing.T) {
	if _, err := Migrate(t.Context(), ""); err == nil {
		t.Error("empty DSN accepted")
	}
	_, err := Migrate(t.Context(), "postgres://u:hunter2@[bad")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error %v, want one without the password", err)
	}
}

// 埋め込んだファイルを空の DB に適用でき、2 回目は何も変えない。
func TestMigrateTwice(t *testing.T) {
	t.Parallel()
	dsn := pgtest.New(t)
	applied, err := Migrate(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) == 0 || applied[0] != "0001_init.sql" {
		t.Fatalf("applied %q", applied)
	}
	conn := connect(t, dsn)
	before := snapshot(t, conn)

	applied, err = Migrate(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 0 {
		t.Errorf("second run applied %q", applied)
	}
	if after := snapshot(t, conn); !reflect.DeepEqual(before, after) {
		t.Errorf("second run changed the database\nbefore: %q\nafter:  %q", before, after)
	}
}

// 同時に動かしても全部が成功し、どのファイルも 1 回だけ適用される。
func TestMigrateConcurrently(t *testing.T) {
	t.Parallel()
	dsn := pgtest.New(t)
	fsys := files(
		"0001_a.sql", `CREATE TABLE a (n integer); SELECT pg_sleep(0.2); INSERT INTO a VALUES (1)`,
		"0002_b.sql", `INSERT INTO a VALUES (2)`,
	)
	type result struct {
		applied []string
		err     error
	}
	const n = 8
	results := make(chan result, n)
	for range n {
		go func() {
			applied, err := migrate(t.Context(), dsn, fsys)
			results <- result{applied, err}
		}()
	}
	var applied []string
	for range n {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
		}
		applied = append(applied, r.applied...)
	}
	if want := []string{"0001_a.sql", "0002_b.sql"}; !reflect.DeepEqual(applied, want) {
		t.Errorf("applied %q in total, want %q", applied, want)
	}
	if got := queryStrings(t, connect(t, dsn), `SELECT n::text FROM a ORDER BY n`); !reflect.DeepEqual(got, []string{"1", "2"}) {
		t.Errorf("rows %q", got)
	}
}

// ほかの migrate がロックを持っている間は待ち、中止の指示で待つのをやめる。
func TestMigrateWaitsForLock(t *testing.T) {
	t.Parallel()
	dsn := pgtest.New(t)
	conn := connect(t, dsn)
	if _, err := conn.Exec(t.Context(), `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := Migrate(ctx, dsn); err == nil || !strings.Contains(err.Error(), "migration lock") {
		t.Fatalf("error %v, want a lock error", err)
	}
	if got := queryStrings(t, conn, `SELECT relname::text FROM pg_class WHERE relnamespace = 'public'::regnamespace`); len(got) != 0 {
		t.Errorf("created %q without the lock", got)
	}
}

// 途中のファイルで失敗したら、そのファイルの変更は残らず、直せば続きから進む。
func TestMigrateFailureKeepsNothingOfThatFile(t *testing.T) {
	t.Parallel()
	const a, b, c = `CREATE TABLE a (n integer)`, `CREATE TABLE b (n integer)`, `CREATE TABLE c (n integer)`
	for _, tc := range []struct{ name, broken string }{
		{"in the file", b + `; INSERT INTO a VALUES (1); SELECT 1/0`},
		// ファイルは最後まで動くが、その後の適用済みの記録が主キーの重複で失敗する。
		{"while recording", b + `; INSERT INTO a VALUES (1); INSERT INTO schema_migrations VALUES (2, '', '')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dsn := pgtest.New(t)
			wantMigrateError(t, dsn, files("0001_a.sql", a, "0002_b.sql", tc.broken, "0003_c.sql", c),
				"apply 0002_b.sql", "0001_a.sql")

			const state = `SELECT relname::text FROM pg_class WHERE relkind = 'r' AND relnamespace = 'public'::regnamespace
				UNION ALL SELECT 'recorded ' || version FROM schema_migrations
				UNION ALL SELECT 'row in a' FROM a ORDER BY 1`
			got, want := queryStrings(t, connect(t, dsn), state), []string{"a", "recorded 1", "schema_migrations"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("after failure: %q, want %q", got, want)
			}
			mustMigrate(t, dsn, files("0001_a.sql", a, "0002_b.sql", b, "0003_c.sql", c), "0002_b.sql", "0003_c.sql")
		})
	}
}

// 記録と食い違うときは、未適用のファイルがあっても何も適用しない。
func TestMigrateRejectsMismatch(t *testing.T) {
	t.Parallel()
	const a, b = `CREATE TABLE a (n integer)`, `CREATE TABLE b (n integer)`
	for _, tc := range []struct {
		name    string
		tamper  string // 記録を直接書き換える SQL
		next    fs.FS
		wantErr string
	}{
		{"changed file", "",
			files("0001_a.sql", a+" ", "0002_b.sql", b, "0003_c.sql", `CREATE TABLE c ()`),
			"0001_a.sql was changed"},
		{"newer database", "",
			files("0001_a.sql", a),
			"only knows up to 0001"},
		{"missing record", `DELETE FROM schema_migrations WHERE version = 1`,
			files("0001_a.sql", a, "0002_b.sql", b, "0003_c.sql", `CREATE TABLE c ()`),
			"0001 is not recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dsn := pgtest.New(t)
			mustMigrate(t, dsn, files("0001_a.sql", a, "0002_b.sql", b), "0001_a.sql", "0002_b.sql")
			conn := connect(t, dsn)
			if _, err := conn.Exec(t.Context(), tc.tamper); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, conn)
			wantMigrateError(t, dsn, tc.next, tc.wantErr)
			if after := snapshot(t, conn); !reflect.DeepEqual(before, after) {
				t.Errorf("changed the database\nbefore: %q\nafter:  %q", before, after)
			}
		})
	}
}

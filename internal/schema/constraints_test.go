package schema

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"jogiken.com/internet/pba-manager/internal/pgtest"
)

type stmt struct {
	sql  string
	args []any
}

type cols map[string]any

// insert は base の一部を over で置き換えた行を書く文を返す。
func insert(table string, base, over cols) stmt {
	row := maps.Clone(base)
	maps.Copy(row, over)
	var s stmt
	var marks []string
	names := slices.Sorted(maps.Keys(row))
	for i, name := range names {
		marks = append(marks, fmt.Sprintf("$%d", i+1))
		s.args = append(s.args, row[name])
	}
	// テストの行どうしを結び付けやすいよう、id も指定する。
	s.sql = fmt.Sprintf("INSERT INTO %s (%s) OVERRIDING SYSTEM VALUE VALUES (%s)",
		table, strings.Join(names, ", "), strings.Join(marks, ", "))
	return s
}

// at は、テストで使う日の h 時を返す。
func at(h int) time.Time { return time.Date(2027, 1, 1, h, 0, 0, 0, time.UTC) }

// 以下の関数は、必須の列だけを埋めた正しい行を返す。over で 1 列ずつ変えて試す。

func slot(over cols) stmt {
	return insert("port_slots", cols{"public_ip": "203.0.113.1", "port_start": 1024}, over)
}

func reservation(id int, over cols) stmt {
	return insert("vpn_ip_reservations", cols{
		"id": id, "node_id": "vpn-1", "vpn_ip": fmt.Sprintf("192.0.2.%d", id), "username": "alice", "reserved_at": at(0),
	}, over)
}

// session は、同じ番号の予約に対応するセッションを 203.0.113.1:1024-2047 に作る。
func session(id int, over cols) stmt {
	return insert("vpn_sessions", cols{
		"id": id, "reservation_id": id, "node_id": "vpn-1", "username": "alice", "vpn_ip": fmt.Sprintf("192.0.2.%d", id),
		"public_ip": "203.0.113.1", "port_start": 1024, "port_end": 2047, "started_at": at(1), "last_seen_at": at(1),
	}, over)
}

func endpoint(over cols) stmt {
	return insert("session_endpoints", cols{
		"session_id": 1, "client_ip": "198.51.100.7", "first_seen": at(1), "last_seen": at(1),
	}, over)
}

func node(over cols) stmt {
	return insert("agent_nodes", cols{"node_id": "vpn-1", "epoch": 1, "seq": 1, "last_sync_at": at(0), "boot_id": "boot-1"}, over)
}

func gap(over cols) stmt {
	return insert("record_gaps", cols{"node_id": "vpn-1", "from_at": at(1), "to_at": at(2)}, over)
}

const (
	reservationName   = "vpn_ip_reservations_username_check"
	reservationIP     = "vpn_ip_reservations_vpn_ip_check"
	reservationActive = "vpn_ip_reservations_check"
	reservationEnd    = "vpn_ip_reservations_check1"
	reservationOpen   = "vpn_ip_reservations_open"

	sessionReservation = "vpn_sessions_reservation_id_key"
	sessionFK          = "vpn_sessions_reservation_id_node_id_username_vpn_ip_fkey"
	sessionName        = "vpn_sessions_username_check"
	sessionVPNIP       = "vpn_sessions_vpn_ip_check"
	sessionPublicIP    = "vpn_sessions_public_ip_check"
	sessionPorts       = "vpn_sessions_check"
	sessionGone        = "vpn_sessions_check1"
	sessionEnd         = "vpn_sessions_check2"
	sessionOwner       = "vpn_sessions_one_owner"
	sessionOpen        = "vpn_sessions_open_vpn_ip"
)

func TestConstraints(t *testing.T) {
	t.Parallel()
	dsn := pgtest.New(t)
	if _, err := Migrate(t.Context(), dsn); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, dsn)

	// 予約 1、2 と、02:00 まで続いた 1024-2047 のセッション。重なりを試す土台にする。
	ended := []stmt{reservation(1, nil), reservation(2, nil), session(1, cols{"gone_at": at(2), "ended_at": at(2)})}
	// 同じく、まだ終わっていないセッション。
	open := []stmt{reservation(1, nil), reservation(2, nil), session(1, nil)}
	one := []stmt{reservation(1, nil)}
	// VPN IP を release した後、同じものを予約 2 で渡した状態。
	reused := []stmt{reservation(1, cols{"released_at": at(2)}), reservation(2, cols{"vpn_ip": "192.0.2.1", "reserved_at": at(2)})}

	cases := []struct {
		name  string
		given []stmt
		do    stmt
		want  string // 拒否する制約の名前。空なら許可される
	}{
		// port_slots
		{"slot", nil, slot(nil), ""},
		{"slot: first port", nil, slot(cols{"port_start": 1023}), "port_slots_port_start_check"},
		{"slot: last port", nil, slot(cols{"port_start": 65535}), ""},
		{"slot: port too large", nil, slot(cols{"port_start": 65536}), "port_slots_port_start_check"},
		{"slot: masked IP", nil, slot(cols{"public_ip": "203.0.113.0/27"}), "port_slots_public_ip_check"},
		{"slot: IPv6", nil, slot(cols{"public_ip": "2001:db8::1"}), "port_slots_public_ip_check"},
		{"slot: IPv6/32", nil, slot(cols{"public_ip": "2001:db8::/32"}), "port_slots_public_ip_check"},
		{"slot: same", []stmt{slot(nil)}, slot(nil), "port_slots_public_ip_port_start_key"},
		{"slot: same IP, other port", []stmt{slot(nil)}, slot(cols{"port_start": 1536}), ""},
		{"slot: other IP, same port", []stmt{slot(nil)}, slot(cols{"public_ip": "203.0.113.2"}), ""},

		// vpn_ip_reservations
		{"reservation", nil, reservation(1, nil), ""},
		{"reservation: all name characters", nil, reservation(1, cols{"username": "Az09._@-"}), ""},
		{"reservation: 64 characters", nil, reservation(1, cols{"username": strings.Repeat("a", 64)}), ""},
		{"reservation: 65 characters", nil, reservation(1, cols{"username": strings.Repeat("a", 65)}), reservationName},
		{"reservation: empty name", nil, reservation(1, cols{"username": ""}), reservationName},
		{"reservation: space", nil, reservation(1, cols{"username": "a b"}), reservationName},
		{"reservation: quote", nil, reservation(1, cols{"username": `a"b`}), reservationName},
		{"reservation: Japanese", nil, reservation(1, cols{"username": "日本"}), reservationName},
		{"reservation: accent", nil, reservation(1, cols{"username": "é"}), reservationName},
		{"reservation: full-width letter", nil, reservation(1, cols{"username": "ａ"}), reservationName},
		{"reservation: trailing newline", nil, reservation(1, cols{"username": "alice\n"}), reservationName},
		{"reservation: second line", nil, reservation(1, cols{"username": "alice\n!"}), reservationName},
		{"reservation: masked IP", nil, reservation(1, cols{"vpn_ip": "192.0.2.1/24"}), reservationIP},
		{"reservation: IPv6", nil, reservation(1, cols{"vpn_ip": "2001:db8::1"}), reservationIP},
		{"reservation: activated at once", nil, reservation(1, cols{"activated_at": at(0)}), ""},
		{"reservation: activated before reserved", nil, reservation(1, cols{"activated_at": at(-1)}), reservationActive},
		{"reservation: released at once", nil, reservation(1, cols{"released_at": at(0)}), ""},
		{"reservation: released before reserved", nil, reservation(1, cols{"released_at": at(-1)}), reservationEnd},
		{"reservation: same IP twice", one, reservation(2, cols{"vpn_ip": "192.0.2.1"}), reservationOpen},
		{"reservation: same IP after release", []stmt{reservation(1, cols{"released_at": at(1)})},
			reservation(2, cols{"vpn_ip": "192.0.2.1", "reserved_at": at(1)}), ""},
		{"reservation: same IP on another node", one, reservation(2, cols{"vpn_ip": "192.0.2.1", "node_id": "vpn-2"}), ""},

		// vpn_sessions: 列の値
		{"session", one, session(1, nil), ""},
		{"session: no reservation", nil, session(1, nil), sessionFK},
		{"session: reservation used twice", ended, session(2, cols{"reservation_id": 1, "vpn_ip": "192.0.2.1", "started_at": at(3)}), sessionReservation},
		{"session: other node than reserved", one, session(1, cols{"node_id": "vpn-2"}), sessionFK},
		{"session: other name than reserved", one, session(1, cols{"username": "bob"}), sessionFK},
		{"session: other VPN IP than reserved", one, session(1, cols{"vpn_ip": "192.0.2.9"}), sessionFK},
		{"session: values of another reservation", ended, session(2, cols{"vpn_ip": "192.0.2.1", "started_at": at(3)}), sessionFK},
		{"session: name changed later", ended, stmt{sql: `UPDATE vpn_sessions SET username = 'bob'`}, sessionFK},
		{"session: reserved name changed later", ended, stmt{sql: `UPDATE vpn_ip_reservations SET username = 'bob' WHERE id = 1`}, sessionFK},
		{"session: reservation released later", ended, stmt{sql: `UPDATE vpn_ip_reservations SET released_at = reserved_at WHERE id = 1`}, ""},
		{"session: reservation still referenced", ended, stmt{sql: `DELETE FROM vpn_ip_reservations WHERE id = 1`}, sessionFK},
		{"session: bad name", one, session(1, cols{"username": "a b"}), sessionName},
		{"session: masked VPN IP", one, session(1, cols{"vpn_ip": "192.0.2.1/24"}), sessionVPNIP},
		{"session: IPv6 VPN IP", one, session(1, cols{"vpn_ip": "2001:db8::1"}), sessionVPNIP},
		{"session: masked public IP", one, session(1, cols{"public_ip": "203.0.113.1/27"}), sessionPublicIP},
		{"session: IPv6 public IP", one, session(1, cols{"public_ip": "2001:db8::1"}), sessionPublicIP},
		{"session: port below 1024", one, session(1, cols{"port_start": 1023}), sessionPorts},
		{"session: last ports", one, session(1, cols{"port_start": 65024, "port_end": 65535}), ""},
		{"session: port above 65535", one, session(1, cols{"port_end": 65536}), sessionPorts},
		{"session: one port", one, session(1, cols{"port_end": 1024}), ""},
		{"session: ports reversed", one, session(1, cols{"port_start": 2048, "port_end": 2047}), sessionPorts},
		{"session: gone at once", one, session(1, cols{"gone_at": at(1)}), ""},
		{"session: gone before started", one, session(1, cols{"gone_at": at(0)}), sessionGone},
		{"session: ended without gone", one, session(1, cols{"ended_at": at(2)}), sessionEnd},
		{"session: ended before gone", one, session(1, cols{"gone_at": at(3), "ended_at": at(2)}), sessionEnd},
		{"session: ended when gone", one, session(1, cols{"gone_at": at(2), "ended_at": at(2)}), ""},
		{"session: gone is taken back", []stmt{reservation(1, nil), session(1, cols{"gone_at": at(2)})},
			stmt{sql: `UPDATE vpn_sessions SET gone_at = NULL`}, ""},

		// vpn_sessions: 同じポートを同時に 2 人へ渡さない
		{"owner: same block, open", open, session(2, cols{"started_at": at(5)}), sessionOwner},
		{"owner: same block, waiting for removal", []stmt{reservation(1, nil), reservation(2, nil), session(1, cols{"gone_at": at(2)})},
			session(2, cols{"started_at": at(5)}), sessionOwner},
		{"owner: same block, overlapping past", ended, session(2, cols{"gone_at": at(3), "ended_at": at(3)}), sessionOwner},
		{"owner: smaller block inside", open, session(2, cols{"port_start": 1536}), sessionOwner},
		{"owner: larger block around", open, session(2, cols{"port_end": 5119}), sessionOwner},
		{"owner: one shared port", open, session(2, cols{"port_start": 2047, "port_end": 3070}), sessionOwner},
		{"owner: adjacent block", open, session(2, cols{"port_start": 2048, "port_end": 3071}), ""},
		{"owner: other public IP", open, session(2, cols{"public_ip": "203.0.113.2"}), ""},
		{"owner: starts when the previous one ends", ended, session(2, cols{"started_at": at(2)}), ""},
		{"owner: ends when the next one starts", ended, session(2, cols{"started_at": at(0), "gone_at": at(1), "ended_at": at(1)}), ""},
		{"owner: reopened under another session", append(slices.Clone(ended), session(2, cols{"started_at": at(2)})),
			stmt{sql: `UPDATE vpn_sessions SET ended_at = NULL WHERE id = 1`}, sessionOwner},

		// vpn_sessions: 同じ VPN IP の終わっていないセッションは 1 つだけ
		{"session: same VPN IP, open", append(slices.Clone(reused), session(1, nil)),
			session(2, cols{"vpn_ip": "192.0.2.1", "port_start": 2048, "port_end": 3071}), sessionOpen},
		{"session: same VPN IP after end", append(slices.Clone(reused), session(1, cols{"gone_at": at(2), "ended_at": at(2)})),
			session(2, cols{"vpn_ip": "192.0.2.1", "started_at": at(2)}), ""},
		{"session: same VPN IP on another node",
			[]stmt{reservation(1, nil), reservation(2, cols{"vpn_ip": "192.0.2.1", "node_id": "vpn-2"}), session(1, nil)},
			session(2, cols{"vpn_ip": "192.0.2.1", "node_id": "vpn-2", "port_start": 2048, "port_end": 3071}), ""},

		// session_endpoints
		{"endpoint: IPv4", open, endpoint(nil), ""},
		{"endpoint: IPv6", open, endpoint(cols{"client_ip": "2001:db8::1"}), ""},
		{"endpoint: masked IPv4", open, endpoint(cols{"client_ip": "198.51.100.0/24"}), "session_endpoints_client_ip_check"},
		{"endpoint: masked IPv6", open, endpoint(cols{"client_ip": "2001:db8::/32"}), "session_endpoints_client_ip_check"},
		{"endpoint: same address twice", append(slices.Clone(open), endpoint(nil)), endpoint(nil), "session_endpoints_pkey"},
		{"endpoint: second address", append(slices.Clone(open), endpoint(nil)), endpoint(cols{"client_ip": "198.51.100.8"}), ""},
		{"endpoint: no session", nil, endpoint(nil), "session_endpoints_session_id_fkey"},

		// agent_nodes
		{"node", nil, node(nil), ""},
		{"node: same", []stmt{node(nil)}, node(nil), "agent_nodes_pkey"},
		{"node: another", []stmt{node(nil)}, node(cols{"node_id": "vpn-2"}), ""},

		// record_gaps
		{"gap", nil, gap(nil), ""},
		{"gap: zero length", nil, gap(cols{"to_at": at(1)}), ""},
		{"gap: reversed", nil, gap(cols{"to_at": at(0)}), "record_gaps_check"},
	}
	covered := map[string]bool{}
	for _, tc := range cases {
		covered[tc.want] = true
		t.Run(tc.name, func(t *testing.T) {
			if got := violation(t, conn, tc.given, tc.do); got.ConstraintName != tc.want {
				t.Errorf("rejected by %q (%s), want %q", got.ConstraintName, got.Message, tc.want)
			}
		})
	}

	// 制約を足したのにテストを書き忘れると、ここで失敗する。
	// 自動で振られる id を含む主キーと一意制約は、重なりようがないので除く。
	for _, name := range queryStrings(t, conn, `
		SELECT conname::text FROM pg_constraint
		 WHERE connamespace = 'public'::regnamespace AND conrelid <> 'schema_migrations'::regclass
		   AND contype IN ('c', 'x', 'u', 'f', 'p')
		UNION
		SELECT c.relname::text FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		 WHERE c.relnamespace = 'public'::regnamespace AND i.indisunique AND i.indrelid <> 'schema_migrations'::regclass
		EXCEPT
		SELECT c.conname::text FROM pg_constraint c JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY (c.conkey)
		 WHERE c.contype IN ('p', 'u') AND a.attidentity <> ''`) {
		if !covered[name] {
			t.Errorf("no test case is rejected by %s", name)
		}
	}
}

// 必須の列を NULL にすると拒否される。正しい行が許可されることは TestConstraints で確かめる。
func TestNotNull(t *testing.T) {
	t.Parallel()
	dsn := pgtest.New(t)
	if _, err := Migrate(t.Context(), dsn); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, dsn)
	given := []stmt{reservation(1, nil), reservation(2, nil), session(1, nil)}
	for _, tc := range []struct {
		row     func(cols) stmt
		columns string
	}{
		{slot, "public_ip port_start enabled"},
		{func(c cols) stmt { return reservation(3, c) }, "node_id vpn_ip username reserved_at"},
		{func(c cols) stmt { return session(2, c) },
			"reservation_id node_id username vpn_ip public_ip port_start port_end started_at last_seen_at"},
		{endpoint, "session_id client_ip first_seen last_seen"},
		{node, "node_id epoch seq last_sync_at boot_id"},
		{gap, "node_id from_at to_at"},
	} {
		for _, column := range strings.Fields(tc.columns) {
			do := tc.row(cols{column: nil})
			got := violation(t, conn, given, do)
			if got.Code != "23502" || got.ColumnName != column {
				t.Errorf("%s with NULL %s: got %s %s", do.sql, column, got.Code, got.Message)
			}
		}
	}
}

// セッションを消すと、接続元の履歴も消える。
func TestEndpointsAreDeletedWithSession(t *testing.T) {
	t.Parallel()
	dsn := pgtest.New(t)
	if _, err := Migrate(t.Context(), dsn); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, dsn)
	for _, s := range []stmt{reservation(1, nil), session(1, nil), endpoint(nil), {sql: `DELETE FROM vpn_sessions`}} {
		if _, err := conn.Exec(t.Context(), s.sql, s.args...); err != nil {
			t.Fatal(err)
		}
	}
	if got := queryStrings(t, conn, `SELECT client_ip::text FROM session_endpoints`); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

// 2 つのトランザクションが互いの行を見られないまま同じブロックを書いても、片方しか確定しない。
func TestOneOwnerAcrossTransactions(t *testing.T) {
	t.Parallel()
	dsn := pgtest.New(t)
	if _, err := Migrate(t.Context(), dsn); err != nil {
		t.Fatal(err)
	}
	first, second := connect(t, dsn), connect(t, dsn)
	ctx := t.Context()
	must := func(conn *pgx.Conn, s stmt) {
		t.Helper()
		if _, err := conn.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatal(err)
		}
	}
	must(first, reservation(1, nil))
	must(first, reservation(2, nil))
	must(first, stmt{sql: `BEGIN`})
	must(first, session(1, nil))

	done := make(chan error, 1)
	go func() {
		s := session(2, cols{"port_start": 1536})
		_, err := second.Exec(ctx, s.sql, s.args...)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("second insert did not wait for the first: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	must(first, stmt{sql: `COMMIT`})
	var pgErr *pgconn.PgError
	if err := <-done; !errors.As(err, &pgErr) || pgErr.ConstraintName != sessionOwner {
		t.Errorf("second insert: %v, want a violation of %s", err, sessionOwner)
	}
}

// violation は given の後に do を実行し、DB が返したエラーを返す。拒否されなければ空の値を返す。
// 変更は残さない。
func violation(t *testing.T, conn *pgx.Conn, given []stmt, do stmt) pgconn.PgError {
	t.Helper()
	ctx := context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, s := range given {
		if _, err := tx.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("setup: %s: %v", s.sql, err)
		}
	}
	_, err = tx.Exec(ctx, do.sql, do.args...)
	if err == nil {
		return pgconn.PgError{}
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatal(err)
	}
	return *pgErr
}

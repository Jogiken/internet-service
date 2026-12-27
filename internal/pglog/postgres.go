package pglog

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Session struct {
	Username    string
	VpnIP       string
	PublicIP    string
	PortStart   int
	PortEnd     int
	ClientIP    string
	ConnectedAt time.Time
}

type PGLog struct {
	pool *pgxpool.Pool
}

func New(ctx context.Context, dsn string) (*PGLog, error) {
	if dsn == "" {
		return nil, fmt.Errorf("postgres DSN is required")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// Do not wrap parser details: they may echo a DSN containing a password.
		return nil, fmt.Errorf("invalid postgres DSN")
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "Asia/Tokyo"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("pgx connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("pgx ping: %w", err)
	}
	return &PGLog{pool: pool}, nil
}

func (p *PGLog) Close(ctx context.Context) error {
	p.pool.Close()
	return nil
}

// Migrate creates the pba_sessions table and indexes if they do not exist.
func (p *PGLog) Migrate(ctx context.Context) error {
	_, err := p.pool.Exec(ctx, `
CREATE TABLE IF NOT EXISTS pba_sessions (
    id              BIGSERIAL PRIMARY KEY,
    username        TEXT NOT NULL,
    vpn_ip          INET NOT NULL,
    public_ip       INET NOT NULL,
    port_start      INTEGER NOT NULL,
    port_end        INTEGER NOT NULL,
    client_ip       INET,
    connected_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    disconnected_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS pba_sessions_lookup
    ON pba_sessions (public_ip, port_start, port_end, connected_at, disconnected_at);

CREATE INDEX IF NOT EXISTS pba_sessions_username_time
    ON pba_sessions (username, connected_at DESC);
`)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

// InsertSession records a new session and returns its generated ID.
func (p *PGLog) InsertSession(ctx context.Context, s Session) (int64, error) {
	var id int64
	connAt := s.ConnectedAt
	if connAt.IsZero() {
		connAt = time.Now().UTC()
	}
	var clientIP *string
	if s.ClientIP != "" {
		clientIP = &s.ClientIP
	}
	err := p.pool.QueryRow(ctx, `
INSERT INTO pba_sessions (username, vpn_ip, public_ip, port_start, port_end, client_ip, connected_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id`,
		s.Username, s.VpnIP, s.PublicIP, s.PortStart, s.PortEnd, clientIP, connAt,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("insert session: %w", err)
	}
	return id, nil
}

// CloseSession sets disconnected_at to now() for the given session ID.
func (p *PGLog) CloseSession(ctx context.Context, id int64) error {
	_, err := p.pool.Exec(ctx,
		`UPDATE pba_sessions SET disconnected_at = now() WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("close session %d: %w", id, err)
	}
	return nil
}

// OpenSession is a still-open (disconnected_at IS NULL) pba_sessions row,
// used by reconcile to detect and repair half-open state (§5): a PG session
// left open with no corresponding Redis lease, typically from a crash
// between InsertSession and FinalizeLease.
type OpenSession struct {
	ID        int64
	Username  string
	VpnIP     string
	PublicIP  string
	PortStart int
	PortEnd   int
}

// ListOpenSessions returns all pba_sessions rows that have not been closed.
func (p *PGLog) ListOpenSessions(ctx context.Context) ([]OpenSession, error) {
	rows, err := p.pool.Query(ctx, `
SELECT id, username, host(vpn_ip), host(public_ip), port_start, port_end
FROM pba_sessions
WHERE disconnected_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("list open sessions: %w", err)
	}
	defer rows.Close()

	var result []OpenSession
	for rows.Next() {
		var s OpenSession
		if err := rows.Scan(&s.ID, &s.Username, &s.VpnIP, &s.PublicIP, &s.PortStart, &s.PortEnd); err != nil {
			return nil, fmt.Errorf("scan open session: %w", err)
		}
		result = append(result, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list open sessions: %w", err)
	}
	return result, nil
}

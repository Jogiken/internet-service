-- PBA session log for Abuse investigation.
-- Run as the pba PostgreSQL user (or any superuser).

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

-- Abuse lookup: given public_ip + port + timestamp, find the user.
CREATE INDEX IF NOT EXISTS pba_sessions_lookup
    ON pba_sessions (public_ip, port_start, port_end, connected_at, disconnected_at);

-- Per-user session history.
CREATE INDEX IF NOT EXISTS pba_sessions_username_time
    ON pba_sessions (username, connected_at DESC);

-- Example Abuse query:
--
-- SELECT *
-- FROM pba_sessions
-- WHERE public_ip = '203.0.113.32'
--   AND 44321 BETWEEN port_start AND port_end
--   AND connected_at    <= '2026-07-07 12:34:56+00'
--   AND (disconnected_at IS NULL
--        OR disconnected_at >= '2026-07-07 12:34:56+00');

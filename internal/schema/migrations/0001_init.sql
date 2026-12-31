-- 一度でも適用したファイルは書き換えない（migrate がエラーにする）。
-- スキーマを変えるときは、次の番号のファイルを足す。

-- 割当に使えるポートを slot_size（512）個ずつに区切ったもの。
-- site.yaml から controller が起動時に同期する。手動の init 操作はない。
-- 設定から消えた IP は行を消さず enabled = false にする。
-- 使用中かどうかはここに書かない。vpn_sessions の範囲から求める。
CREATE TABLE port_slots (
    id               integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    public_ip        inet        NOT NULL,
    port_start       integer     NOT NULL CHECK (port_start BETWEEN 1024 AND 65535),
    enabled          boolean     NOT NULL DEFAULT true,
    last_released_at timestamptz,
    last_username    text,          -- 直前の使用者。本人にはすぐ返せる
    UNIQUE (public_ip, port_start),
    CHECK (family(public_ip) = 4 AND masklen(public_ip) = 32)
);

-- VPN IP の予約。1 行 = 1 回のログイン。
CREATE TABLE vpn_ip_reservations (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    node_id        text        NOT NULL,
    vpn_ip         inet        NOT NULL,
    username       text        NOT NULL CHECK (username ~ '^[A-Za-z0-9._@-]{1,64}$'),  -- RADIUS で認証された名前
    reserved_at    timestamptz NOT NULL,
    activated_at   timestamptz,            -- 接続の成立を sync で確認した時刻
    released_at    timestamptz,            -- 別の人に渡してよいと確認した時刻
    release_reason text,                   -- disconnected / expired / recovered
    CHECK (family(vpn_ip) = 4 AND masklen(vpn_ip) = 32),
    CHECK (activated_at IS NULL OR activated_at >= reserved_at),
    CHECK (released_at  IS NULL OR released_at  >= reserved_at),
    UNIQUE (id, node_id, username, vpn_ip)   -- vpn_sessions の外部キーが参照する
);
-- release されていない VPN IP は二重に渡せない
CREATE UNIQUE INDEX vpn_ip_reservations_open
    ON vpn_ip_reservations (node_id, vpn_ip) WHERE released_at IS NULL;

-- 1 行 = 1 人が 1 ブロック（連続したスロット）を使っていた期間。
-- 割当状態と Abuse 記録を兼ねる。
CREATE TABLE vpn_sessions (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    reservation_id bigint    NOT NULL UNIQUE,
    -- 予約からの写し。違う値は下の外部キーが拒否する
    node_id      text        NOT NULL,
    username     text        NOT NULL CHECK (username ~ '^[A-Za-z0-9._@-]{1,64}$'),
    vpn_ip       inet        NOT NULL,
    -- 渡した範囲。スロットを参照せず値で持つので、設定を変えても記録は変わらない
    public_ip    inet        NOT NULL,
    port_start   integer     NOT NULL,
    port_end     integer     NOT NULL,
    started_at   timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL,   -- SA の生存を最後に確認した時刻
    gone_at      timestamptz,            -- SA の消失を検知した時刻
    ended_at     timestamptz,            -- NAT と conntrack から消えたことを確認した時刻
    end_reason   text,                   -- 強制的に切るときは gone_at と同時に入れる
    CHECK (family(vpn_ip) = 4 AND masklen(vpn_ip) = 32),
    CHECK (family(public_ip) = 4 AND masklen(public_ip) = 32),
    CHECK (port_start >= 1024 AND port_end BETWEEN port_start AND 65535),  -- well-known port は渡さない
    FOREIGN KEY (reservation_id, node_id, username, vpn_ip)
        REFERENCES vpn_ip_reservations (id, node_id, username, vpn_ip),
    CHECK (gone_at  IS NULL OR gone_at >= started_at),
    CHECK (ended_at IS NULL OR (gone_at IS NOT NULL AND ended_at >= gone_at)),

    -- 目的 1 をそのまま制約にしたもの。ended_at が NULL の間は「無期限に使用中」。
    -- 範囲の重なりで判定するので、大きさの違うブロック同士にも効く
    CONSTRAINT vpn_sessions_one_owner EXCLUDE USING gist (
        public_ip inet_ops                               WITH =,
        int4range(port_start, port_end, '[]')            WITH &&,
        tstzrange(started_at, ended_at, '[)')            WITH &&
    )
);

-- 同じ VPN IP の終了していないセッションは 1 つだけ
CREATE UNIQUE INDEX vpn_sessions_open_vpn_ip
    ON vpn_sessions (node_id, vpn_ip) WHERE ended_at IS NULL;
-- 使用中のスロットを求めるため
CREATE INDEX vpn_sessions_open
    ON vpn_sessions (public_ip, port_start) WHERE ended_at IS NULL;
CREATE INDEX vpn_sessions_user
    ON vpn_sessions (username, started_at DESC);

-- 接続元アドレスの履歴。回線の切り替え（MOBIKE）で変わる
CREATE TABLE session_endpoints (
    session_id  bigint      NOT NULL REFERENCES vpn_sessions (id) ON DELETE CASCADE,
    client_ip   inet        NOT NULL,
    first_seen  timestamptz NOT NULL,
    last_seen   timestamptz NOT NULL,
    PRIMARY KEY (session_id, client_ip),
    CHECK (masklen(client_ip) = CASE family(client_ip) WHEN 4 THEN 32 ELSE 128 END)
);

-- 古い sync 要求が遅れて届いたときに捨てるための番号
CREATE TABLE agent_nodes (
    node_id      text        PRIMARY KEY,
    epoch        bigint      NOT NULL,   -- agent の起動時刻（ミリ秒）
    seq          bigint      NOT NULL,   -- 起動後の連番
    last_sync_at timestamptz NOT NULL,
    boot_id      text        NOT NULL    -- OS の起動ごとに変わる値。復旧の要否を判定する（§5.7）
);

-- 誰が使っていたか分からない期間（VM の再起動、DB の復元）
CREATE TABLE record_gaps (
    id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    node_id text        NOT NULL,
    from_at timestamptz NOT NULL,
    to_at   timestamptz NOT NULL,
    CHECK (to_at >= from_at)
);

<?php
// ─── 設定（env / Docker secret から取得。既定値に実クレデンシャルは置かない） ──────
// See docs/containerization-migration.md §8, §13.
//
// 必須 env（コントラクト）:
//   WEB_PG_CONNSTR / WEB_PG_CONNSTR_FILE   PostgreSQL 接続文字列 (radius DB)
//   WEB_REDIS_HOST                          Redis ホスト名
//   WEB_REDIS_PORT                          Redis ポート
//   WEB_REDIS_USERNAME                      Redis ACL ユーザー名
//   WEB_REDIS_PASSWORD / WEB_REDIS_PASSWORD_FILE  Redis AUTH パスワード（任意）
//   WEB_OPENAM_URL                          OpenAM 認証エンドポイント URL
//
// `*_FILE` サフィックスは Docker secret 用。ファイル内容を trim して使用する。
// 値が未設定の場合はここで HTTP 500 を返し、error_log に理由を記録して即終了する。

/**
 * env または `<NAME>_FILE`（Docker secret）から設定値を取得する。
 * 両方未設定なら null を返す。ファイル読み込み失敗時は例外的に null 扱い。
 */
function env_or_file(string $name): ?string {
    $file_var = $name . '_FILE';
    $file_path = getenv($file_var);
    if ($file_path !== false && $file_path !== '') {
        $contents = @file_get_contents($file_path);
        if ($contents === false) {
            return null;
        }
        $contents = trim($contents);
        return $contents !== '' ? $contents : null;
    }

    $value = getenv($name);
    if ($value === false || $value === '') {
        return null;
    }
    return $value;
}

/** 必須設定値。未設定なら 500 を返してプロセスを終了する。 */
function required_config(string $name): string {
    $value = env_or_file($name);
    if ($value === null) {
        http_response_code(500);
        error_log("[vpn-register] required configuration '{$name}' is not set (env or {$name}_FILE)");
        header('Content-Type: text/plain; charset=UTF-8');
        echo "サーバの設定が完了していません。管理者に連絡してください。\n";
        exit(1);
    }
    return $value;
}

define('PG_CONNSTR', required_config('WEB_PG_CONNSTR'));
define('REDIS_HOST', required_config('WEB_REDIS_HOST'));
define('REDIS_PORT', (int)required_config('WEB_REDIS_PORT'));
define('REDIS_USERNAME', required_config('WEB_REDIS_USERNAME'));
define('REDIS_PASSWORD', env_or_file('WEB_REDIS_PASSWORD')); // 任意。未設定なら AUTH しない
define('OPENAM_URL', required_config('WEB_OPENAM_URL'));
define('RATE_MAX',      5);
define('RATE_IP_MAX',  30);
define('RATE_WINDOW',   300); // 5 分

$openam_parts = parse_url(OPENAM_URL);
$openam_query = [];
if (is_array($openam_parts) && isset($openam_parts['query'])) {
	parse_str($openam_parts['query'], $openam_query);
}
if (!is_array($openam_parts)
	|| ($openam_parts['scheme'] ?? '') !== 'https'
	|| empty($openam_parts['host'])
	|| isset($openam_parts['user'])
	|| isset($openam_parts['pass'])
	|| isset($openam_parts['fragment'])
	|| array_key_exists('noSession', $openam_query)) {
	http_response_code(500);
	header('Content-Type: text/plain; charset=UTF-8');
	error_log('[vpn-register] WEB_OPENAM_URL must be HTTPS without userinfo, fragment, or noSession parameter');
	echo "サーバの設定が完了していません。管理者に連絡してください。\n";
	exit(1);
}
if (REDIS_PORT < 1 || REDIS_PORT > 65535) {
	http_response_code(500);
	header('Content-Type: text/plain; charset=UTF-8');
	error_log('[vpn-register] WEB_REDIS_PORT is outside 1-65535');
	echo "サーバの設定が完了していません。管理者に連絡してください。\n";
	exit(1);
}

header('X-Content-Type-Options: nosniff');
header('X-Frame-Options: DENY');
header("Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'");
header('Referrer-Policy: no-referrer');
header('Permissions-Policy: camera=(), microphone=(), geolocation=()');
header('Cache-Control: no-store, max-age=0');

// ─── セッション Cookie（Secure/HttpOnly/SameSite） ────────────────────────
// nginx が TLS 終端するため、Secure Cookie は常時有効化する。
session_set_cookie_params([
    'lifetime' => 0,
    'path'     => '/',
    'domain'   => '',
    'secure'   => true,
    'httponly' => true,
    'samesite' => 'Lax',
]);

// ─── ユーティリティ ────────────────────────────────────────────────────────
function h(string $s): string {
    return htmlspecialchars($s, ENT_QUOTES | ENT_SUBSTITUTE, 'UTF-8');
}

function client_ip(): string {
    // nginx の fastcgi_param REMOTE_ADDR を信頼する。X-Forwarded-For は使わない
    // （trusted proxy 限定運用にしていないため §13 の方針どおり不採用）。
    return $_SERVER['REMOTE_ADDR'] ?? '0.0.0.0';
}

// ─── Redis ────────────────────────────────────────────────────────────────
function redis_connect(): Redis {
    $r = new Redis();
	if (!$r->connect(REDIS_HOST, REDIS_PORT, 3.0)) {
		throw new RuntimeException('Redis 接続失敗');
	}
	$r->setOption(Redis::OPT_READ_TIMEOUT, 3.0);
    $password = REDIS_PASSWORD;
    if ($password !== null && $password !== '') {
		if (!$r->auth([REDIS_USERNAME, $password])) {
            throw new RuntimeException('Redis 認証失敗');
        }
    }
    return $r;
}

function rate_key(string $ip, string $username): string {
	return hash('sha256', $ip . "\0" . $username);
}

function pair_scope(string $ip, string $username): string {
	return 'pair:' . rate_key($ip, $username);
}

function ip_scope(string $ip): string {
	return 'ip:' . hash('sha256', $ip);
}

// OpenAM に問い合わせる前に試行枠を原子的に予約する。失敗後の加算では
// 並列リクエストが全て認証先まで到達できるため、必ず事前に加算する。
// KEYS[1] = fail カウンタキー, KEYS[2] = ロックキー
// ARGV[1] = RATE_WINDOW (秒), ARGV[2] = RATE_MAX
// 戻り値: {許可(1/0), カウントまたはロック残り秒数}
const RESERVE_ATTEMPT_LUA = <<<'LUA'
local ttl = redis.call('TTL', KEYS[2])
if ttl > 0 then
    return {0, ttl}
end
local count = redis.call('INCR', KEYS[1])
if count == 1 then
    redis.call('EXPIRE', KEYS[1], ARGV[1])
end
if count > tonumber(ARGV[2]) then
    redis.call('SET', KEYS[2], 1, 'EX', ARGV[1])
    return {0, tonumber(ARGV[1])}
end
return {1, count}
LUA;

/** @return array{0: bool, 1: int} 許可可否と試行番号/残り秒数 */
function reserve_scope(Redis $r, string $scope, int $maximum): array {
	$result = $r->eval(
		RESERVE_ATTEMPT_LUA,
		["vpn:fail:{$scope}", "vpn:locked:{$scope}", (string)RATE_WINDOW, (string)$maximum],
		2
	);
	if (!is_array($result) || count($result) !== 2) {
		throw new RuntimeException('Redis レート制限応答が不正です');
	}
	return [(int)$result[0] === 1, (int)$result[1]];
}

const CANCEL_ATTEMPT_LUA = <<<'LUA'
local count = tonumber(redis.call('GET', KEYS[1]) or '0')
if count <= 1 then
    redis.call('DEL', KEYS[1])
    return 0
end
return redis.call('DECR', KEYS[1])
LUA;

/** 予約した試行を、失敗扱いにせず取り消す。 */
function cancel_scope(Redis $r, string $scope): void {
	$r->eval(CANCEL_ATTEMPT_LUA, ["vpn:fail:{$scope}"], 1);
}

function lock_scope_after_failure(Redis $r, string $scope, int $count, int $maximum): void {
	if ($count >= $maximum) {
		$r->setex("vpn:locked:{$scope}", RATE_WINDOW, '1');
	}
}

/** 成功時に同一 IP・ユーザー組のカウンタとロックをリセット */
function clear_scope(Redis $r, string $scope): void {
	$r->del(
		"vpn:fail:{$scope}",
		"vpn:locked:{$scope}"
	);
}

// ─── OpenAM 認証 ──────────────────────────────────────────────────────────
// 認証結果を 3 状態で返す: 'ok' | 'denied'（HTTP 401 = 認証失敗）| 'unavailable'（timeout/DNS/TLS/5xx 等）
function authenticate_openam(string $username, string $password): string {
	$separator = str_contains(OPENAM_URL, '?') ? '&' : '?';
	// noSession=true は資格情報の検証だけを行い、不要な SSO セッションを
	// 発行・放置しないための PingAM/OpenAM 公式オプション。
    $ch = curl_init(OPENAM_URL . $separator . 'noSession=true');
    curl_setopt_array($ch, [
        CURLOPT_POST           => true,
		CURLOPT_POSTFIELDS     => '',
        CURLOPT_RETURNTRANSFER => true,
		CURLOPT_CONNECTTIMEOUT => 5,
        CURLOPT_TIMEOUT        => 10,
        CURLOPT_SSL_VERIFYPEER => true,
		CURLOPT_SSL_VERIFYHOST => 2,
		CURLOPT_SSLVERSION     => CURL_SSLVERSION_TLSv1_2,
		CURLOPT_PROTOCOLS      => CURLPROTO_HTTPS,
        CURLOPT_HTTPHEADER     => [
            'Content-Type: application/json',
            'Accept-API-Version: resource=2.0, protocol=1.0',
            'X-OpenAM-Username: ' . $username,
            'X-OpenAM-Password: ' . $password,
        ],
    ]);
	$body = curl_exec($ch);
    $errno = curl_errno($ch);
    $code  = (int)curl_getinfo($ch, CURLINFO_HTTP_CODE);
    curl_close($ch);

    if ($errno !== 0) {
        // curl レベルのエラー（DNS 解決失敗、接続 timeout、TLS 検証失敗等）
        return 'unavailable';
    }
	if ($code === 200 && is_string($body)) {
		$data = json_decode($body, true);
		if (is_array($data)
			&& !isset($data['authId'])
			&& isset($data['message'])
			&& is_string($data['message'])
			&& hash_equals('Authentication Successful', $data['message'])) {
			return 'ok';
		}
		return 'unavailable';
    }
    if ($code === 401) {
        return 'denied';
    }
    // 401 以外の非 200（5xx、予期しない 4xx 含む）はサービス障害として扱う
    return 'unavailable';
}

// ─── RADIUS / PostgreSQL ───────────────────────────────────────────────────
function nt_hash(string $password): string {
    return strtoupper(hash('md4', mb_convert_encoding($password, 'UTF-16LE', 'UTF-8')));
}

/**
 * ユーザの NT-Password を upsert する。
 * radcheck に UNIQUE(username, attribute) 制約がある前提
 * (deploy/postgres/initdb/02-radius.sh 参照)。
 */
function upsert_radius_user(string $username, string $nt_password): void {
    $db = pg_connect(PG_CONNSTR);
    if (!$db) {
        throw new RuntimeException('DB 接続失敗');
    }
    $res = pg_query_params(
        $db,
		"SELECT public.set_radius_password($1, $2)",
        [$username, $nt_password]
    );
    if ($res === false) {
        pg_close($db);
        throw new RuntimeException('radcheck upsert 失敗');
    }
    pg_close($db);
}

// ─── メイン処理 ────────────────────────────────────────────────────────────
session_start();

if (empty($_SESSION['csrf'])) {
    $_SESSION['csrf'] = bin2hex(random_bytes(16));
}

$error   = '';
$success = '';

if ($_SERVER['REQUEST_METHOD'] === 'POST') {
    // CSRF 検証
    if (!hash_equals($_SESSION['csrf'], $_POST['csrf'] ?? '')) {
        $error = '不正なリクエストです。ページを再読み込みしてください。';
    } else {
        $openam_user = trim($_POST['openam_username'] ?? '');
        $openam_pass = $_POST['openam_password'] ?? '';
        $vpn_pass    = $_POST['vpn_password'] ?? '';
        $vpn_pass2   = $_POST['vpn_password_confirm'] ?? '';

        // 入力バリデーション
		if ($openam_user === '' || $openam_pass === '' || $vpn_pass === '') {
			$error = 'すべての項目を入力してください。';
		} elseif (!mb_check_encoding($openam_user, 'UTF-8')
			|| !mb_check_encoding($openam_pass, 'UTF-8')
			|| !mb_check_encoding($vpn_pass, 'UTF-8')) {
			$error = '入力文字列の形式が正しくありません。';
		} elseif (strlen($openam_user) > 64 || preg_match('/[\x00-\x1F\x7F]/', $openam_user)) {
			$error = 'ユーザ名の形式が正しくありません。';
		} elseif (strlen($openam_pass) > 256 || preg_match('/[\x00\r\n]/', $openam_pass)) {
			$error = '学務システムのパスワード形式が正しくありません。';
        } elseif ($vpn_pass !== $vpn_pass2) {
            $error = '接続用パスワードと確認用パスワードが一致しません。';
		} elseif (mb_strlen($vpn_pass, 'UTF-8') < 12 || mb_strlen($vpn_pass, 'UTF-8') > 128) {
			$error = '接続用パスワードは 12〜128 文字で設定してください。';
        } else {
            $ip = client_ip();
            try {
                $redis = redis_connect();
				$pair_scope = pair_scope($ip, $openam_user);
				$ip_scope = ip_scope($ip);

                // OpenAM 呼び出し前に枠を予約し、並列試行も上限に含める。
				[$allowed, $attempt] = reserve_scope($redis, $pair_scope, RATE_MAX);
                if (!$allowed) {
					$min = ceil($attempt / 60);
                    $error = "認証試行が規定回数を超えました。約 {$min} 分後に再試行してください。";
                } else {
					[$ip_allowed, $ip_attempt] = reserve_scope($redis, $ip_scope, RATE_IP_MAX);
					if (!$ip_allowed) {
						cancel_scope($redis, $pair_scope);
						$min = ceil($ip_attempt / 60);
						$error = "この送信元からの認証試行が規定回数を超えました。約 {$min} 分後に再試行してください。";
					} else {
                    // OpenAM 認証
                    $auth_result = authenticate_openam($openam_user, $openam_pass);
                    if ($auth_result === 'ok') {
						clear_scope($redis, $pair_scope);
						cancel_scope($redis, $ip_scope);

                        upsert_radius_user($openam_user, nt_hash($vpn_pass));
						$success = "「{$openam_user}」の接続用パスワードを登録・更新しました。";
                    } elseif ($auth_result === 'unavailable') {
                        // 認証サービス障害は失敗カウントに入れない
						cancel_scope($redis, $pair_scope);
						cancel_scope($redis, $ip_scope);
                        $error = '認証サービスに接続できません。しばらくしてから再度お試しください。';
						error_log('[vpn-register] OpenAM unavailable for pair_id=' . substr(rate_key($ip, $openam_user), 0, 16));
                    } else {
                        // 'denied'
						lock_scope_after_failure($redis, $pair_scope, $attempt, RATE_MAX);
						lock_scope_after_failure($redis, $ip_scope, $ip_attempt, RATE_IP_MAX);
						$remain = RATE_MAX - $attempt;
                        if ($remain <= 0) {
                            $error = '認証に失敗し、アカウントが一時ロックされました（5 分間）。';
                        } else {
                            $error = "学務システムのユーザ名またはパスワードが正しくありません。あと {$remain} 回失敗するとロックされます。";
                        }
                    }
					}
                }
            } catch (RuntimeException $e) {
                $error = 'サーバエラーが発生しました。管理者に連絡してください。';
                error_log('[vpn-register] ' . $e->getMessage());
            }
        }
    }
}
?>
<!DOCTYPE html>
<html lang="ja">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>アカウント登録 / パスワード変更</title>
<style>
*, *::before, *::after { box-sizing: border-box; margin: 0; padding: 0; }
body {
    font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', sans-serif;
    background: #f0f2f5;
    display: flex;
    align-items: center;
    justify-content: center;
    min-height: 100vh;
    padding: 1rem;
}
.card {
    background: #fff;
    border-radius: 8px;
    box-shadow: 0 2px 12px rgba(0,0,0,.1);
    padding: 2rem;
    width: 100%;
    max-width: 420px;
}
h1 { font-size: 1.25rem; margin-bottom: 1.5rem; color: #1a1a2e; }
.notice {
    font-size: .85rem;
    color: #555;
    background: #f8f9fa;
    border-left: 3px solid #6c757d;
    padding: .6rem .8rem;
    margin-bottom: 1.5rem;
    border-radius: 0 4px 4px 0;
}
label { display: block; font-size: .875rem; font-weight: 600; margin-bottom: .3rem; color: #333; }
input[type=text], input[type=password] {
    width: 100%;
    padding: .55rem .75rem;
    border: 1px solid #ced4da;
    border-radius: 4px;
    font-size: 1rem;
    margin-bottom: 1rem;
    transition: border-color .15s;
}
input:focus { outline: none; border-color: #4361ee; box-shadow: 0 0 0 3px rgba(67,97,238,.15); }
button {
    width: 100%;
    padding: .65rem;
    background: #4361ee;
    color: #fff;
    border: none;
    border-radius: 4px;
    font-size: 1rem;
    font-weight: 600;
    cursor: pointer;
    transition: background .15s;
}
button:hover { background: #3451d1; }
.alert {
    padding: .75rem 1rem;
    border-radius: 4px;
    margin-bottom: 1.2rem;
    font-size: .9rem;
}
.alert-error   { background: #fff0f0; border: 1px solid #f5c6cb; color: #842029; }
.alert-success { background: #d1e7dd; border: 1px solid #badbcc; color: #0f5132; }
.section-title { font-size: .8rem; font-weight: 700; letter-spacing: .05em; color: #6c757d; text-transform: uppercase; margin: 1.2rem 0 .6rem; }
</style>
</head>
<body>
<div class="card">
    <h1>アカウント登録 / パスワード変更</h1>

    <p class="notice">
        大学のアカウントで本人確認を行い、接続用パスワードを設定します。<br>
        初回登録と、パスワード変更の両方にこのフォームを使用します。
    </p>

    <?php if ($error !== ''): ?>
    <div class="alert alert-error"><?= h($error) ?></div>
    <?php endif; ?>

    <?php if ($success !== ''): ?>
    <div class="alert alert-success"><?= h($success) ?></div>
    <?php endif; ?>

    <form method="POST" action="" autocomplete="off">
        <input type="hidden" name="csrf" value="<?= h($_SESSION['csrf']) ?>">

        <div class="section-title">学務システム認証情報</div>
        <label for="openam_username">メイネット ID （学籍番号）</label>
        <input type="text" id="openam_username" name="openam_username"
               value="<?= h($_POST['openam_username'] ?? '') ?>"
               autocomplete="username" maxlength="64" required>

        <label for="openam_password">パスワード</label>
        <input type="password" id="openam_password" name="openam_password"
               autocomplete="current-password" maxlength="256" required>

        <div class="section-title">接続用パスワード設定</div>
        <label for="vpn_password">接続用パスワード（12文字以上）</label>
        <input type="password" id="vpn_password" name="vpn_password"
               autocomplete="new-password" minlength="12" maxlength="128" required>

        <label for="vpn_password_confirm">接続用パスワード（確認）</label>
        <input type="password" id="vpn_password_confirm" name="vpn_password_confirm"
               autocomplete="new-password" minlength="12" maxlength="128" required>

        <button type="submit">登録 / パスワード変更</button>
    </form>
</div>
</body>
</html>

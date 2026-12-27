#!/bin/sh
# deploy/docker/entrypoints/redis-entrypoint.sh
#
# Builds an ACL file from three independent Docker secrets, then delegates
# to the image's official entrypoint so Redis drops privileges correctly.
set -eu

for name in pba_redis_password web_redis_password redis_exporter_password; do
	if [ ! -s "/run/secrets/$name" ]; then
		echo "FATAL: /run/secrets/$name not mounted" >&2
		exit 1
	fi
done

pba_pass="$(cat /run/secrets/pba_redis_password)"
web_pass="$(cat /run/secrets/web_redis_password)"
exporter_pass="$(cat /run/secrets/redis_exporter_password)"

umask 077
{
	printf 'user default off\n'
	printf 'user pba on >%s ~pba:* +ping +del +zadd +zcard +eval +scan +hgetall +get +set +setnx +exists +incr +hset +pexpire +hget +persist +zrange +zrem\n' "$pba_pass"
	printf 'user web on >%s ~vpn:* +ping +eval +get +set +setex +del +incr +decr +expire +ttl\n' "$web_pass"
	printf 'user exporter on >%s +@read +ping +info +select +client|setname +config|get +slowlog|get +slowlog|len +latency|latest\n' "$exporter_pass"
} > /tmp/users.acl
chown redis:redis /tmp/users.acl

exec /usr/local/bin/docker-entrypoint.sh redis-server --aclfile /tmp/users.acl --appendonly yes

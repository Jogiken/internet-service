#!/bin/bash
# VM の中で、cloud-init が root として 1 回だけ実行する。
# 出力はそのままホストの画面に出る。成功したときだけ result に 0 を書く。
set -euo pipefail

exec </dev/null >/dev/virtio-ports/log 2>&1
# 使い捨ての VM なので、終了の手順を省いてすぐに電源を切る。
trap 'echo $? >/dev/virtio-ports/result; poweroff -ff' EXIT

# テストで使うパッケージ。必要になったらここに足す。
packages=(
    conntrack
    iproute2
    iputils-ping
    nftables
)

echo "==> $(uname -srvm)"
export DEBIAN_FRONTEND=noninteractive
apt_options=(
    -qq
    -o Acquire::Retries=3
    -o DPkg::Lock::Timeout=60
    # 使わない索引（翻訳とソース）を取得しない。
    -o Acquire::Languages=none
    -o Acquire::IndexTargets::deb-src::Sources::DefaultEnabled=false
)
apt-get "${apt_options[@]}" update
# パッケージの追加でサービスが起動し、テストに影響するのを防ぐ。
printf '#!/bin/sh\nexit 101\n' >/usr/sbin/policy-rc.d
chmod +x /usr/sbin/policy-rc.d
apt-get "${apt_options[@]}" install -y --no-install-recommends "${packages[@]}" >/dev/null

mkdir /run/vmtest
mount -o ro /dev/disk/by-label/CIDATA /run/vmtest
mapfile -t args </run/vmtest/args
cd "$(mktemp -d)"
export PBA_VM_TEST=1

# 1 つ失敗しても残りを動かし、最後に失敗で終わる。
status=0
for test in /run/vmtest/*.test; do
    echo "==> ${test##*/}"
    "$test" "${args[@]}" || status=1
done
exit "$status"

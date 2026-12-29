#!/bin/sh
# Runs three clusters on this machine: "cloud" and "office", which are linked,
# and "home", which is not, to try joining with a token. Everything is kept in .dev and only listens on localhost.
# Settings: PORT (first of the ports used), WEB_TARGET, SSH_TARGET.
set -eu
cd "$(dirname "$0")/.."
mkdir -p .dev/site
umask 077
port=${PORT:-17000}
ui=$((port + 80)) office_ui=$((port + 81)) home_ui=$((port + 82)) site=$((port + 2000))

busy=
for p in $port $ui $office_ui $home_ui $([ -n "${WEB_TARGET:-}" ] || echo $site); do
	# Without lsof the check after the start still catches this.
	used=$(lsof -nP -iTCP:"$p" -sTCP:LISTEN -Fpc 2>/dev/null | tr '\n' ' ' | sed -n 's/^p\([0-9]*\) c\([^ ]*\).*/\2，PID \1/p') || true
	[ -z "$used" ] || busy="$busy  ${p}（${used}）
"
done
if [ -n "$busy" ]; then
	printf '无法启动，端口已被占用：\n%s可能是上次的 make dev 还没停止。停掉它，或换一组端口：PORT=27000 make dev\n' "$busy" >&2
	exit 1
fi

token=$(openssl rand -hex 32)
echo '<!doctype html><meta charset="utf-8"><title>demo</title><h1>内网演示页面</h1>' > .dev/site/index.html

cat > .dev/cloud.yaml <<YAML
name: cloud
listen: {address: "127.0.0.1:$port"}
peers: [{name: office, token: "$token"}]
http:
  address: "127.0.0.1:$ui"
  public_url: http://localhost:$ui
data_dir: .dev/cloud
YAML

token=$(bin/hopgate -c .dev/cloud.yaml token office)

cat > .dev/office.yaml <<YAML
name: office
connect: [{name: cloud, address: "127.0.0.1:$port", token: "$token", allow_manage: true}]
services:
  - {name: web, type: web, target: "${WEB_TARGET:-http://127.0.0.1:$site}"}
  - {name: local, type: shell}
  - {name: ssh, type: ssh, target: "${SSH_TARGET:-127.0.0.1:22}"}
http:
  address: "127.0.0.1:$office_ui"
  public_url: http://localhost:$office_ui
data_dir: .dev/office
YAML

cat > .dev/home.yaml <<YAML
name: home
http:
  address: "127.0.0.1:$home_ui"
  public_url: http://localhost:$home_ui
data_dir: .dev/home
YAML

pids=
trap 'trap - EXIT; kill $pids 2>/dev/null || true; wait' EXIT
trap 'exit 0' INT TERM
if [ -z "${WEB_TARGET:-}" ]; then
	python3 -m http.server $site --bind 127.0.0.1 --directory .dev/site >/dev/null 2>&1 &
	pids="$pids $!"
fi
clusters=
for name in cloud office home; do
	bin/hopgate -c .dev/$name.yaml >.dev/$name.log 2>&1 &
	clusters="$clusters $!"
	pids="$pids $!"
done
tail -n +1 -f .dev/cloud.log .dev/office.log .dev/home.log &
pids="$pids $!"
sleep 2
for pid in $clusters; do
	if ! kill -0 $pid 2>/dev/null; then
		echo "有集群启动失败，请看上面的 ERROR" >&2
		exit 1
	fi
done
# The log tells an initial password only once, so it is kept for the next start.
password() {
	new=$(sed -n 's/.* username=admin password=\([A-Z2-7]*\).*/\1/p' .dev/$1.log)
	[ -z "$new" ] || echo "$new" >.dev/$1.password
	cat .dev/$1.password 2>/dev/null || echo "（此前已设置）"
}
cat <<TEXT

三个集群的控制台，账号均为 admin：

  cloud   http://localhost:$ui   初始密码 $(password cloud)
  office  http://localhost:$office_ui   初始密码 $(password office)
  home    http://localhost:$home_ui   初始密码 $(password home)

密码修改过的，以修改后的为准。忘记时重新生成：bin/hopgate -c .dev/<集群>.yaml reset-password
cloud 接受其他集群连入，office 已连接到 cloud，home 未连接：在 cloud 生成加入令牌，到 home 加入，地址填 127.0.0.1:${port}
日志保存在 .dev/<集群>.log
按 Ctrl-C 停止

TEXT
wait

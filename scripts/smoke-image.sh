#!/bin/sh
# Starts an image the way deploy/docker does and checks that it works.
# Usage: scripts/smoke-image.sh <image>
set -eu
cd "$(dirname "$0")/.."
name=hopgate-smoke-$$
trap 'docker rm -fv $name >/dev/null 2>&1' EXIT
docker run -d --name $name --cap-drop ALL --security-opt no-new-privileges \
	-v "$PWD/deploy/docker:/etc/hopgate:ro" "$1" >/dev/null
get() { docker exec $name wget -q -O - "http://127.0.0.1:8080/@hopgate/${1:-}"; }
i=0
until get healthz >/dev/null 2>&1; do
	i=$((i + 1))
	[ $i -lt 30 ] || { docker logs $name; echo "not healthy after 30 s" >&2; exit 1; }
	sleep 1
done
script=$(get | sed -n 's/.*src="\/@hopgate\/\(assets\/[^"]*\.js\)".*/\1/p')
[ -n "$script" ] && [ "$(get "$script" | wc -c)" -gt 100000 ] || { echo "the console is missing" >&2; exit 1; }
docker logs $name 2>&1 | grep -q "username=admin password=" || { echo "no initial password in the log" >&2; exit 1; }
docker exec $name hopgate -c /etc/hopgate/config.yaml reset-password
docker exec $name test -s /var/lib/hopgate/hopgate.db
docker exec $name hopgate -c /etc/hopgate/config.yaml export - | grep -q '"format": "hopgate-backup"'
[ "$(docker exec $name id -u)" = 10001 ]
docker exec $name hopgate -version
docker stop -t 5 $name >/dev/null
[ "$(docker inspect -f '{{.State.ExitCode}}' $name)" = 0 ] || { docker logs $name; echo "did not stop cleanly" >&2; exit 1; }
echo ok

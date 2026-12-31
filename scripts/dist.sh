#!/bin/sh
# Builds dist/hopgate_<version>_<os>_<arch>.tar.gz and their checksums.
# Usage: scripts/dist.sh <version>, after building the console
set -eu
cd "$(dirname "$0")/.."
rm -rf dist
for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
	os=${platform%/*} arch=${platform#*/}
	name=hopgate_$1_${os}_$arch
	mkdir -p "dist/$name"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$1" -o "dist/$name/hopgate" ./cmd/hopgate
	cp LICENSE config.example.yaml "dist/$name/"
	if [ "$os" = linux ]; then cp deploy/systemd/hopgate.service "dist/$name/"; fi
	tar -C dist -czf "dist/$name.tar.gz" "$name"
	rm -r "dist/$name"
done
cd dist
if command -v sha256sum >/dev/null; then sha256sum *.tar.gz; else shasum -a 256 *.tar.gz; fi >checksums.txt

.PHONY: frontend build image test proto dev

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

frontend: internal/web/dist/index.html

internal/web/dist/index.html: $(shell find frontend/src frontend/public -type f) $(wildcard frontend/*.json frontend/*.html frontend/*.ts)
	cd frontend && npm ci --no-audit --no-fund && npm run build

build: frontend
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/hopgate ./cmd/hopgate

image:
	docker build --build-arg VERSION=$(VERSION) -t hopgate:$(VERSION) .

test:
	go vet ./...
	go test -race ./...

# Three clusters on this machine, for trying things out.
dev: build
	./scripts/dev.sh

proto:
	protoc -I proto --go_out=. --go_opt=module=github.com/itmisx/hopgate \
		--go-grpc_out=. --go-grpc_opt=module=github.com/itmisx/hopgate proto/tunnel.proto

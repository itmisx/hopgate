# The first two stages run on the machine that builds, whatever the target is:
# the console is the same everywhere and Go cross-compiles.
FROM --platform=$BUILDPLATFORM node:22-alpine AS console
WORKDIR /src/frontend
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY frontend ./
# The build also checks that messages of the server are translated.
COPY internal ../internal
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY --from=console /src/internal/web/dist ./internal/web/dist
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/hopgate ./cmd/hopgate

FROM alpine:3.23
# tini collects processes that shells leave behind.
RUN apk add --no-cache ca-certificates tzdata tini \
 && addgroup -g 10001 hopgate \
 && adduser -D -u 10001 -G hopgate hopgate \
 && install -d -m 0700 -o hopgate -g hopgate /var/lib/hopgate
COPY LICENSE /usr/share/licenses/hopgate/LICENSE
# Good for a try on this machine, see README.md. Deployments mount their own.
COPY deploy/docker/config.yaml /etc/hopgate/config.yaml
COPY --from=build /out/hopgate /usr/local/bin/hopgate
USER 10001:10001
WORKDIR /home/hopgate
VOLUME ["/var/lib/hopgate"]
ENTRYPOINT ["/sbin/tini", "--", "hopgate", "-c", "/etc/hopgate/config.yaml"]

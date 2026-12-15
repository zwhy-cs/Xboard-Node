# Build stage
FROM golang:1.27-alpine AS builder

RUN apk add --no-cache git

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 go build -ldflags "-s -w \
    -X main.version=$(git describe --tags --always --dirty 2>/dev/null || echo dev) \
    -X main.buildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    -o xboard-node ./cmd/xboard-node

# Runtime stage — xray-core is embedded as a Go library
FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /build/xboard-node /usr/local/bin/xboard-node

RUN mkdir -p /etc/xboard-node

WORKDIR /etc/xboard-node

# Config can be provided via file mount OR environment variables.
# Env var mode (no config file needed):
#   # Node mode:
#   docker run -d --network=host \
#     -e apiHost=https://panel.example.com \
#     -e apiKey=YOUR_TOKEN \
#     -e nodeID=1 \
#     ghcr.io/zwhy-cs/xboard-node:latest
#
#   # Machine mode:
#   docker run -d --network=host \
#     -e apiHost=https://panel.example.com \
#     -e MACHINE_ID=1 \
#     -e MACHINE_TOKEN=YOUR_MACHINE_TOKEN \
#     ghcr.io/zwhy-cs/xboard-node:latest
#
# Supported env vars:
#   apiHost       / API_HOST    → panel URL
#   apiKey        / API_KEY     → panel server token (Node mode)
#   nodeID        / NODE_ID     → node ID (Node mode)
#   nodeType      / NODE_TYPE   → node type (optional, Node mode)
#   MACHINE_ID                  → machine ID (Machine mode)
#   MACHINE_TOKEN               → machine token (Machine mode)
#   kernel        / KERNEL_TYPE → xray (default)
#   logLevel      / LOG_LEVEL   → log level

ENTRYPOINT ["xboard-node"]
CMD ["-c", "/etc/xboard-node/config.yml"]

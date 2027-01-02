# ── Stage 1: Build the frontend ──
FROM node:22-alpine AS frontend-builder
WORKDIR /app/frontend
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci
COPY frontend/ .
RUN npm run build

# ── Stage 2: Build the Go binary ──
FROM golang:1.25-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend-builder /app/frontend/dist ./frontend/dist
RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags="-s -w -X main.Version=1.0.0" \
    -o /app/server \
    ./cmd/server/

# ── Stage 3: Minimal runtime image ──
FROM alpine:3.22
# YouTube changes often, and then an old yt-dlp can no longer download. Keep the
# version pinned and raise it: an unpinned line stays cached at whatever version
# was current when the layer was built. "default" includes the scripts that solve
# YouTube's challenges. They need Node.js 22, so the last line checks that.
RUN apk add --no-cache ca-certificates python3 py3-pip ffmpeg curl nodejs && \
    pip3 install --no-cache-dir --break-system-packages "yt-dlp[default]==2026.12.12" && \
    yt-dlp --version && ffmpeg -version | head -1 && \
    node -e 'if (parseInt(process.versions.node) < 22) process.exit(1)'
WORKDIR /app
COPY --from=builder /app/server .
COPY --from=builder /app/migrations ./migrations
COPY --from=frontend-builder /app/frontend/dist ./frontend/dist
RUN adduser -D -u 1000 appuser
USER appuser
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -f http://localhost:8080/api/v1/health || exit 1
CMD ["./server"]

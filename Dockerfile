# Build stage
FROM golang:1.25-alpine AS builder

WORKDIR /build

# Copy Go source files and module files
COPY *.go go.mod go.sum ./
COPY static ./static
COPY storage ./storage
COPY extension ./extension

# Build static binary with embedded files
ARG GIT_COMMIT=dev
RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -ldflags "-extldflags '-static' -s -w -X main.gitCommit=${GIT_COMMIT}" -o ytdm .

# Runtime stage - Deno's Alpine image provides a working Deno build
# yt-dlp standalone binary bundles its own Python, so no system Python needed
FROM denoland/deno:alpine

RUN apk add --no-cache ffmpeg wget && \
    rm -rf /root/.cache

ENV PATH="/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

# Install yt-dlp standalone binary (musl = statically linked, no Python needed)
ARG TARGETARCH
RUN if [ "$TARGETARCH" = "arm64" ]; then YTDLP_BIN="yt-dlp_musllinux_aarch64"; else YTDLP_BIN="yt-dlp_musllinux"; fi && \
    wget -q -O /usr/local/bin/yt-dlp \
      "https://github.com/yt-dlp/yt-dlp/releases/latest/download/${YTDLP_BIN}" && \
    chmod +x /usr/local/bin/yt-dlp && \
    deno --version && yt-dlp --version

# Create /app directory
RUN mkdir -p /app

WORKDIR /app

# Copy binary from build stage
COPY --from=builder /build/ytdm .

# Used when the config has no download_dir; matches the volume in docker-compose.yml
ENV YTDM_DEFAULT_DOWNLOAD_DIR=/app/downloads

# Expose API port
EXPOSE 8080

# Health check
HEALTHCHECK --interval=30s --timeout=10s --start-period=60s --retries=3 \
    CMD wget -q --tries=1 -O /dev/null http://localhost:8080/health || exit 1

# Run the application
CMD ["./ytdm"]

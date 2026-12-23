# syntax=docker/dockerfile:1

FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod *.go ./
COPY web ./web
ARG VERSION=1.0.0
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /bobbin .

# Deno is the JavaScript runtime yt-dlp uses to read YouTube.
FROM denoland/deno:bin-2.9.10 AS deno

FROM python:3.13-slim-trixie
# Rebuild with a newer YTDLP_VERSION when downloads stop working.
ARG YTDLP_VERSION=2026.12.12
# FFmpeg comes from the Debian release named above. tini reaps the processes a cancelled download leaves.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg tini \
 && rm -rf /var/lib/apt/lists/* \
 && pip install --no-cache-dir "yt-dlp[default]==${YTDLP_VERSION}" \
 && useradd --uid 10001 --no-create-home --shell /usr/sbin/nologin bobbin \
 && install -d -o 10001 -g 10001 /data
COPY --from=deno /deno /usr/local/bin/deno
COPY --from=build /bobbin /usr/local/bin/bobbin

USER 10001
# Only /data and /tmp need to be writable, so the rest can be mounted read-only.
ENV BOBBIN_LISTEN=0.0.0.0:8080 \
    BOBBIN_DIR=/data/work \
    HOME=/tmp \
    DENO_DIR=/tmp/deno
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD \
  ["python3", "-c", "import os,urllib.request; urllib.request.urlopen('http://127.0.0.1:' + os.environ['BOBBIN_LISTEN'].rsplit(':', 1)[1] + '/healthz', timeout=4)"]
ENTRYPOINT ["/usr/bin/tini", "--", "bobbin"]

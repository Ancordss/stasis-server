# Multi-stage build for Stasis Server (stasisd).
# Requires Go sources in cmd/stasisd and go.mod at repo root (see docs/architecture.md).

FROM debian:bookworm-slim AS scrcpy
ARG SCRCPY_VERSION=5.2
ARG SCRCPY_SERVER_SHA256=24c077cb675b72adfa759e9d46a561585201a999fba172e196de85c71aae7e56
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
RUN (curl -4 -fsSL -o /tmp/scrcpy-server "https://github.com/Genymobile/scrcpy/releases/download/v${SCRCPY_VERSION}/scrcpy-server-v${SCRCPY_VERSION}" \
      || curl -fsSL -o /tmp/scrcpy-server "https://github.com/Genymobile/scrcpy/releases/download/v${SCRCPY_VERSION}/scrcpy-server-v${SCRCPY_VERSION}") \
 && echo "${SCRCPY_SERVER_SHA256}  /tmp/scrcpy-server" | sha256sum -c - \
 && install -d /usr/local/share/stasis \
 && install -m 0644 /tmp/scrcpy-server /usr/local/share/stasis/scrcpy-server \
 && rm /tmp/scrcpy-server

FROM debian:bookworm-slim AS aapt2
ARG AAPT2_VERSION=9.5.3-16666295
ARG AAPT2_JAR_SHA256=fa1014cb1431622d292ef55ba870e75882ea19987bec541698b912f446a2d08f
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl unzip \
 && rm -rf /var/lib/apt/lists/*
RUN (curl -4 -fsSL -o /tmp/aapt2.jar "https://dl.google.com/dl/android/maven2/com/android/tools/build/aapt2/${AAPT2_VERSION}/aapt2-${AAPT2_VERSION}-linux.jar" \
      || curl -fsSL -o /tmp/aapt2.jar "https://dl.google.com/dl/android/maven2/com/android/tools/build/aapt2/${AAPT2_VERSION}/aapt2-${AAPT2_VERSION}-linux.jar") \
 && echo "${AAPT2_JAR_SHA256}  /tmp/aapt2.jar" | sha256sum -c - \
 && unzip -p /tmp/aapt2.jar aapt2 > /usr/local/bin/aapt2 \
 && chmod 0755 /usr/local/bin/aapt2 \
 && rm /tmp/aapt2.jar

FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/stasisd ./cmd/stasisd

FROM debian:bookworm-slim AS runtime
ARG SCRCPY_VERSION=5.2
RUN apt-get update \
 && apt-get install -y --no-install-recommends adb ca-certificates tzdata libstdc++6 \
 && rm -rf /var/lib/apt/lists/*
COPY --from=scrcpy /usr/local/share/stasis/scrcpy-server /usr/local/share/stasis/scrcpy-server
COPY --from=aapt2 /usr/local/bin/aapt2 /usr/local/bin/aapt2
COPY --from=build /out/stasisd /usr/local/bin/stasisd
COPY deploy/config.example.yaml /etc/stasis/config.example.yaml
COPY deploy/entrypoint.sh /usr/local/bin/stasis-entrypoint
RUN chmod 0755 /usr/local/bin/stasis-entrypoint
ENV STASIS_SCRCPY_SERVER=/usr/local/share/stasis/scrcpy-server
ENV STASIS_SCRCPY_VERSION=${SCRCPY_VERSION}
ENV STASIS_AAPT2=/usr/local/bin/aapt2
EXPOSE 8443/tcp 40000/udp
ENTRYPOINT ["/usr/local/bin/stasis-entrypoint"]

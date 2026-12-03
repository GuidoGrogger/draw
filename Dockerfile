# Draw & Guess — Container-Image (Go-Backend + statisches web/).
#
# Das Image beschreibt nur, WIE dieser Code baut und läuft. Wo er läuft
# (Server, Domain, Ports, nginx) steht bewusst nicht hier — dieses Repo ist
# öffentlich, die Betriebs-Konfiguration liegt woanders.
#
# web/ muss mit ins Image: der Server liest die Wortliste aus
# web/src/words.js. Ausgeliefert wird das Frontend in Produktion von nginx,
# der Server kann es aber auch selbst (GET /*) — so läuft das Image auch
# standalone:
#
#   docker build -t draw-guess .
#   docker run --rm -p 8790:8790 -e FAKE_GUESSER=1 draw-guess

# Test-Gate im Bau: ein roter Test baut kein Image, der laufende Container
# bleibt unangetastet.
FROM golang:1.27-alpine AS build
WORKDIR /src/server
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server/*.go ./
COPY web /src/web
RUN go vet ./... && go test ./... \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/draw-guess .

# Die `claude`-CLI ist nur der Rückfall, wenn der Direktweg zur Messages-API
# nicht erlaubt ist. Sie kommt als Einzeldatei aus ihrem npm-Plattformpaket,
# geprüft gegen die festgenagelte Prüfsumme — Node braucht es dafür nicht.
# Neue Version: CLAUDE_VERSION und CLAUDE_SHA256 (des .tgz) zusammen ändern.
FROM debian:bookworm-slim AS cli
ARG CLAUDE_VERSION=2.1.334
ARG CLAUDE_SHA256=7c9da03e96071b6ae1e235cd284e38ac88560270ad0edc3aeaf53eeb2e124511
RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates \
 && curl -fsSL -o /tmp/cc.tgz "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-x64/-/claude-code-linux-x64-${CLAUDE_VERSION}.tgz" \
 && echo "${CLAUDE_SHA256}  /tmp/cc.tgz" | sha256sum -c - \
 && tar -xzf /tmp/cc.tgz -C /tmp package/claude \
 && install -m 0755 /tmp/package/claude /usr/local/bin/claude

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -g 10001 draw && useradd -u 10001 -g draw -M -s /usr/sbin/nologin draw \
 && mkdir -p /data && chown draw:draw /data
COPY --from=cli /usr/local/bin/claude /usr/local/bin/claude
COPY --from=build /out/draw-guess /app/server/draw-guess
COPY web /app/web

USER draw:draw

# HOME=/tmp: die CLI will ein beschreibbares Home; das Dateisystem darf
# ansonsten read-only eingehängt werden.
ENV PORT=8790 \
    BIND_ADDR=0.0.0.0 \
    DB_PATH=/data/draw-guess.sqlite \
    WEB_DIR=/app/web \
    HOME=/tmp \
    CLAUDE_BIN=/usr/local/bin/claude \
    DISABLE_AUTOUPDATER=1

EXPOSE 8790
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/app/server/draw-guess", "healthz"]

CMD ["/app/server/draw-guess"]

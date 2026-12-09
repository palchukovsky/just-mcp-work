FROM golang:1.27.2-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/ cmd/
COPY internal/ internal/
ARG JMW_VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/palchukovsky/just-mcp-work/internal/version.Version=${JMW_VERSION}" \
    -o /out/just-mcp-work ./cmd/just-mcp-work

FROM debian:trixie-slim
LABEL io.modelcontextprotocol.server.name="io.github.palchukovsky/just-mcp-work"
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates just make \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --home-dir /var/lib/jmw --uid 1000 jmw \
    && install -d -m 1777 /var/lib/jmw \
    && install -d -o jmw -g jmw /workspace
COPY --from=build /out/just-mcp-work /usr/local/bin/just-mcp-work
# serve keeps run logs below HOME, so any --user must be able to write there.
ENV HOME=/var/lib/jmw
USER jmw
WORKDIR /workspace

# Give MCP clients a working example when they start the image without a mount.
RUN printf 'hello:\n    @echo hello\n' > justfile \
    && just-mcp-work init --dir /workspace --agents codex \
        --write-mcp-config=false --instructions-target project --ai codex \
        --beta-test=false --exclude-mode none --shell disabled \
        --runner-mode just=safe --runner-mode make=safe \
        --runner-mode go=disabled --runner-mode cmake=disabled \
        --runner-mode docker=disabled --runner-mode agent=disabled
ENTRYPOINT ["just-mcp-work"]
CMD ["serve", "--root", "/workspace"]

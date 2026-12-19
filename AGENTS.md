# AGENTS.md — Contributor & Agent Guide for `agy-remote`

`agy-remote` is a Go-based remote Antigravity (`agy acp`) + reverse Streamable HTTP MCP workbench with an embedded offline Web UI.

---

## 1. Repository Layout

```text
cmd/
  agy-remote/
    main.go            # Client entrypoint (--port / --data-dir / --no-open)
    tray_windows.go    # Windows Win32 tray icon, CreateMutexW single-instance lock, log redaction
    tray_other.go      # macOS / Linux signal wait loop
  agy-remote-server/
    main.go            # Server entrypoint (serve / slot / session / usage subcommands)
internal/
  proto/proto.go       # Multiplexed WSS envelope & control message structs
  server/
    auth.go            # scrypt slots, AT (30m) / rotating RT (60d), auth_state.json hot-reload
    bridge.go          # Per-slot slotRuntime, isolated HOME, 5m grace, 4-layer isolation, /auth/download
    mcp_http.go        # 127.0.0.1 Streamable HTTP MCP loopback handler
    releases.go        # releases/manifest.json hot-reload & artifact resolver
    ring.go            # 512-frame / 16 MB outbound ACP replay ring buffer
    usage.go           # usage.jsonl per-slot accounting + agy usage --json 60s cache
  client/
    app.go             # Local HTTP/SSE server, cookie/Origin auth, Steering/Queue, update download
    git.go             # /api/git/{status,diff} (core.quotepath=false) & /api/fs/{write,files}
    instance.go        # Cross-platform instance.json + /api/ping single-instance detection
    tools.go           # 10 ws_* workspace tools, CRLF-tolerant edit, streaming command execution
    proc_unix.go       # Unix Setpgid + process-group SIGKILL
    proc_windows.go    # Windows HideWindow, taskkill /T /F, MultiByteToWideChar(CP_ACP) GBK decoding
    ui/
      embed.go         # go:embed for index.html and vendor/
      index.html       # Single-file offline Web UI (Markdown/LaTeX/highlight.js/Mermaid + incremental DOM)
      vendor/          # Bundled offline JS/CSS/fonts (no external CDN requests)
examples/
  nginx.conf           # Reverse proxy template
  agy-remote-server.service
docs/
  architecture.md      # Protocol details & agy acp wire quirks
scripts/
  release.sh           # Syntax check, multi-platform vet/test, cross-compile, manifest.json, optional SSH deploy
```

---

## 2. Development & Testing Conventions

1. **Offline UI Assets**: Keep all frontend assets embedded under `internal/client/ui/vendor/`; do not add external CDN links. All `/api/*` and `/vendor/*` endpoints must go through `withAuth` (cookie + `Origin` check).
2. **Cross-Platform `go vet`**: `internal/server` targets Unix (`syscall.Kill` / `Setpgid`). Always run `make vet` rather than `GOOS=windows go vet ./...` so Windows vetting scopes to `./cmd/agy-remote`, `./internal/client/...`, and `./internal/proto/...`.
3. **Server Lock Ordering (`internal/server/bridge.go`)**: When iterating across slots, always snapshot via `b.allSlotRuntimes()` first and acquire `rt.mu` outside `b.slotsMu`. Never acquire `b.slotsMu` while holding `rt.mu`.
4. **Local Smoke Tests**: Pass `--data-dir <temp-dir> --no-open` when running `agy-remote` locally for testing so you do not trigger the single-instance lock or overwrite your user config (`~/Library/Application Support/agy-remote/` on macOS, `%AppData%\agy-remote\` on Windows).
5. **Reverse Proxy Routing**: Default Nginx template only exposes `/health`, `/auth/` (rate-limited), and `/ws`. Mount any new authenticated server HTTP endpoint under `/auth/*` so existing proxy configs work without edits.
6. **Build-Time Server URL**: `internal/client.DefaultServerURL` defaults to `""` and can be injected at build time via `DEFAULT_SERVER_URL=https://... make build` (`-ldflags -X`).

---

## 3. Common Commands

```bash
# Multi-platform vet
make vet

# Unit & integration tests
make test

# Full pipeline: UI JS syntax check + 3-platform vet + test + 5 binaries + Windows PE check + manifest.json
make build

# Optional: build & deploy to a Linux host via SSH
DEPLOY_HOST=user@your-server DEFAULT_SERVER_URL=https://your-server.example.com/agy-remote make release
```

See [docs/architecture.md](docs/architecture.md) for `agy acp` protocol specifics (`call_mcp_tool`, `_<hex>` suffixes, `202 Accepted` notifications, camelCase `usage`, and native Steering).

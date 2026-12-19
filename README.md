# agy-remote

> Remote workbench for **Antigravity CLI (`agy acp`)** — run `agy` on your own Linux server while editing files and executing commands inside your **local** Windows / macOS / Linux workspace over a single multiplexed WebSocket + reverse Streamable HTTP MCP bridge.

English | [简体中文](README.zh-CN.md) | [Architecture & Protocol Notes](docs/architecture.md)

---

## Why `agy-remote`?

When developing across multiple machines (e.g., a MacBook, a Windows desktop over RDP, or a temporary workstation), you often want your coding agent to operate directly on the **local disk** without setting up CLI credentials on every machine or syncing repositories back and forth.

`agy-remote` splits the runtime cleanly:

- **Server (`agy-remote-server`)** runs on a Linux host where `agy` is installed and authenticated. It isolates all host built-in tools and exposes a token-authenticated HTTPS + WSS bridge.
- **Client (`agy-remote`)** is a single zero-dependency Go binary (with an embedded offline Web UI) that runs on your local machine. It connects outbound over WSS and exposes only your chosen local project directory as 10 workspace-scoped `ws_*` MCP tools.

```text
Local Machine (macOS / Windows / Linux)                  Remote Linux Host
┌───────────────────────────────────────┐               ┌────────────────────────────────────────┐
│ Browser (http://127.0.0.1:<port>)     │               │ Reverse Proxy (Nginx / Caddy TLS)      │
│   └─ Offline Web UI (Markdown/LaTeX/  │               │   └─ /health, /auth/*, /ws             │
│      Mermaid, Git Diff, Inline Edit)  │               │            │                           │
│                  │                    │               │            ▼                           │
│ agy-remote (single Go binary)         │  1× WSS mux   │ agy-remote-server (127.0.0.1:8624)     │
│   ├─ Local HTTP/SSE + Cookie Auth     │◄═════════════►│   ├─ Slot auth (scrypt, AT/RT)         │
│   ├─ Approval Engine (Review/Turbo/…) │  acp + mcp +  │   ├─ Per-slot agy acp + isolated HOME  │
│   └─ 10× ws_* tools (workspace root)  │  ctrl frames  │   ├─ 512-frame / 16 MB replay ring     │
│                  │                    │               │   └─ Loopback Streamable HTTP MCP      │
│                  ▼                    │               │            │ (127.0.0.1:<ephemeral>)   │
│      Local Project Directory          │               │            ▼                           │
└───────────────────────────────────────┘               │   agy acp --process-per-session        │
                                                        │   (host built-in tools 4-layer denied) │
                                                        └────────────────────────────────────────┘
```

## Key Features

- **Reverse MCP over a Single Outbound WSS**: No inbound ports or VPN required on your local machine. `agy` talks to a per-connection loopback Streamable HTTP MCP endpoint on the server, which tunnels JSON-RPC calls over the existing WSS tunnel to the client's local workspace executor.
- **4-Layer Host Tool Isolation**: Server-side `agy` runs in an empty relay directory with `settings.json` deny rules, a `PreToolUse` redirect hook, `session/request_permission` allowlisting (only `client_workspace/*`), and an empty cwd — ensuring tool calls target your local project rather than the server filesystem.
- **Per-Slot Concurrency & Isolation**: Manage multiple login slots (`slot add/passwd/disable/delete`). Different slots run concurrent `agy` processes (up to `--max-slots`, with idle eviction) in isolated per-slot `HOME` directories (`/var/lib/agy-remote/homes/<slot>`), so conversation history and active sessions stay separated while sharing the server's `agy` auth.
- **Resilient Connections & Mid-Turn Steering**:
  - 5-minute server-side grace period on transient disconnects + 512-frame / 16 MB outbound ACP ring buffer (`seq` / `last_acp_seq` replay).
  - Native mid-turn **Steering** (send an interjection while a turn is still running) and a local **Prompt Queue** (remove or force-send queued prompts).
- **Zero-Dependency Local Workbench UI**:
  - Embedded fully offline assets (`marked`, `DOMPurify`, `highlight.js`, `KaTeX` + fonts, `Mermaid`) — zero external CDN requests.
  - Model & thinking-level selector, real-time context usage pill, per-slot 5h / 7d / 30d token & quota usage popover.
  - Project file explorer (`@file` mentions, `/` slash commands, drag-and-drop images), Git `Changes` panel with unified diff, and inline file editor.
  - Configurable local tool approval modes: `Review` (default: auto-allow reads, confirm writes & commands), `Auto Edits`, `Turbo` (`allow_all`), and `Strict`.
  - Cross-platform single-instance guard (focuses existing tab on relaunch), Windows `-H=windowsgui` native Win32 tray icon (no console window), and automatic Windows GBK / Chinese Git path handling.
- **Self-Hosted Update Distribution**: Optional `releases/manifest.json` hot-reload with authenticated client downloads (`GET /auth/download`) and in-UI update banner.

---

## Quick Start

### Prerequisites

- **Server**: Linux (`amd64`), Go 1.24+ (to build), Antigravity CLI (`agy`) installed and logged in (`agy login`), plus a TLS reverse proxy (Nginx / Caddy).
- **Client**: Any macOS (`arm64` / `amd64`), Windows (`amd64`), or Linux (`amd64`) machine — no Go, Node, or `agy` required at runtime.

### 1. Build Binaries

```bash
git clone https://github.com/lingr25/agy-remote.git
cd agy-remote

# Run JS check, 3-platform go vet, go test, and build all binaries into dist/
make build

# Optional: bake your default server URL into client binaries at build time
DEFAULT_SERVER_URL="https://your-server.example.com/agy-remote" make build
```

Artifacts produced in `dist/`:
- `agy-remote-server-linux-amd64` (server)
- `agy-remote-windows-amd64.exe` (Windows GUI tray client)
- `agy-remote-darwin-arm64` / `agy-remote-darwin-amd64` (macOS client)
- `agy-remote-linux-amd64` (Linux client)
- `manifest.json` (SHA-256 + sizes for in-app update checks)

### 2. Deploy the Server

Copy `dist/agy-remote-server-linux-amd64` to `/usr/local/bin/agy-remote-server` on your Linux host, create your first login slot, and start the service:

```bash
sudo install -m 755 agy-remote-server-linux-amd64 /usr/local/bin/agy-remote-server
sudo mkdir -p /var/lib/agy-remote/releases

# Create a slot (interactive password prompt, min 10 chars; hot-reloaded without restart)
agy-remote-server slot add my-laptop

# Run directly (or install examples/agy-remote-server.service for systemd)
agy-remote-server serve \
  --listen 127.0.0.1:8624 \
  --data-dir /var/lib/agy-remote \
  --agy-bin agy
```

Put Nginx (see [`examples/nginx.conf`](examples/nginx.conf)) or Caddy in front of `127.0.0.1:8624` to terminate TLS. Verify health:

```bash
curl -s https://your-server.example.com/agy-remote/health
```

> **Tip (Proxy / Region Wrapper)**: If your server needs an HTTP/SOCKS proxy to reach upstream endpoints, point `--agy-bin` (or `AGY_REMOTE_BIN`) to a tiny wrapper script that exports `HTTPS_PROXY` and `exec`s `agy "$@"`.

### 3. Run the Client

Copy the matching client binary to your local machine and run it:

- **Windows**: Double-click `agy-remote-windows-amd64.exe`. It opens the browser workbench automatically and lives in the system tray (no console window).
- **macOS / Linux**:
  ```bash
  chmod +x ./agy-remote-darwin-arm64
  ./agy-remote-darwin-arm64
  ```
  Useful flags: `--port <n>`, `--data-dir <dir>`, `--no-open`.

Log in with your server URL (e.g. `https://your-server.example.com/agy-remote`), slot name, and password, pick a local project folder, and start working.

---

## Server CLI & Environment Variables

```bash
# Slot management (hot-reloaded by running server)
agy-remote-server slot list
agy-remote-server slot add <name> [--password-stdin]
agy-remote-server slot passwd <name> [--password-stdin]
agy-remote-server slot disable <name>
agy-remote-server slot enable <name>
agy-remote-server slot delete <name>

# Active session management
agy-remote-server session list
agy-remote-server session revoke --slot <name>   # or --id <sid> or --all

# Per-slot token usage statistics (5h / 7d / 30d / total)
agy-remote-server usage [--slot <name>] [--json]
```

| Flag | Environment Variable | Default | Description |
| :--- | :--- | :--- | :--- |
| `--listen` | `AGY_REMOTE_LISTEN` | `127.0.0.1:8624` | Local HTTP bind address |
| `--data-dir` | `AGY_REMOTE_DATA_DIR` | `/var/lib/agy-remote` | Stores `auth_state.json`, `usage.jsonl`, `releases/` |
| `--home-dir` | `AGY_REMOTE_HOME_DIR` | `/var/lib/agy-remote/base-home` | Base HOME used for `agy usage --json` |
| `--homes-dir` | `AGY_REMOTE_HOMES_DIR` | `/var/lib/agy-remote/homes` | Parent dir for per-slot isolated HOMEs |
| `--releases-dir` | `AGY_REMOTE_RELEASES_DIR` | `<data-dir>/releases` | Client binaries + `manifest.json` |
| `--workspace-dir` | `AGY_REMOTE_WORKSPACE_DIR` | `/var/lib/agy-remote/workspace` | Empty relay cwd containing `.agents/hooks.json` |
| `--agy-bin` | `AGY_REMOTE_BIN` | `agy` | Path to `agy` executable or wrapper |
| `--oauth-token-src` | `AGY_REMOTE_OAUTH_SRC` | `~/.gemini/antigravity-cli/antigravity-oauth-token` | Existing OAuth token symlinked into slot HOMEs (never read) |
| `--grace` | `AGY_REMOTE_GRACE` | `5m` | Keep slot `agy` process alive after WS disconnect |
| `--max-slots` | `AGY_REMOTE_MAX_SLOTS` | `4` | Max concurrent slot `agy` processes |

## Optional One-Command Release Deploy

If you deploy to your own Linux host over SSH with systemd:

```bash
DEPLOY_HOST=user@your-server \
DEFAULT_SERVER_URL=https://your-server.example.com/agy-remote \
VERSION=0.5.0 \
make release
```

This runs checks, builds all binaries, uploads the server binary + `releases/*` + `manifest.json`, restarts `agy-remote-server`, and checks `/health`.

---

## Local Workspace Tools (`ws_*`)

All file operations validate canonical real paths against the selected workspace root (preventing `..` and symlink escape):

- `ws_list_dir`, `ws_glob`, `ws_grep`, `ws_read_file`
- `ws_write_file`, `ws_edit_file`, `ws_multi_edit` (CRLF-tolerant), `ws_delete_path`, `ws_move_path`
- `ws_run_command` (streaming stdout/stderr, timeout + process-tree termination via Unix process groups / Windows `taskkill /T /F`, automatic Windows GBK-to-UTF-8 decoding)

## License

MIT License — see [LICENSE](LICENSE) and [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md).

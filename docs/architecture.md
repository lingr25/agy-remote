# Architecture & Protocol Notes

This document summarizes the architectural decisions and concrete `agy acp` protocol behaviors discovered while building `agy-remote`.

---

## 1. Why Reverse Streamable HTTP MCP over WSS?

ACP defines client-side filesystem callbacks (`fs/read_text_file`, `fs/write_text_file`), but in practice `agy acp` executes its own built-in tools against its host process rather than delegating file operations back over ACP callbacks.

To let a remote `agy acp` process operate cleanly on the **client's local machine** without opening inbound ports on the client:

1. The client opens **one** authenticated outbound WebSocket (`WSS /ws`, `Authorization: Bearer <access_token>`) to `agy-remote-server`.
2. `agy-remote-server` hosts an ephemeral loopback-only Streamable HTTP MCP server (`127.0.0.1:<random-port>/mcp/<proc_id>`) protected by a per-process bearer secret.
3. When the client sends `session/new` or `session/load`, the server injects `mcpServers: [{ name: "client_workspace", type: "http", url: "http://127.0.0.1:<port>/mcp/<proc_id>", headers: ... }]` and augments the session prompt with local environment metadata (OS, arch, shell, workspace path).
4. Whenever `agy` invokes a `ws_*` tool on `client_workspace`, the loopback MCP HTTP handler wraps the JSON-RPC request into a multiplexed `mcp` frame over the client's WSS tunnel, waits for the `mcp_resp` frame (up to 10 minutes, pausing gracefully across brief reconnects), and returns the JSON-RPC response to `agy`.

---

## 2. Multiplexed WSS Frame Schema (`internal/proto/proto.go`)

Every WebSocket text frame is a JSON `Envelope`:

```json
{
  "ch": "acp | mcp | mcp_resp | ctrl",
  "id": "optional correlation id (used by mcp <-> mcp_resp)",
  "seq": 42,
  "data": {}
}
```

| Channel | Direction | Purpose |
| :--- | :--- | :--- |
| `ctrl` | Both | Handshake (`hello` with OS/arch/shell/workspace/`last_acp_seq` → `ready` with `proc_id`, version metadata, `replay_gap`), `restart_agent`, `kicked`, `agent_exited`, `error`. |
| `acp` | Both | Raw JSON-RPC 2.0 lines proxied directly to/from `agy acp` stdin/stdout. Server-to-client `acp` frames carry monotonically increasing `seq` values stored in a per-process **512-frame / 16 MB** ring buffer. |
| `mcp` | Server → Client | Reverse Streamable HTTP MCP JSON-RPC calls (`initialize`, `tools/list`, `tools/call`) tunneled to the local workspace tool executor. |
| `mcp_resp` | Client → Server | Corresponding JSON-RPC responses (plus `mcp_log` / streaming chunks where applicable). |

### Reconnect & Replay Behavior

- When a client's WSS drops, the slot's `agy` child process stays alive for `--grace` (default `5m`) while continuing to append outbound `acp` frames into its ring buffer.
- On reconnect, the client sends `ctrl.hello` with its `last_acp_seq` and `proc_id`. If the same `proc_id` is still alive and all missed frames remain in the ring, the server replays them seamlessly in order; if older frames were evicted, the server sets `replay_gap: true` so the client knows to reload session state.
- Any in-flight `mcp` tool call waits briefly on a condition variable (`rt.reconnCond`) for the client to reconnect before failing.

---

## 3. Four-Layer Host Tool Isolation

Because `agy` runs on the remote Linux server while the user's actual project lives on the client machine, `agy-remote-server` blocks host-side built-in tools across four independent layers:

1. **Empty Relay Workspace**: `agy` starts with `cwd` set to an empty relay directory (`--workspace-dir`), never a host repository.
2. **Per-Slot `settings.json` Deny Policy**: Each isolated slot `HOME` gets `~/.gemini/antigravity-cli/settings.json` with:
   ```json
   {
     "permissions": {
       "deny": ["read_file(*)", "write_file(*)", "command(*)"],
       "allow": ["mcp(client_workspace/*)"]
     }
   }
   ```
3. **`PreToolUse` Redirect Hook**: `<workspace-dir>/.agents/hooks.json` registers a `PreToolUse` hook (`deny_builtin.sh`) that denies stray built-in file/command tool calls and explicitly instructs the model to call `client_workspace` `ws_*` MCP tools instead.
4. **ACP `session/request_permission` Filter**: Even with `allow: ["mcp(client_workspace/*)"]`, `agy acp` still emits `session/request_permission` requests. The server automatically approves only `client_workspace` MCP tool calls and rejects everything else; the actual user-facing approval policy (`Review` / `Auto Edits` / `Turbo` / `Strict`) is enforced locally on the client before any local file/command runs.

---

## 4. Per-Slot Concurrency & HOME Isolation

- Each login slot is backed by its own `slotRuntime` (`internal/server/bridge.go`) and isolated `HOME` directory (`<homes-dir>/<slot>`).
- Only the `antigravity-oauth-token` file is symlinked into each slot's `.gemini/antigravity-cli/` directory (its contents are never read by `agy-remote-server`).
- **Across slots**: Multiple slots can run concurrently up to `--max-slots` (default `4`). When the cap is reached, a new slot automatically evicts an idle slot currently in its disconnect grace period; if all slots are actively connected, it returns a clear capacity error.
- **Within one slot**: Single active WSS connection — a newer login on the same slot kicks the older connection with `ctrl.kicked`.
- **Session API scoping**: `/auth/sessions` and `/auth/revoke` are scoped strictly to the caller's slot.

---

## 5. Observed `agy acp` Wire Quirks

Practical protocol details verified against `agy acp` (1.5.x) that the bridge explicitly handles:

1. **MCP tool wrapping & hex suffixes**: `agy acp` reports MCP permission requests as `name: "call_mcp_tool"` with `args.ServerName` / `args.ToolName`, and may append a `_<6-16hex>` suffix to `ServerName` (e.g., `client_workspace_1a2b3c4d`). `bridge.go` normalizes this suffix when checking the allowlist.
2. **Streamable HTTP MCP edge requests**: `agy` sends JSON-RPC notifications (such as `notifications/roots/list_changed`) expecting HTTP `202 Accepted` with an empty body, and probes `GET /.well-known/oauth-protected-resource/*` (must return `404`).
3. **String JSON-RPC IDs**: Inbound JSON-RPC requests from `agy` may carry string IDs (e.g., `"jetski-acp-front:2"`), so all IDs are preserved verbatim as `json.RawMessage`.
4. **Token usage field names**: `session/prompt` responses report `result.usage` in camelCase (`inputTokens`, `outputTokens`, `thoughtTokens`, `cachedReadTokens`, `cachedWriteTokens`, `totalTokens`), while real-time `usage_update` notifications emit `used` and `size`.
5. **Native mid-turn Steering**: Sending a second `session/prompt` while an earlier `session/prompt` is still running is supported natively by `agy acp`. The interrupted turn returns `stopReason: "end_turn"` without `usage`, and the final completing turn returns the merged `usage`. The client tracks `activeTurns` with a reference count rather than a single boolean so UI state and usage accounting remain accurate.

---

## 6. Local Client Architecture & Auth Boundary

- **Loopback UI Auth**: The client binds only to `127.0.0.1:<ephemeral-port>`. Launching opens `http://127.0.0.1:<port>/?t=<random-launch-token>`, which sets an `HttpOnly; SameSite=Strict` cookie and redirects to `/`. Every `/api/*` and `/vendor/*` route verifies both the cookie and `Origin` header.
- **Single-Instance Guard**: On startup, the client checks a platform lock (`CreateMutexW` on Windows, plus `instance.json` + `/api/ping` across all platforms). Launching a second copy opens the existing local UI URL instead of spawning a duplicate WS session.
- **Local Workspace Sandbox**: All `ws_*` file tools resolve symlinks via `filepath.EvalSymlinks` (including parent directories for new files) and reject paths outside the selected workspace root. `ws_run_command` runs in the workspace directory with streaming output and OS process-tree cleanup (`Setpgid` + `-pgid` `SIGKILL` on Unix; `taskkill /T /F` + `MultiByteToWideChar(CP_ACP)` GBK decoding on Windows).

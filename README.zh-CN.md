# agy-remote

> 远程 **Antigravity CLI（`agy acp`）** 本地工作台 —— 在 Linux 服务器上运行 `agy`，通过单条复用 WebSocket + 反向 Streamable HTTP MCP 桥，直接读写并操作你**本机**（Windows / macOS / Linux）项目目录。

[English](README.md) | 简体中文 | [架构与协议细节](docs/architecture.md)

---

## 解决什么问题？

当你需要在多台电脑之间切换开发（例如日常用 Mac、远程桌面连 Windows 开发机或临时工作站）时，往往希望 Agent 直接操作**本机磁盘上的项目代码和编译环境**，而不需要在每台电脑上重复配置 CLI 账号、代理或来回同步代码。

`agy-remote` 将运行时清晰拆成两端：

- **服务端（`agy-remote-server`）** 部署在已登录 `agy` 的 Linux 主机上，禁用宿主内置工具，通过 HTTPS + WSS 提供按槽位鉴权的桥接服务。
- **客户端（`agy-remote`）** 是零依赖的单文件 Go 二进制（内嵌全离线 Web UI），在目标电脑上双击或命令行启动即可主动外连服务端，仅把用户选定的本机项目目录以 10 个 `ws_*` MCP 工具暴露给远端 Agent。

```text
本机（macOS / Windows / Linux）                          远端 Linux 主机
┌───────────────────────────────────────┐               ┌────────────────────────────────────────┐
│ 浏览器（http://127.0.0.1:<随机端口>） │               │ 反向代理（Nginx / Caddy TLS）          │
│   └─ 全离线 Web UI（Markdown/LaTeX/   │               │   └─ /health, /auth/*, /ws             │
│      Mermaid、Git Diff、在线编辑）    │               │            │                           │
│                  │                    │               │            ▼                           │
│ agy-remote（单文件 Go 客户端）        │  1 条 WSS 复用│ agy-remote-server (127.0.0.1:8624)     │
│   ├─ 本地 HTTP/SSE + Cookie 鉴权      │◄═════════════►│   ├─ 槽位鉴权（scrypt、AT/轮换 RT）    │
│   ├─ 本地审批引擎（Review/Turbo/…）   │  acp + mcp +  │   ├─ 按槽位独立 agy acp 与隔离 HOME    │
│   └─ 10 个 ws_* 本机工作区工具        │  ctrl 帧      │   ├─ 512 帧 / 16 MB 断线重放环形缓冲   │
│                  │                    │               │   └─ 回环 Streamable HTTP MCP 端点     │
│                  ▼                    │               │            │ (127.0.0.1:<随机端口>)  │
│         本机选定的项目目录            │               │            ▼                           │
└───────────────────────────────────────┘               │   agy acp --process-per-session        │
                                                        │   （宿主内置工具四层隔离禁用）         │
                                                        └────────────────────────────────────────┘
```

## 核心特性

- **单条外连 WSS 反向承载 MCP**：本机无需公网 IP、无需端口转发。远端 `agy` 访问服务端 `127.0.0.1` 上的临时 Streamable HTTP MCP 端点，服务端通过既有 WSS 隧道把工具调用反向转发到本机执行。
- **宿主内置工具四层隔离**：服务端为 `agy` 准备空的中转目录，并叠加 `settings.json` 拒绝规则、`PreToolUse` 重定向 Hook、`session/request_permission` 白名单（仅放行 `client_workspace/*`）与空 cwd，防止 Agent 误读误改服务器文件。
- **多槽位并行与会话隔离**：通过 CLI 管理多个槽位账密（`slot add/passwd/disable/delete`）。不同槽位拥有各自独立的 `agy` 子进程（上限 `--max-slots`，满额优先回收空闲槽位）与独立 `HOME` 目录，对话历史与会话列表互不串扰，同槽位内新连自动顶替旧连。
- **断线重放 + 运行中插话与排队**：
  - 断连后服务端保留 5 分钟宽限期，并通过 512 帧 / 16 MB 出站 ACP 环形缓冲按 `seq` 无缝补发；
  - 对话进行中支持原生 ACP **即时插话（Steering）**，也可切换为本地 **排队等待**（支持删除或立即插队发送）。
- **零依赖全离线 Web 工作台**：
  - 所有前端依赖（`marked`、`DOMPurify`、`highlight.js`、`KaTeX` 含字体、`Mermaid`）均通过 `go:embed` 内嵌，不请求任何外部 CDN；
  - 原生风格模型与思考强度选择器、上下文用量胶囊、按槽位统计 5 小时 / 7 天 / 30 天 Token 及总剩余额度弹窗；
  - 支持 `@file` 引用、`/` 斜杠命令、拖拽/粘贴图片、Git `Changes` 变更与 Diff 查看、点击文件引用直接打开与在线编辑；
  - 4 档本地工具审批策略：`Review`（默认：自动放行只读，写文件与命令需确认）、`Auto Edits`、`Turbo`（`allow_all`）、`Strict`；
  - 跨平台单实例保护（重复启动自动唤起已有界面）、Windows `-H=windowsgui` 无黑框系统托盘、Windows 中文 Git 路径与命令行 GBK 自动转 UTF-8。
- **自托管客户端更新分发**：服务端自动热加载 `releases/manifest.json`，客户端收到版本通知后经鉴权接口 `GET /auth/download` 直接下载新版二进制。

---

## 快速开始

### 环境准备

- **服务端**：Linux（`amd64`）、Go 1.24+（编译用）、已安装并登录的 Antigravity CLI（`agy login`），前置 Nginx 或 Caddy 提供 HTTPS。
- **客户端**：任意 macOS（`arm64` / `amd64`）、Windows（`amd64`）或 Linux（`amd64`）电脑，运行期零额外依赖。

### 1. 编译前后端二进制

```bash
git clone https://github.com/lingr25/agy-remote.git
cd agy-remote

# 自动校验前端 JS 语法、三平台 go vet、go test，并构建全部平台产物到 dist/
make build

# 可选：在编译期为客户端预填默认服务器地址
DEFAULT_SERVER_URL="https://your-server.example.com/agy-remote" make build
```

构建产物位于 `dist/`：
- `agy-remote-server-linux-amd64`（Linux 服务端）
- `agy-remote-windows-amd64.exe`（Windows 无黑框托盘客户端）
- `agy-remote-darwin-arm64` / `agy-remote-darwin-amd64`（macOS 客户端）
- `agy-remote-linux-amd64`（Linux 客户端）
- `manifest.json`（含 SHA-256 与大小，供客户端检测更新与下载）

### 2. 部署服务端

将 `dist/agy-remote-server-linux-amd64` 放到 Linux 主机的 `/usr/local/bin/agy-remote-server`，创建首个槽位账号并启动服务：

```bash
sudo install -m 755 agy-remote-server-linux-amd64 /usr/local/bin/agy-remote-server
sudo mkdir -p /var/lib/agy-remote/releases

# 创建槽位账号（交互式输入密码，至少 10 位；服务运行中支持热加载）
agy-remote-server slot add my-laptop

# 直接启动（生产环境建议参考 examples/agy-remote-server.service 配置 systemd）
agy-remote-server serve \
  --listen 127.0.0.1:8624 \
  --data-dir /var/lib/agy-remote \
  --agy-bin agy
```

参考 [`examples/nginx.conf`](examples/nginx.conf) 配置 HTTPS 反向代理后，验证健康检查：

```bash
curl -s https://your-server.example.com/agy-remote/health
```

> **提示**：若服务器需要通过代理访问上游，可将 `--agy-bin`（或 `AGY_REMOTE_BIN`）指向一个薄封装脚本，在脚本中设置代理环境变量后 `exec agy "$@"`。

### 3. 运行客户端

将对应平台的客户端复制到目标电脑运行：

- **Windows**：直接双击 `agy-remote-windows-amd64.exe`，自动打开浏览器工作台并在右下角托盘驻留（无命令行黑框）。
- **macOS / Linux**：
  ```bash
  chmod +x ./agy-remote-darwin-arm64
  ./agy-remote-darwin-arm64
  ```
  常用参数：`--port <端口>`、`--data-dir <配置目录>`、`--no-open`。

在登录页填入服务器地址（如 `https://your-server.example.com/agy-remote`）、槽位名与密码，选定本机项目目录即可开始协作。

---

## 服务端管理命令与配置项

```bash
# 槽位管理（修改自动热加载，无需重启服务端）
agy-remote-server slot list
agy-remote-server slot add <name> [--password-stdin]
agy-remote-server slot passwd <name> [--password-stdin]
agy-remote-server slot disable <name>
agy-remote-server slot enable <name>
agy-remote-server slot delete <name>

# 会话管理
agy-remote-server session list
agy-remote-server session revoke --slot <name>   # 或 --id <sid> / --all

# 按槽位查看用量统计（5h / 7d / 30d / total）
agy-remote-server usage [--slot <name>] [--json]
```

| 参数 | 环境变量 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `--listen` | `AGY_REMOTE_LISTEN` | `127.0.0.1:8624` | 本地 HTTP 监听地址 |
| `--data-dir` | `AGY_REMOTE_DATA_DIR` | `/var/lib/agy-remote` | 存放 `auth_state.json`、`usage.jsonl`、`releases/` |
| `--home-dir` | `AGY_REMOTE_HOME_DIR` | `/var/lib/agy-remote/base-home` | 用于 `agy usage --json` 与回退的基目录 |
| `--homes-dir` | `AGY_REMOTE_HOMES_DIR` | `/var/lib/agy-remote/homes` | 按槽位隔离的 `HOME` 父目录 |
| `--releases-dir` | `AGY_REMOTE_RELEASES_DIR` | `<data-dir>/releases` | 客户端安装包与 `manifest.json` 目录 |
| `--workspace-dir` | `AGY_REMOTE_WORKSPACE_DIR` | `/var/lib/agy-remote/workspace` | 供远端 `agy` 启动的空工作区（含 `.agents/hooks.json`） |
| `--agy-bin` | `AGY_REMOTE_BIN` | `agy` | `agy` 可执行文件或封装脚本路径 |
| `--oauth-token-src` | `AGY_REMOTE_OAUTH_SRC` | `~/.gemini/antigravity-cli/antigravity-oauth-token` | 自动软链到各槽位隔离 HOME 的 OAuth 凭证文件（不读取内容） |
| `--grace` | `AGY_REMOTE_GRACE` | `5m` | WSS 断连后保留 `agy` 子进程的宽限时间 |
| `--max-slots` | `AGY_REMOTE_MAX_SLOTS` | `4` | 同时活跃的槽位 `agy` 进程上限 |

## 一键 SSH 编译与发布（可选）

```bash
DEPLOY_HOST=user@your-server \
DEFAULT_SERVER_URL=https://your-server.example.com/agy-remote \
VERSION=0.5.0 \
make release
```

该命令会依次执行校验、跨平台构建、通过 SSH 上传服务端二进制与 `releases/`、重启 systemd 服务并校验 `/health`。

---

## 本机暴露的 `ws_*` 工作区工具

所有文件类工具均通过规范化真实路径校验，严格约束在选定的项目目录内（禁止 `..` 与符号链接越界）：

- 只读类：`ws_list_dir`、`ws_glob`、`ws_grep`、`ws_read_file`
- 写入类：`ws_write_file`、`ws_edit_file`、`ws_multi_edit`（兼容 CRLF）、`ws_delete_path`、`ws_move_path`
- 命令类：`ws_run_command`（流式输出、超时与进程树终止、Windows 原生命令 GBK 自动转 UTF-8）

## 开源协议

MIT License —— 详见 [LICENSE](LICENSE) 与 [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md)。

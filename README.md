# M365 Copilot2API

<p align="center">
  <img src="https://img.shields.io/github/license/HEXUXIU/M365-Copilot2API" alt="License">
  <img src="https://img.shields.io/badge/Go-1.23%2B-00ADD8?logo=go" alt="Go Version">
  <img src="https://img.shields.io/badge/API-OpenAI%20Compatible-412991?logo=openai" alt="OpenAI Compatible">
  <img src="https://img.shields.io/badge/API-Anthropic%20Compatible-FF6B6B?logo=anthropic" alt="Anthropic Compatible">
</p>

<p align="center">
  <strong>Microsoft 365 Copilot → OpenAI / Anthropic 兼容 API 网关</strong>
</p>

<p align="center">
  <a href="README.md"><b>简体中文</b></a>
  ·
  <a href="README.en.md"><b>English</b></a>
</p>

M365 Copilot2API 是一个用 Go 编写的自托管网关，把微软 365 Copilot 商业订阅背后的 **ChatHub 私有协议**（WebSocket）翻译成标准的 **OpenAI / Anthropic 兼容 API**。Claude Code、OpenCode、Cursor 以及任何 OpenAI 客户端都可以直接用熟悉的格式调用 M365 Copilot。

工作原理概括：**ChatHub 私有协议 ⇄ OpenAI / Anthropic 兼容 API**。连接握手、心跳保活、事件流解析、工具调用转换全部封装在 `internal/chathub` 层，对外只暴露 `/v1/chat/completions`、`/v1/messages` 等标准端点。

项目自带完整 Web 管理控制台，覆盖账号授权（OAuth/PKCE）、API Key 管理、代理池、云端对话管理、用量统计与模型测试，适合个人自部署、自托管使用。

> ⚠️ **免责声明（请务必阅读）**
>
> - 本项目**不是微软官方产品**，与 Microsoft、OpenAI、Anthropic 及其关联公司**均无任何从属或合作关系**。
> - 使用第三方账号池、代理转发等方式接入 M365 服务**可能违反服务商服务条款**，由此产生的一切后果由使用者自行承担。
> - 请遵守当地法律法规与目标平台的服务条款（ToS）。
> - 本项目**仅供个人学习与研究**，**禁止用于商业转售或规模化运营**。
> - 账号被封禁、数据丢失等任何损失，本项目维护者与贡献者**概不负责**。

## 界面预览

<p align="center"><img src="docs/screenshots/02-dashboard.png" alt="仪表盘" style="max-width:860px;border-radius:12px;box-shadow:0 8px 32px rgba(0,0,0,.18)"></p>

<table>
  <tr>
    <td align="center" width="33%"><img src="docs/screenshots/01-login.png" alt="登录页" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>登录</b></sub></td>
    <td align="center" width="33%"><img src="docs/screenshots/03-usage.png" alt="用量统计" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>用量统计</b></sub></td>
    <td align="center" width="33%"><img src="docs/screenshots/04-accounts.png" alt="账号管理" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>账号管理</b></sub></td>
  </tr>
  <tr>
    <td align="center" width="33%"><img src="docs/screenshots/05-apikeys.png" alt="API Keys" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>API Keys</b></sub></td>
    <td align="center" width="33%"><img src="docs/screenshots/06-conversations.png" alt="对话管理" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>对话管理</b></sub></td>
    <td align="center" width="33%"><img src="docs/screenshots/07-proxies.png" alt="代理池" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>代理池</b></sub></td>
  </tr>
  <tr>
    <td align="center" width="33%"><img src="docs/screenshots/08-settings.png" alt="设置" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>设置</b></sub></td>
    <td align="center" width="33%"><img src="docs/screenshots/02-dashboard.png" alt="仪表盘" style="border-radius:10px;box-shadow:0 4px 16px rgba(0,0,0,.12)"><br><sub><b>仪表盘</b></sub></td>
  </tr>
</table>

## 功能特性

| 功能 | 说明 |
|------|------|
| OpenAI 兼容 `/v1/chat/completions` | 支持流式输出与 function calling |
| OpenAI Responses `/v1/responses` | 兼容 Responses 协议（Codex 等客户端） |
| Anthropic 兼容 `/v1/messages` | Claude Code / Cursor 直连 |
| SSE 流式输出 | 普通聊天增量返回；工具轮先判定调用语义，再按端点协议输出 |
| 工具调用转换 | OpenAI function calling ⇄ M365 工具协议（`router` 规划模式，实测可用；详见 [09 号报告](docs/har-mining/09-tool-planning-modes.md)） |
| 内容键会话复用 | 以对话上下文为键复用云端对话，命中时只发送增量消息（类似 DeepSeek 上下文缓存） |
| 会话显式绑定 | `X-M365-Session-Id` 请求头精确指定要继续的会话 |
| 自动清理 | 按闲置时间（默认 2h）或保留数量回收云端对话 |
| 多账号管理 | PKCE 授权 + 账号轮询 + 故障自动转移 |
| API Key 管理 | 控制台创建 / 撤销 / 回读 |
| 代理池 | HTTP / HTTPS / SOCKS5 代理轮换、健康检查、失败冷却 |
| 用量统计 | 按 key / 账号 / 模型 / 端点聚合（`usage.jsonl`） |
| 缓存命中统计 | 命中率、节省 token 仪表盘 |
| 多模态输入 | 支持图片等附件（base64 data URL / https URL），自动完成 M365 上传与消息注解注入 |
| 图像生成 | `/v1/images/generations` |
| Web 控制台 | 账号、密钥、代理池、模型、对话、日志一屏管理 |

Agent 工具协议、会话隔离、模型能力及日志排查详见 [Agent 和三端点兼容性](docs/agent-compatibility.md)。

## 架构

```
┌──────────────┐    OpenAI / Anthropic    ┌──────────────────┐    ChatHub    ┌──────────────┐
│ Claude Code  │ ───────────────────────► │      网关         │ ────────────► │ M365 Copilot │
│ OpenCode     │   /v1/chat/completions   │ (Go, m365-copilot2api) │  WebSocket    │  (云端对话)   │
│ 任意 OpenAI  │   /v1/messages           │  internal/web     │  internal/    │              │
│ 客户端        │   /v1/responses          │                   │  chathub      │              │
└──────────────┘                          └──────────────────┘               └──────────────┘
```

- **协议层（`internal/chathub`）**：封装 M365 Copilot ChatHub 的 WebSocket 私有协议——连接建立、心跳保活、事件流解析（流式 token、工具调用、多模态输入）。对上层只暴露统一的事件接口。
- **会话解析（`internal/web/session_resolver.go`）**：多账号场景下把每个客户端请求稳定解析到固定账号与云端对话，并实现内容键会话复用（见下文原理）。
- **账号轮询与故障转移**：多账号间轮询均衡流量；账号故障（鉴权失效、连接断开等）自动切换到下一个可用账号重试。

## 快速开始

### 环境要求

- Go 1.23+（`go.mod` 声明的最低版本）
- Windows / Linux 均可；Windows 上推荐用仓库自带的 `manage.py` 管理生命周期

### 预编译二进制（推荐）

从 [GitHub Releases](https://github.com/HEXUXIU/M365-Copilot2API/releases) 下载对应平台的二进制：

Release 工作流会先构建管理后台，再将同一份前端产物嵌入各平台二进制（包括 Windows EXE）。更新控制台功能后，需要从包含这些修改的提交重新运行 Release 并替换运行中的二进制；无需在 Windows 客户端安装 Node.js。

| 平台 | 架构 | 文件 |
|------|------|------|
| Linux | x86_64 / arm64 / i386 | `m365-copilot2api-linux-{amd64,arm64,386}` |
| Windows | x86_64 / arm64 / i386 | `m365-copilot2api-windows-{amd64,arm64,386}.exe` |
| macOS | x86_64 / arm64 | `m365-copilot2api-darwin-{amd64,arm64}` |

```bash
# Linux / macOS 示例
chmod +x m365-copilot2api-linux-amd64
./m365-copilot2api-linux-amd64
```

```powershell
# Windows 示例
.\m365-copilot2api-windows-amd64.exe
```

### 源码编译

```powershell
git clone https://github.com/HEXUXIU/M365-Copilot2API.git
cd M365-Copilot2API

# 设置管理员密码（可选，默认 admin123），生产环境务必设置强密码
$env:M365_ADMIN_PASSWORD = "your_strong_password"

go build -o m365-copilot2api.exe ./cmd/server
```

```bash
# Linux / macOS
export M365_ADMIN_PASSWORD=your_strong_password
go build -o m365-copilot2api ./cmd/server
```

### 启动

Windows 上用 `manage.py` 启动（默认后台上运行，日志写入 `server.log` / `server-error.log`）：

```powershell
python manage.py start    # 后台运行，默认监听 0.0.0.0:4141
python manage.py status   # 查看运行状态
python manage.py logs     # 查看最近日志（可加参数 N 指定行数）
python manage.py err      # 查看错误日志
python manage.py stop     # 停止服务
```

> `manage.py` 内部硬编码了仓库绝对路径（`D:\M365-Copilot2API\m365-copilot2api.exe` 等），克隆到其他目录时请先修改脚本顶部的路径常量，并确保先完成编译。

直接运行二进制则默认只监听内网 `http://127.0.0.1:4141`，可通过环境变量 `M365_LISTEN` 覆盖。

### Docker 部署

仓库提供 Dockerfile 和 Compose 配置。Docker 多阶段构建会先构建 React 前端，再将最新静态资源嵌入 Go 二进制，避免后端更新后控制台仍是旧版本。

更新服务器上的源码后，在服务器项目目录执行：

```bash
docker compose up -d --build
```

如果直接部署二进制，请在服务器上依次构建前端和后端，再用新二进制替换旧服务并重启：

```bash
npm --prefix webapp ci
npm --prefix webapp run build
go build -o m365-copilot2api ./cmd/server
```

仅执行 `go build` 不会编译前端源码；修改控制台后必须先构建前端，否则会嵌入仓库中现有的旧静态资源。替换运行中的二进制时请先停止原服务，或构建到新文件名再切换。

### 初始化与第一次调用

浏览器打开控制台（默认 `http://127.0.0.1:4141`）：

1. 用管理员密码登录（首次登录**强制要求修改密码**，默认密码 `admin123`）。
2. 在「账号」页点击**开始授权**：
  - 本机控制台会优先打开 Chrome、Edge、Brave 或 Firefox 的无痕窗口，跳转到 Microsoft 登录页；如果本机无法自动启动无痕窗口，则自动回退到普通授权窗口。
   - 用你的 M365 账号完成登录。
  - 登录完成后窗口会显示空白页或错误页——**这是正常的**，因为回调端点不是真正的网站，授权**尚未完成**。
  - 从授权窗口的**地址栏**复制完整 URL（包含 `code=...&state=...` 参数）。
   - 回到控制台，将 URL 粘贴到「Callback URL」输入框，点击「Confirm and add」。
  - 如果浏览器拦截了普通回退窗口，请允许本站弹窗后重试。
3. 授权成功后，在「API Key」页**创建第一个 API Key**。
4. 用下面的 API 示例验证调用。

> 有多个 M365 账号时可以重复授权，网关会以轮询 + 故障转移的方式自动调度全部账号。

### 单账号 ROPC 诊断

在项目根目录用交互式终端运行。仅测试本人有权使用的工作或学校账号。两种工具都不需要启动网关，任选一种即可。

**Go 版**直接调用网关的 `auth.ROPC` 和 ChatHub 客户端，读取当前终端的 OAuth 和出站代理环境变量。首次运行需要下载 Go 依赖。

```bash
# 登录并发送一条测试消息
go run ./cmd/ropc-probe

# 只验证登录
go run ./cmd/ropc-probe --auth-only

# 使用相同的客户端和权限，改用浏览器 PKCE 登录并测试对话
go run ./cmd/ropc-probe --pkce

# 使用 PKCE 登录，只检查该账号返回的模型选择器，不发送消息
go run ./cmd/ropc-probe --pkce --models
```

如果出现 `invalid_client / AADSTS7000218`，说明本次请求缺少应用凭据。重复输入用户密码无法解决这个问题。使用 `--pkce` 时，在浏览器中打开工具打印的链接，选择目标账号并登录。将包含 `code` 和 `state` 的完整回调网址仅粘贴到本次运行的终端。工具会验证回调地址和随机生成的 `state`。此模式需要人工登录，成功结果仅适用于 PKCE。

**Python 版**采用 Go 服务默认的客户端和权限，直接请求微软的 `organizations` 端点，不读取服务端的自定义设置。

```bash
# 只验证登录，无需第三方依赖
python3 scripts/ropc_probe.py --auth-only

# 完整测试，包含登录和一条真实的 Copilot 消息
python3 -m venv .venv
.venv/bin/python -m pip install 'websockets>=14,<16'
.venv/bin/python scripts/ropc_probe.py
```

密码在终端隐藏输入。脚本只使用本次登录得到的令牌，不写入账号池或凭据文件。完整测试会消耗一次对话请求，可能留下云端会话记录。收到预期回复 `PONG` 才判定对话成功。退出码 2 代表授权失败，3 代表对话未通过。遇到 MFA、改密或同意提示时，请通过浏览器 PKCE 登录。

### 账号模型同步

在控制台「设置 → 模型映射」中点击「同步模型」，或单独运行上面的 `--pkce --models` 诊断。网关使用第一个有刷新令牌的账号请求 `POST https://copilot.cloud.microsoft/resources/app-shell-action`（`RefreshNavPane` action）。此路径和 `availableModelSelectionOptions[].itemGroup` 嵌套格式来自 2026-12-29 的浏览器响应。只读取真实选择器，不再从公共前端 JavaScript 文件猜测账号可用模型。不复用抓包中的会话 Cookie 或客户端权限声明；浏览器抓包确认了响应格式，CLI 的 Bearer 请求仍需账号实测。

- 成功时，模型目录依据账号选择器返回的 ID（以及管理员手动映射、独立图片接口的模型）生成。
- 失败时，保留最近一次成功结果；没有成功记录时保留历史兼容列表，控制台明确标记该列表尚未验证，并显示同步错误。
- 通用选择器 `Magic`、`Chat`、`Reasoning` 分别映射为 `copilot-auto`、`copilot-fast`、`copilot-deep-thinking`。这些选择档位不代表特定的底层 GPT 或 Claude 版本。
- 如微软接口或返回结构发生变化，诊断会提示失败，而不是把历史列表伪装成新同步结果。选择器验证并不能证明账号池中每个账号都支持同样的模型。

若 `--models` 提示缺少选择器字段，可以通过浏览器开发者工具的 Network 面板重新加载已登录的 Copilot 页面、展开模型菜单，并导出经过清理的 HAR。使用离线诊断模式（不需要重新授权）：

```bash
go run ./cmd/ropc-probe --models-har ~/Downloads/copilot.har
```

它仅输出已知 Copilot 服务的请求方法、安全路由、HTTP 状态及识别到的选择器 ID。对于仅出现字段标记而无法解析的序列化响应，会标记为候选，不宣称模型可用。不要分享原始 HAR 文件、请求头、令牌或回调地址。

## 配置说明

全部通过环境变量配置，也可以用 `.env.example` 作为起点。应用启动时会优先读取显式设置的环境变量。

### 核心

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `M365_LISTEN` | `127.0.0.1:4141` | 监听地址（`manage.py` 与 Docker 内置为 `0.0.0.0:4141`） |
| `M365_ADMIN_PASSWORD` | `admin123` | 管理员密码（首次登录强制修改） |
| `M365_DATA_DIR` | `~/.config/m365-copilot2api` | 数据目录（token、密钥、用量等集中存储；`manage.py` 内置为 `data/`） |
| `M365_CONFIG` | `~/.config/m365-copilot2api/accounts.json` | 账号配置文件路径 |
| `M365_SESSION_TTL_MINUTES` | `120` | 会话绑定存活时间（分钟），过期从 `sessions.json` 清除 |
| `M365_CONTEXT_TTL_MINUTES` | `120` | 上下文指纹复用窗口（分钟） |
| `M365_CONTEXT_SIMILARITY` | `0.6` | 上下文相似度复用阈值（0~1，Jaccard 相似度） |
| `M365_LOG_LEVEL` | `info` | 日志级别；已有控制台设置优先 |
| `M365_DEBUG_CAPTURE_CONTENT` | `false` | debug 级别下额外采集有界诊断内容，可能含敏感消息，仅短时排查使用 |
| `M365_ACCOUNT_DEFAULT_CONCURRENCY` | `8` | 每个账号同时进行的上游调用上限；其余账号仍可继续接收请求 |
| `M365_PUBLIC_IDENTITY_POLICY` | `false` | 公开身份策略总开关；仅在微软反代渠道显式设为 `true` 时启用身份预设及正文、推理、引用和流式清洗 |

### 冷却账号自动禁用

在「已授权账号」列表勾选账号后，点击「检测限流」，选择聊天模型并执行检测。默认勾选「确认限流后禁用账号」，也可以取消勾选仅检测。检测会向每个所选账号发送真实的最小请求，可能消耗额度；文本限流提示会再确认一次。连接、握手和鉴权错误显示为检测失败，不作为限流自动禁用。检测通过不会自动启用已停用的账号；结果仅代表所选模型在检测时刻的状态。

在控制台「账号」页可以开启「自动禁用冷却中的账号」，默认关闭。开启后会立即禁用当前处于账号冷却中的账号，并在后续请求失败导致账号进入冷却时自动关闭其调度。设置通过 `autoDisableCooldownAccounts` 字段保存在 `settings.json`，无需重启即可生效。

禁用状态会持久化，冷却结束、服务重启或关闭此选项都不会自动重新启用账号。故障恢复后，请在账号页手动启用调度。此选项不会修复 `WS_HANDSHAKE` 等上游连接错误；所有账号被禁用后仍无法调用，需要先修复网络、代理或授权问题。仅图片生成专用的额度冷却不会禁用整个账号。

更新此功能时需要在部署环境先构建 `webapp` 前端，再编译 Go 后端，确保新开关被嵌入二进制。

### 自动清理

云端对话被视为「缓存条目」：会话命中时自动刷新存活时间，长期闲置或超出数量上限的对话由后台循环回收。

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `M365_AUTO_CLEANUP` | 开启 | 云端对话自动清理开关（设为 `0` / `false` / `no` / `off` 关闭） |
| `M365_AUTO_CLEANUP_INTERVAL_MINUTES` | `30` | 扫描周期（分钟） |
| `M365_AUTO_CLEANUP_MAX_AGE_HOURS` | `2` | 闲置超过即回收（小时） |
| `M365_AUTO_CLEANUP_KEEP_N` | `100` | 最多保留的云端对话数 |

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `M365_CLEANUP_MODE` | `after_response` | 本地对话索引清理模式（`after_response` / `keep_n` / `max_age`） |
| `M365_CLEANUP_KEEP_N` | `5` | `keep_n` 模式的保留量 |
| `M365_CLEANUP_MAX_AGE_HOURS` | `24` | `max_age` 模式的时限 |

### 工具与推理

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `M365_TOOL_PLANNING_MODE` | `router` | 工具规划模式：`router`（网关路由规划）/ `native`（云端原生规划） |
| `M365_MAX_TOOL_CALLS_PER_TURN` | `1` | 单轮最多并行工具调用数（有副作用操作自动降为串行） |
| `M365_MAX_TOOL_ROUNDS` | `16` | 单次请求最大工具轮次 |
| `M365_CONTEXT_WINDOW` | `128000` | 上下文窗口 |
| `M365_MAX_OUTPUT_TOKENS` | `16384` | 最大输出 Token |
| `M365_CHAT_TIMEOUT_SECONDS` | `120` | 聊天超时（秒） |
| `M365_IMAGE_TIMEOUT_SECONDS` | `150` | 图片处理超时（秒） |

### 代理池与认证

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `M365_PROXY_POOL` | 空 | 代理列表（逗号或换行分隔，支持 http / https / socks5） |
| `M365_PROXY_INSECURE_TLS` | — | 信任自签代理证书（`1` / `true`） |
| `M365_PROXY_HEALTH_URL` | 默认探测地址 | 代理健康检查目标 |
| `M365_BROWSER_CLIENT_ID` / `M365_BROWSER_AUTHORITY` / `M365_BROWSER_REDIRECT_URI` / `M365_BROWSER_SCOPE` | 内置 | 浏览器 PKCE 的 OAuth 配置 |
| `M365_DEVICE_CLIENT_ID` / `M365_DEVICE_AUTHORITY` / `M365_DEVICE_SCOPE` | 内置 | Device Code 的 OAuth 配置 |
| `M365_CLIENT_ID` / `M365_AUTHORITY` / `M365_REDIRECT_URI` / `M365_SCOPE` | 内置 | 兼容旧配置；流程专用变量未设置时作为回退 |

### 数据文件

| 变量 | 说明 |
|------|------|
| `M365_TOKEN_CACHE` | Token 缓存文件（未设置时落到数据目录） |
| `M365_SESSION_CACHE` | 会话绑定缓存文件（默认 `sessions.json`） |
| `M365_CONVERSATION_CACHE` | 本地对话索引（默认 `conversations.json`） |
| `M365_API_KEYS` | API Key 存储文件 |
| `M365_USAGE_LOG` | 用量统计日志（默认 `{data_dir}/usage.jsonl`） |
| `M365_DEBUG_LOG` | 调试日志文件（请求 / 响应元数据） |

## 使用示例

### 基础聊天（OpenAI 格式）

```bash
curl http://127.0.0.1:4141/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-5.6-sol",
    "messages": [{"role": "user", "content": "你好"}]
  }'
```

### 流式输出

```bash
curl http://127.0.0.1:4141/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-5.6-sol",
    "messages": [{"role": "user", "content": "1+1=?"}],
    "stream": true
  }'
```

### 显式指定会话（内容键复用 + 增量发送）

携带同一 `X-M365-Session-Id` 的请求会被绑定到同一条云端对话，命中时网关只把新增历史部分发送给上游：

```bash
curl http://127.0.0.1:4141/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -H "X-M365-Session-Id: my-project-session" \
  -d '{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"继续我们刚才的讨论"}]}'
```

### 多模态图片输入（OpenAI 格式）

客户端用标准的 OpenAI `image_url` 格式传图即可，网关会自动把图片上传到 M365 的 `UploadFile` 端点，并在 ChatHub 消息里注入文件注解（无需客户端感知上游细节）：

```bash
# base64 data URL 方式
curl http://127.0.0.1:4141/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-5.6-sol",
    "messages": [{
      "role": "user",
      "content": [
        {"type": "text", "text": "这张图里是什么颜色？"},
        {"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB..."}}
      ]
    }]
  }'
```

也可以直接传 https 图片 URL（仅公网地址，带 SSRF 防护；本地图请用 data URL）。Responses 协议的 `input_image` / `input_file` 同样支持。

### Anthropic 格式（Claude Code / Cursor）

```bash
curl http://127.0.0.1:4141/v1/messages \
  -H "x-api-key: YOUR_API_KEY" \
  -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-5.6-sol","max_tokens":1024,"messages":[{"role":"user","content":"你好"}]}'
```

上游返回的推理内容（ChainOfThought）会映射为 Anthropic `thinking` block，Claude Code 中可正常显示与使用。

## 对接 Claude Code

在 `~/.claude/settings.json` 的 `env` 中指向网关：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:4141",
    "ANTHROPIC_MODEL": "gpt-5.6-sol",
    "ANTHROPIC_API_KEY": "m365_你的密钥"
  }
}
```

其他任何支持 OpenAI / Anthropic `base_url` 配置的客户端（OpenCode、Cursor、Codex 等）同理，把 `BASE_URL` 指向网关即可。

> 作者不针对任何第三方 Agent 框架的兼容性提供适配与排查。如有需要，自行适配。

控制台「API Keys」页的「使用 API 密钥」弹窗可直接生成 Claude Code 的 `settings.json` 配置与终端环境变量，复制即可。

> ⚠️ **认证冲突提醒**：如果系统环境变量残留了 `ANTHROPIC_API_KEY`，或同时配置了 `ANTHROPIC_AUTH_TOKEN`，Claude Code 会告警「认证可能不工作」。请二选一：让 `settings.json` 的 `env` 覆盖系统级变量，或删除系统级 `ANTHROPIC_*`。

## 可用模型

网关默认内置模型映射（可在控制台「设置」页增删与调整默认推理级别）：

| 模型 | 默认推理级别 | 说明 |
|------|-------------|------|
| `gpt-6.1-sol` / `gpt-6-sol` | `medium` | GPT-6.1 Sol / GPT-6.0 Sol 推理模型（上游对应 `Gpt_61_Sol_Reasoning` / `Gpt_6_Sol_Reasoning`） |
| `gpt-6-reasoning` / `gpt-6-astra` | `medium` | GPT-6 推理（上游对应 `Gpt_6_Reasoning`，需 Paid 场景席位）/ GPT-6 Astra |
| `gpt-5.6-reasoning` / `gpt-5.6` | `medium` | GPT-5.6 推理与快速模型（上游对应 `Gpt_5_6_Reasoning` / `Gpt_5_6_Chat`） |
| `gpt-5.5` / `gpt-5.4` / `gpt-5.3` / `gpt-5.2` | `medium` | 快速模型（上游对应 `Gpt_5_x_Chat`，`reasoning_effort` 可切 `_Reasoning`） |
| `claude-sonnet` / `claude-sonnet-5` | `medium` | Claude Sonnet 模型（上游对应 `Claude_Sonnet` / `Claude_Sonnet_5`） |
| `claude-opus` / `claude-fable` | `medium` | Claude Opus 与 Fable 模型（上游对应 `Claude_Opus` / `Claude_Fable`） |
| `grok-4.5` / `grok-reasoning` | `medium` | Grok 系列模型（上游对应 `Grok_4_5` / `Grok_Reasoning`） |
| `flux-3` / `flux-4` | - | 生图模型（走 `/v1/images` 真实图像管线） |

- 模型映射把公开模型名翻译成发往 M365 上游的 `tone` 请求参数；控制台可增删映射、调整默认推理级别。
- 注意：各模型的可用性取决于账号所属租户的订阅席位及管理员策略，部分受限模型（如 Claude_Sonnet_5、Gpt_6_Reasoning）在未配置付费席位的账号上会收到上游授权拦截。
- 推理强度通过 OpenAI 兼容的 `reasoning_effort` 参数调整（`none/minimal/low/medium/high/xhigh`），不再用虚假模型名区分档位。
- M365 订阅会上线的新模型名（如 `gpt-5.2`、`gpt-5.4`、`codex` 系）以实际目录为准，可在控制台配置导入。

## 内容键会话复用原理

多账号场景下，网关会用「内容键（context key）」把请求复用到已有云端对话上，机制对标 DeepSeek 式上下文缓存：**同一个对话上下文只维护一条云端会话，命中时只把增量新消息发给上游**，不仅省去重建上下文的开销，也更贴近多轮工具的体验。核心实现在 `internal/web/session_resolver.go`。

客户端请求到达后，`.Resolve()` 按以下优先级决定重用哪个会话：

1. **显式会话（`X-M365-Session-Id`）**：请求头显式指定的会话 ID 优先级最高，不参与任何身份判定，由调用方主动决定要连接到哪条云端对话。
2. **内容键前缀命中**：当请求的消息序列与某条已记录会话的历史**完全一致**（按最近 3 条消息计算内容指纹）时，直接复用该会话及其云端对话。此时返回的 `HistoryLen` 表示「云端对话已包含的消息条数」，上层据此只发送 `messages[HistoryLen:]` 增量。
3. **相似度兜底**：若消息不是严格前缀，但与某条最近活跃（`M365_CONTEXT_TTL_MINUTES` 窗口内）会话的最后消息相似度超过阈值（`M365_CONTEXT_SIMILARITY`，默认 0.6），仍复用该会话（此时增量边界未知，发送全量）。
4. **兜底新建**：都未命中时，按 `user` 字段 / IP+UA 指纹或轮询绑到合适的账号与轮询逻辑新建会话。

几个特性由此而来：

- **跨 IP / 跨账号复用**：内容指纹作为键全局唯一主键，不关心发起方是谁——换一台机器、换一个 M365 账号，只要对话上下文一致就能接上同一条云端会话。
- **只发增量**：严格前缀命中时上层只补发新消息，等价于把云端对话当作上下文缓存用。
- **线程与清理联动**：会话绑定持久化在 `sessions.json`（0600），过期时间由 `M365_SESSION_TTL_MINUTES` 控制；长期无命中的会话会随自动清理按同一窗口（默认 2 小时）被回收。

## 内容自动清理

云端对话被视作「缓存条目」：**会话命中 = 刷新存活时间；空闲 = 过期**。后台循环默认每 30 分钟回收：

- 空闲超过 `M365_AUTO_CLEANUP_MAX_AGE_HOURS`（默认 2 小时）的云端对话；
- 或超出数量上限 `M365_AUTO_CLEANUP_KEEP_N`（默认 100）的最老对话。

**以下对话永不回收**：白名单对话、有活跃会话绑定正在引用的对话、最近使用过的用户会话。删除云端对话时会联动清理本地索引与会话绑定，杜绝幽灵会话，防止后续请求复用已删除的对话导致串号或报错。详见 `internal/web/auto_cleanup.go`。

## API 端点参考

### 对外兼容端点（`/v1/*`）

| 端点 | 方法 | 说明 |
|------|------|------|
| `/v1/models` | GET | 模型目录 |
| `/v1/chat/completions` | POST | 聊天补全（流式 / 工具调用） |
| `/v1/responses` | POST | OpenAI Responses 协议 |
| `/v1/messages` | POST | Anthropic Messages（需 `x-api-key` + `anthropic-version`） |
| `/v1/images/generations` | POST | 图像生成 |
| `/v1/sessions` | GET / POST | 查询会话绑定 / 按 `session_id` 查询或创建 |
| `/v1/sessions/{id}` | DELETE | 解除会话绑定 |

### 通过公开 GET 接口添加授权账号

这两个请求都无需网关管理员登录或 API Key。调用者仍须在微软页面完成账号登录和授权。成功后，网关将该账号加入或更新到共享账号池。若服务对公网开放，任何能访问接口并完成微软授权的人都可添加账号。

1. 调用 `GET /api/auth/start`，返回 `{"url":"…","state":"…"}`。在浏览器打开返回的 `url`，完成微软登录。
2. 将地址栏中包含 `code`、`state` 的完整回调网址作为 `url` 参数提交给 `GET /api/auth/callback`。对整个网址进行一次 URL 编码，不要先解码内部的 `code`。两次请求需在 10 分钟内到达同一网关进程，每个授权结果仅可提交一次。

macOS（zsh）示例，先设置自己的网关地址并开始授权。

```zsh
base_url=https://your-gateway.example
curl -sS "$base_url/api/auth/start"
```

登录完成后，复制微软页面地址栏中的完整回调网址，再运行下方命令。命令通过标准输入读取剪贴板中的网址，避免把授权码写进命令历史。请勿在反向代理访问日志中记录授权接口的查询参数。

```zsh
pbpaste | tr -d '\r\n' | curl -sS -G --data-urlencode 'url@-' "$base_url/api/auth/callback"
```

成功时返回 HTTP 200，响应形如 `{"status":"authenticated","account":{"id":"…","email":"…","displayName":"…","status":"online","oid":"…","tid":"…"}}`。失败时读取 `error.type` 和 `error.message`。无效或过期的授权返回 400，已使用的授权返回 409。响应不含令牌。已有的 `GET /api/auth/status?state=…` 仍可凭 state 查询本次授权状态，请妥善保管 state。

### 管理 API（`/api/*`，需管理员登录态）

| 端点 | 说明 |
|------|------|
| `/api/admin/login` · `/logout` · `/session` | 管理端登录态 |
| `/api/admin/change-password` | 修改管理员密码（首次登录强制） |
| `/api/admin/keys` | API Key 管理（创建 / 撤销 / 回读） |
| `/api/admin/models` · `/models/test` | 模型目录 / 单模型连通测试（不依赖明文 Key） |
| `/api/admin/settings` | 运行时设置查看与修改 |
| `/api/admin/proxy-pool` | 代理池管理 |
| `/api/accounts` · `/refresh` · `/delete` | 账号管理 |
| `/api/auth/launch` | 在网关主机打开授权浏览器 |
| `/api/conversations` · `/api/m365/conversations` | 本地 / 云端对话列表、删除、清理、白名单 |
| `/api/stats` · `/stats/reset` | 缓存命中统计 |
| `/api/usage` · `/usage/logs` | 用量统计仪表盘与明细 |
| `/api/chat` · `/chat/stream` | 控制台内即时对话 |
| `/api/health` · `/api/version` | 健康检查 / 版本 |

## 测试

仓库自带完整单元测试（会话解析、自动清理、工具路由、协议兼容、用量统计等），运行：

```bash
go test ./...
```

例如会验证：默认自动清理闲置窗口为 2 小时（`internal/web/auto_cleanup_test.go`）、内容键前缀命中只发送增量（`session_resolver_test.go`）、Responses / Anthropic 协议事件序列等。

## 目录结构

```
M365-Copilot2API/
├── cmd/server/            # 入口，HTTP 服务启动
├── internal/
│   ├── web/               # HTTP 路由、会话解析器、自动清理、管理 API、用量统计
│   │   ├── session_resolver.go   # 内容键会话复用（四重指纹）
│   │   ├── auto_cleanup.go        # 云端对话自动清理
│   │   ├── usage.go               # usage.jsonl 用量统计
│   │   └── ...                    # 工具调用、协议转换、代理池、密钥管理等
│   ├── chathub/           # M365 Copilot ChatHub WebSocket 客户端
│   ├── auth/              # OAuth / PKCE
│   ├── mcp/               # MCP 工具网关（SSE / JSON-RPC）
│   └── outbound/          # HTTP 代理池
├── web/                   # 管理控制台（纯 HTML / JS 单页）
├── scripts/               # 运维脚本
│   ├── e2e_test.py        # 端到端测试
│   ├── chathub_probe.py   # ChatHub 协议探针
│   ├── genprobe.py        # 图像生成协议探针（原始帧 dump）
│   ├── multimodal_probe.py # 多模态图片输入探针（上传 + 注解流程）
│   ├── test-recorder.ps1  # Windows 测试录制
│   └── m365-upload-forensic-trace.user.js  # 上传取证脚本
├── docs/screenshots/      # 界面截图
├── manage.py              # start / stop / status / logs / err 进程管理
├── docker-compose.yml · Dockerfile
└── data/                  # 运行数据（由 M365_DATA_DIR 指定）
```

## 安全说明

- **默认仅监听内网**：直接运行二进制默认 `M365_LISTEN=127.0.0.1:4141`；对外提供服务务必通过 TLS 终泄反向代理（Nginx / Caddy），并为 SSE 与 WebSocket 开启长连接与 `proxy_buffering off`。
- **首次登录强制改密**：使用默认密码或引导密码完成首次登录后必须修改管理员密码。
- **密钥最小暴露**：API Key 控制台创建后即可回读，请妥善保护控制台访问权限。
- **数据落盘权限**：账号凭据、Token 缓存、会话绑定、API Key 等数据文件以 `0600` 权限写入，数据目录建议 `0700`。请定期备份数据目录。

## 常见问题

**Q1：为什么云端对话越来越多？**

后台每 30 分钟自动清理一次：回收闲置超过 2 小时（`M365_AUTO_CLEANUP_MAX_AGE_HOURS`，默认 2）或超出数量上限（`M365_AUTO_CLEANUP_KEEP_N`，默认 100）的云端对话；被活跃会话引用、白名单中的对话永不回收。调低这两个值可以清理得更激进；彻底关闭用 `M365_AUTO_CLEANUP=0`（不推荐，云端对话会无限膨胀，可能触发风控）。

**Q2：如何切换 M365 账号？**

不需要切换。多账号场景下网关自动轮询所有可用账号，单账号故障自动转移到下一个。要增加账号，直接在控制台发起新的 PKCE 授权即可。

**Q3：Claude Code 提示「认证可能不工作」怎么办？**

通常是系统环境变量残留了 `ANTHROPIC_API_KEY`，或同时配置了 `ANTHROPIC_AUTH_TOKEN` 导致两种认证方式冲突。只保留 `~/.claude/settings.json` 中的 `ANTHROPIC_API_KEY`（settings 会覆盖系统级变量），并删除系统级残留或 `AUTH_TOKEN`。

**Q4：X-M365-Session-Id 是什么？**

网关默认按内容（上下文前缀 / 相似度）自动复用会话；当你希望在客户端侧显式控制会话与云端对话的对应关系时，携带 `X-M365-Session-Id` 请求头，网关直接绑定到该 ID（本地内容指纹不再参与优先级判定）。

**Q5：对话出现串号 / 上下文错乱？**

会话绑定在到期后会自动清除。若本地缓存与云端不同步，可在控制台「对话」页手动删除该云端对话，网关会连同本地绑定一起清理重建。

## 贡献指南

PRs Welcome！提交前请留意：

1. Fork 仓库并创建独立分支，一个 PR 聚焦一个问题。
2. 切勿提交任何凭据、cookie、账号缓存、日志或构建产物。
3. 改动 Go 文件前先 `gofmt -w`，提交前跑完 `go test ./...`、`go vet ./...` 与 `go build ./...`。
4. 描述行为变化，涉及新逻辑时附上对应测试。

详见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 许可证

[AGPL-3.0 with Non-Commercial API Relay Restriction](LICENSE)。

**本项目禁止作为付费 API 中继服务使用。** 请勿将本项目用于任何形式的商业 API 转售、付费代理、按量计费服务等。如果你有大量生产级需求，请直接订阅 [Azure OpenAI](https://azure.microsoft.com/en-us/products/ai-services/openai-service) —— 那才是正途。

这条限制纯粹是为了项目存活。一旦出现商业转售，极易引来法律风险导致项目被下架。我不想看到这个项目 GG，希望大家理解并遵守。

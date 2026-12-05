# Agents Waystation（驿站）

**让编码 Agent 运行在拥有你代码的机器上，并可从任意设备查看、审批和转向。**

[![CI](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml/badge.svg)](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml)
[![Release: v0.1.2](https://img.shields.io/badge/release-v0.1.2-blue.svg)](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.2)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[English](README.md) | [简体中文](README.zh-CN.md)

**下载：**[Windows 安装包](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.2/waystation-0.1.2-x64-windows-setup.exe) ·
[macOS（Apple 芯片）](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.2/waystation-0.1.2-arm64-macos.dmg) ·
[Android APK](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.2/waystation-0.1.2-arm64-android.apk) ·
[全部版本](https://github.com/wkcaeser/agents-waystation/releases)。安装包默认连接托管实例。

![Agents Waystation 会话界面](docs/images/web-session.png)

*Web 客户端：实时工具调用、模型选择，原生 Codex 会话仍留在工作机上。*

Agents Waystation 是编码 Agent 的自托管控制面。Codex CLI、Claude Code、
DeepSeek Harness（DSH）与 ACP Agent 继续运行在仓库、凭据和工具链所在的机器上。
Server 只中继命令、镜像会话历史，绝不会在云端运行 Agent。

> **直接试用托管实例：** [https://aw.wkcaeser.top](https://aw.wkcaeser.top)
> ——开放注册，需邮箱验证。桌面与 Android 安装包默认指向该 Server，下载后登录即可
> 使用；点 **更改服务器** 可改为你自己的部署。私有代码仍建议自托管。

## 为什么

编码 Agent 的价值取决于它能接触到的环境。把它搬进云端沙箱，意味着要把代码、
密钥和工具链复制到别处。

Waystation 走的是相反的路：

- **执行留在你的机器上。** Server 只是中继与控制面，不是 Agent 运行时。
- **原生会话仍是事实源。** Connector 读取每个 Harness 自己的会话存储并按需镜像；
  Server 不会另造一份历史。
- **从任意位置访问。** 一个账号、一份会话列表、一套审批流程，覆盖所有已配对
  机器和你登录的每台设备。

## 功能

- **一个账号，所有机器。** 按需配对多台主机（Host），在一个列表中看到所有
  Harness 产生的会话。
- **带工具调用的实时对话。** 流式显示 Agent 输出、推理和工具调用；向上滚动时，
  更早的历史从原生会话加载。
- **审批与中断。** 在任意设备上回答权限请求、停止正在运行的轮次。审批能力取决于
  Harness：Codex 与 Claude Code 提供审批流程，DSH 不提供审批能力。
- **排队追问与转向。** 轮次运行中仍可继续输入。所有 Harness 都能通过 Server
  排队；Codex 与 DSH 还支持在轮次内转向。
- **模型与权限选择。** 在对话中直接选择 Harness 报告的模型和权限模式。
- **主机监控。** CPU、内存、负载、磁盘、网络，以及 NVIDIA GPU、昇腾 NPU 与 DCU
  加速器；还可按需查看进程和只读的 Docker 信息。
- **文件与附件。** 在提示词中添加图片和文件，下载会话产出的文件；访问范围受
  Connector 的工作区根目录限制。
- **适配不同规模的身份体系。** 邮箱/密码和 Google 登录，开放或邀请制注册，
  以及活跃用户数上限。
- **Web 推送。** 可选的浏览器推送，在需要你处理时通知已订阅设备。
- **Web、桌面与 Android 客户端。** Server 提供 React Web 客户端；Tauri 桌面端
  面向 Windows/macOS；Android 是查看器/控制器。

| Harness | 审批 | 轮次内转向 | 队列 |
| --- | --- | --- | --- |
| Codex CLI | 支持 | 支持 | 支持 |
| Claude Code | 支持 | — | 支持 |
| DeepSeek Harness（DSH） | — | 支持 | 支持 |
| ACP Agent | Agent 声明权限请求时支持 | — | 支持 |

## 客户端

Web 客户端始终由你自己的 Server 提供，因此所有 URL 天然同源。

![Web 客户端：新建会话](docs/images/web-overview.png)

*桌面浏览器体验：左侧是主机与工作区，中间是输入框和 Harness 选择器。*

![手机上的 Web 会话](docs/images/web-mobile-session.png)

*同一会话在手机上的布局；窄屏自适应，无需单独的移动应用。*

![首次连接页面](docs/images/connect-desktop.png)

*桌面壳与 Android 壳渲染的首次启动 Connect 页面。官方安装包已预填托管实例地址；
也可填写任意其他 Server 地址，包括局域网或 TLS 地址。*

> **预览版打包说明。** 桌面安装包未签名，CI 产出的 Android APK 使用调试签名。
> 新安装默认连接托管实例，可点 **更改服务器** 改为自托管。只安装来自可信来源的包，
> 并预期系统给出版本/来源警告。

## 快速开始

### 使用托管实例（最快）

打开 [https://aw.wkcaeser.top](https://aw.wkcaeser.top) 注册账号（需邮箱验证；
配置了 Google 登录时也可用 Google），然后在 **主机 → + 连接** 生成配对码并连接
一台机器。桌面与 Android 安装包已默认指向该 Server。该实例为尽力而为的预览服务，
不保证可用性与数据保留；私有仓库或长期使用请自托管。

### 使用 Docker Compose 自托管（正式使用推荐）

需要 Docker Compose v2，以及一个空闲的本地端口（默认 `8080`）。

```bash
git clone https://github.com/wkcaeser/agents-waystation.git
cd agents-waystation
./deploy/quickstart.sh
```

脚本会创建带随机密钥的本地 `.env`，构建镜像，启动 PostgreSQL、Redis 与
Waystation，并等待 `http://127.0.0.1:8080/readyz` 就绪。

1. 打开 [http://127.0.0.1:8080](http://127.0.0.1:8080) 注册第一个账号。未配置
   SMTP 时会自动完成验证。
2. 打开 **Hosts** 面板，点击 **+ Connect**。页面会显示一次性配对码：8 位字符，
   10 分钟后过期。
3. 在拥有代码和 Agent 的机器上，从代码检出目录运行 Connector 安装器：

Linux/macOS：

```bash
./deploy/install-connector.sh \
  --server http://127.0.0.1:8080 \
  --pair-code <code>
```

Windows（PowerShell）：

```powershell
.\deploy\install-connector.ps1 -Server http://127.0.0.1:8080 -PairCode <code>
```

安装器会复用本地二进制、从源码构建或下载 Release 资产；配对后把 Server 地址保存到
`~/.waystation/connector`，并安装 systemd 用户级 unit、LaunchAgent 或 Windows
登录启动项。Connector 在另一台机器上时，请使用 Server 可达的局域网/TLS 地址；
生产单机部署见
[Docker 生产部署](docs/operations.md#production-docker-compose)。

### 本地开发

需要 **Go 1.27.3**、**Node.js 22+**、**pnpm 10**，以及用于开发环境的 Docker
（PostgreSQL 与 Redis）。

```bash
cp .env.example .env   # 将 WAYSTATION_SECRET 设为 32 位以上随机值
make db-up             # PostgreSQL: :55432，Redis: :56379
make build             # Server、Connector 与 Web 客户端
make dev-server        # 终端 1
make dev-connector     # 终端 2
```

没有单独的 Vite 开发服务器步骤。Server 在根路径直接提供 `src/apps/client/dist`
中已构建的客户端，`make build` 会执行 `make build-client`
（`pnpm --filter @waystation/client build`）。

## 架构

```text
Web 浏览器 ─┐
桌面应用   ─┼──▶ Go Server ──▶ PostgreSQL   持久事实：账号、会话、
Android 应用┘      │           事件、命令、队列、附件
                   │           Redis        可选：presence 与限流
                   │
                   │ 出站 WSS（Connector 主动连接 Server；工作机不开放入站端口）
                   ▼
            工作机上的 Go Connector
                   ├── Codex CLI
                   ├── Claude Code
                   └── DeepSeek Harness（DSH）/ ACP Agent
```

桌面应用内置 Connector sidecar；Android 应用仅作查看器/控制器，不运行 Agent。
PostgreSQL 持有持久时间线，Redis 可选，WTP v2 通过一条 WebSocket 传输会话事件、
命令、队列状态和主机指标。

## 组件

| 组件 | 路径 | 作用 |
| --- | --- | --- |
| Server | `src/services/server` | Go HTTP API、WTP v2 实时协议、认证、PostgreSQL 迁移、附件、登录门户 |
| Connector | `src/services/connector` | Go Agent 宿主，含 Codex、Claude Code、DSH、ACP 适配器 |
| Web 客户端 | `src/apps/client` | React/TypeScript UI，由 Server 在根路径提供 |
| Client core | `src/packages/client-core` | 不含 React 的传输与事件折叠逻辑 |
| 协议 | `src/packages/protocol` | Protobuf 定义与 Go/TypeScript 生成绑定 |
| 桌面壳 | `src/apps/shell-desktop` | Tauri 2 桌面应用（Windows/macOS），内置 Connector sidecar |
| Android 壳 | `src/apps/shell-android` | Android 构建说明与 manifest 补丁；查看器/控制器 |
| 部署 | `deploy/` | Dockerfile、Compose、quickstart 与 Connector 安装器 |
| 文档 | `docs/` | 自托管、运维、API、安全与开发指南 |

## 配置

Server 配置全部来自环境变量，Connector 还接受命令行参数。完整列表见
[配置文档](docs/configuration.md)；大多数部署最先关注：

| 变量 | 默认值 | 用途 |
| --- | --- | --- |
| `WAYSTATION_PUBLIC_URL` | `http://127.0.0.1:8080` | 浏览器可见的 origin；影响 Cookie、资源、邮件链接与 OAuth 回调 |
| `WAYSTATION_SECRET` | — | 必填，至少 32 位随机密钥 |
| `WAYSTATION_DB_URL` | — | PostgreSQL DSN（必填） |
| `WAYSTATION_REDIS_URL` | 空 | 可选 Redis DSN；仅用于 presence 与限流 |
| `WAYSTATION_SMTP_URL` | 空 | 可选邮件投递，支持 `smtp://`（STARTTLS）或 `smtps://`（隐式 TLS） |
| `WAYSTATION_REGISTRATION_MODE` | `open` | `open` 允许公开注册，`invite` 仅接受 Server 签发的注册码 |

## 环境要求与状态

**Agents Waystation 0.1.2 是预览版。** 接口与数据结构可能变化。Server、Web
客户端以及 Linux/macOS Connector 是受支持的路径。

| 范围 | 状态 |
| --- | --- |
| Server + Web 客户端 | 可用。PostgreSQL 必需，Redis 可选。 |
| Linux / macOS Connector | 可用，含 systemd 用户级 unit 与 LaunchAgent 安装器。 |
| Windows Connector | 预览。通过当前用户登录启动项运行；尚未实现原生 Windows 服务。 |
| 桌面应用 | Windows/macOS 预览。安装包**未签名**。 |
| Android 应用 | CI 产出的 arm64 预览 APK 使用**调试签名**；仅作查看器/控制器。 |
| 托管实例 | [aw.wkcaeser.top](https://aw.wkcaeser.top) ——尽力而为的预览服务，开放注册；用于试用，私有场景请自托管。 |
| iOS | 不支持。 |
| 横向扩展 | 单 Server 实例；不支持多副本部署。 |
| 语言 | UI 目前为简体中文；文档为英文。 |

## 文档

- [快速开始](docs/getting-started.md) — Docker、首个用户、Connector 与客户端。
- [配置](docs/configuration.md) — Server 环境变量与 Connector 参数。
- [架构](docs/architecture.md) — 组件、协议与数据模型。
- [API](docs/api.md) — REST 接口与 WTP v2 概览。
- [运维](docs/operations.md) — 备份、升级、反向代理与 systemd。
- [安全](docs/security.md) — 信任模型与加固。
- [主机监控](docs/monitoring.md) — 资源指标、进程与 Docker。
- [文件与附件](docs/files.md) — 主机文件下载与会话文件。
- [持久化发送队列](docs/queue.md) — 排队追问与派发。
- [桌面端](docs/desktop.md) — Windows/macOS 应用、sidecar 与签名状态。
- [Android](docs/android.md) — APK 构建、Connect 页面与限制。
- [开发](docs/development.md) — 构建、测试与仓库结构。
- [0.1.2 发布说明](docs/releases/v0.1.2.md) — 本次发布的变更。
- [变更日志](CHANGELOG.md) — 每个版本的变更。

## 参与贡献

提交 PR 前请先阅读 [CONTRIBUTING.md](CONTRIBUTING.md) 与
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)。安全问题请通过
[SECURITY.md](SECURITY.md) 报告，不要公开发 issue。

- 推送前运行 `make check`：仓库检查、Go 测试与 vet、TypeScript 类型检查和客户端测试。
- 使用 [Conventional Commits](https://www.conventionalcommits.org/)（`feat:`、
  `fix:`、`docs:`、`refactor:`）。
- PR 保持聚焦；一个 PR 只处理一件事，更容易评审和回滚。
- 在 PR 描述中写清**验证了什么、没有验证什么**；无法测试的真实 Harness 和平台
  同样是有用信息。
- 使用 [PR 模板](.github/pull_request_template.md)；DCO 签署（`git commit -s`）
  欢迎但不强制。

## 许可证

MIT，见 [LICENSE](LICENSE)。第三方声明见
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。

## 项目状态与路线图

这是早期公开版本，不承诺具体时间表。近期工作包括：

- 签名桌面安装包，以及可重复的 Android 预览发布；
- Connector 的 Windows 服务封装；
- 外壳的更多设备与平台测试；
- 覆盖更多 Harness，并更清晰地报告能力；
- 升级、存储与多用户部署的运维打磨。

路线图跟随真实使用情况。如果你的环境缺少某项能力，请带上工作流开 issue。

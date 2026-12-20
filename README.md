# Agents Waystation（驿站）

**让编码 Agent 运行在拥有你代码的机器上，并可从任意设备查看、审批和转向。**

[![CI](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml/badge.svg)](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml)
[![Release: v0.1.1](https://img.shields.io/badge/release-v0.1.1-blue.svg)](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[简体中文](README.md) | [English](README.en.md)

**版本：** `0.1.1` preview（协议 v2） · **下载：** [Windows 安装包](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.1/waystation-0.1.1-x64-windows-setup.exe) ·
[Android APK](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.1/waystation-0.1.1-arm64-android.apk) ·
[Server / Connector 与校验和](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1)。客户端安装包默认连接托管实例。

![Agents Waystation 会话界面](docs/images/web-session.png)

*Web 客户端：实时工具调用、文件预览、模型选择，原生 Codex 会话仍留在工作机上。*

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
- **每个原生会话存储只有一个 Harness。** Claude Code、Codex 与 DSH 的原生会话
  文件是唯一事实源；CLI、ACP 与 Web 只是绑定到同一个 Harness 的执行驱动。Harness
  能力取所有可用驱动的并集，命令按能力/会话状态路由，并在确认未送达时安全降级；
  只有没有原生文件存储的 ACP Agent 才单独显示为 ACP Harness。
- **从任意位置访问。** 一个账号、一份会话列表、一套审批流程，覆盖所有已配对
  机器和你登录的每台设备。

## 功能

- **一个账号，所有机器。** 按需配对多台主机（Host），在一个列表中看到所有
  Harness 产生的会话。
- **会话搜索与审计日志。** 会话列表由服务端按标题、工作目录、原生会话 ID 以及
  Harness/主机元数据搜索并分页（不搜索对话正文，归档会话不出现）；用户操作会写入
  按用户限定的审计日志，尚无自动清理任务。
- **跨主机工作区。** 会话按规范化后的工作目录聚合：同一目录由不同 Harness 上报
  仍归入同一工作区；工作区标题标明主机名，多台主机共享同一路径时列出全部主机，
  避免同名目录混淆。
- **带工具调用的实时对话。** 流式显示 Agent 输出、推理和工具调用；向上滚动时，
  更早的历史从原生会话加载。DSH 0.3 的历史、待发送附件、实时状态与工具结果由
  客户端适配层接入。
- **审批与中断。** 在任意设备上回答权限请求、停止正在运行的轮次。审批能力取决于
  Harness：Codex 与 Claude Code 提供审批流程；DSH 在启用 DSH Web 远端事件桥接时
  也能回答问题与审批请求。
- **排队追问与转向。** 轮次运行中仍可继续输入。所有 Harness 都能通过 Server
  排队；Codex 与 DSH 还支持在轮次内转向。转向入口按会话能力显示，Stop/cancel
  始终可用于运行中的会话；失败队列行显示原因与 Retry。
- **模型与权限选择。** Codex 模型目录由 Connector 从所选主机上的 Codex CLI 获取，
  使用该主机的模型配置和各模型支持的推理强度。模型选择器按提供方分组（如有），
  支持搜索，手机上使用底部面板。在对话中可直接切换 Harness 支持的模型和权限模式。
- **文件、预览与下载。** 在提示词中添加图片和文件。点击 Markdown 中的文件链接
  （包括 DSH 0.3 的 `fileMention`/`fileLink` 与 `dsh-resource://file/...`）会打开
  AW 自有预览面板：通过受认证的 `/api/file` 读取文本或图片，相对路径按当前会话
  工作目录解析，支持行号定位与 **Download**，移动端自适应宽度。主机文件下载仍由
  `/api/file` 经 Connector 流式转发；Android 使用系统“另存为”选择器。访问范围受
  Connector 的工作区根目录限制。
- **外链打开方式。** 外部 http(s) 链接交给系统浏览器：**Web 端**在新浏览器
  标签/窗口打开；**桌面端与 Android 端**的远程客户端调用 Tauri opener 插件的
  `open_url` 命令，远程能力只为该插件授予 `http://`/`https://` URL 的打开权限。
  `index.html` 拦截外链点击与 `window.open` 做对应分流；同源链接留在应用内。
  外壳的顶层导航守卫还会检查已提交的页面加载，把不允许的页面替换为本地连接页；
  平台 WebView 不会在提交前暴露每个重定向（例如 POST 307/308），因此被拒绝的请求
  可能已经开始或短暂提交后才被替换，守卫属于纵深防御，安全边界仍是远程能力 ACL。
- **主机监控。** CPU、内存、负载、磁盘、网络，以及 NVIDIA GPU、昇腾 NPU 与 DCU
  加速器；还可按需查看进程和只读的 Docker 信息。
- **适配不同规模的身份体系。** 邮箱/密码和 Google 登录，开放或邀请制注册，
  以及活跃用户数上限。Android 的 Google 登录通过系统浏览器完成，并以 PKCE
  deep link（`waystation://oauth/callback`）返回应用。访问令牌与实时票据绑定设备，
  设备撤销即失效；票据为一次性 60 秒握手凭据，到期只在 WebSocket 认证消费时检查，
  不会关闭已建立的连接。签发票据会校验或创建传入的查看器设备（拒绝他人或已撤销设备）。
  Web 客户端区分确认的认证拒绝与临时网络/5xx 失败，后者保持会话并退避重试。
- **Web 推送。** 可选的浏览器推送，在需要你处理时通知已订阅设备；可在账号设置中
  启用或停用。
- **Web、桌面与 Android 客户端。** Server 同源提供 React Web 客户端；Windows/macOS
  桌面壳内置 Connector sidecar；Android 是查看器/控制器，不含 sidecar，加载服务端
  Web 客户端。
- **DeepSeek Harness Web 0.3.0-rc.3 前端集成。** Web 客户端内嵌 vendored DSH Web
  `0.3.0-rc.3`（28 个浏览器包 + 单个 Vite shell），并保留 AW 自有会话传输、
  模型/Harness 选择器与品牌槽位。`scripts/vendor-dsh.mjs` 可重复镜像并自动应用
  `src/apps/client/vendor/dsh/patches/` 下的补丁，并写入
  `vendor/dsh/INTEGRITY.json` 完整性清单；每次构建都会离线校验该清单，首屏 gzip
  超过 2 MB 时生产构建默认失败（需显式 `--allow-budget-overrun`）；
  `scripts/aw-boot-audit.mjs` 检查构建后客户端的启动入口与挂载。

| Harness | 审批 | 轮次内转向 | 队列 |
| --- | --- | --- | --- |
| Codex CLI | 支持 | 支持 | 支持 |
| Claude Code | 支持 | — | 支持 |
| DeepSeek Harness（DSH） | 支持（需 DSH Web 桥接） | 支持 | 支持 |
| 独立 ACP Agent（无原生文件 Harness） | Agent 声明权限请求时支持 | — | 支持 |

> 配置在 `--acp-config` 中且名称对应原生家族的 ACP 驱动（例如 Claude Code ACP）
> 会被合并进 Claude Code / Codex / DeepSeek Harness 的同一个 Harness 和能力并集，
> 不单独作为第二个入口显示；上表里的“ACP”特指没有原生文件存储的独立 ACP Agent。

## 客户端

Web 客户端始终由你自己的 Server 同源提供，因此所有 URL 天然同源。它内嵌
vendored DeepSeek Harness Web `0.3.0-rc.3`（28 个浏览器包 + 单个 Vite shell），
并叠加 Waystation 的会话、主机、账号与选择器界面。Windows/macOS 桌面壳内置
Connector sidecar；Android 壳不包含 sidecar，登录后加载服务端提供的同一个 Web
客户端。

> **升级说明。** Web 客户端由 Server 同源提供，更新 Server 后刷新页面或重开应用即可，
> 无需重装客户端。Android 壳没有 Connector，加载服务端 Web 客户端，不需要为服务端
> 更新重装 APK；桌面安装包内置 Connector，只有内置 Connector 或壳代码更新时才需要
> 重新安装桌面安装包。远程外链需要安装包含该远程能力和 opener 插件的当前壳安装包。

Web 客户端还提供账号设置中的浏览器推送开关、活动会话与 `/s/<id>` 地址同步、
会话搜索、键盘可操作的对话框与文件/主机行，并在遇到致命认证或协议错误时停止
重连、必要时跳转登录。短暂隐藏页面不会重置健康连接，隐藏 60 秒以上才会强制重连，
bfcache 恢复单独处理；`online` 事件只在离线时唤醒连接；待处理的深链只由侧边栏容器中会话/工作区控件上
的真实用户手势取代。认证探测与刷新各限时 8 秒，恢复校验（`ensureAuth` + `me`）限时 8 秒，
连接准备单次限时 20 秒；恢复重连失败或套接字连接超时会关闭旧套接字并退避；失败的初始连接
按 1–30 秒退避重试；每个 401 周期只发一次刷新 POST 并复用结果 1 秒；并发连接加入临时恢复时
返回可重试的 `reconnect_pending`（除非显式重试，用户主动新建会话会重试）；路由手势只认侧边栏容器内的
会话/工作区控件，隐藏标签页中首次打开的页面会记录隐藏时间戳。启动认证 15 秒、脚本加载 20 秒超时后显示
重试面板；连接页自动恢复 12 秒未完成时回到凭据表单。桌面端更改服务器会停止内置 Connector；自动启动要求内容
WebView 位于已配置服务器，已存令牌只在外壳配对记录指明同一服务器时复用；更换
服务器后重新连接或重新配对需要显式操作；退出时持久化服务器要求已配置 URL，且拒绝登录/API/资源/本地页面，
每次 OAuth 回调（成功、无效或已取消）都会取代之前的回调/兑换和待处理导航；注册/Google/登录异步链在每次 await 后重新检查导航序号；原生 Google 登录在 remember_server/sign_in/令牌兑换之间保持单飞，浏览器回退仅用于当前尝试。

### 文件预览与下载

点击会话 Markdown 中的文件链接（DSH 0.3 的 `fileMention`/`fileLink` 按钮，或
`dsh-resource://file/...` 资源）会打开 AW 自有预览面板（AW 不包含 stock
document-preview 侧栏标签）。面板通过受认证的 `/api/file` 读取内容：文本与图片可
直接预览，相对路径按当前会话工作目录解析，支持定位到指定行号，并提供 **Download**；
窄屏与手机上面板宽度自适应。非文本/图片文件提示用 Download 保存。

主机文件下载仍通过 `/api/file` 经 Connector 分块流式转发，范围受 Connector 工作区
根目录限制；Android 使用系统“另存为”选择器选择保存位置并报告进度/完成状态。

### 外链打开方式

客户端对点击的 `a[href]` 与 `window.open` 做外链分流（见 `index.html`）：

- **Web 端：** 外部 http(s) 链接在新浏览器标签或窗口中打开。
- **桌面端与 Android 端：** 远程客户端调用 Tauri opener 插件的 `open_url` 命令，
  交给系统默认浏览器打开。远程能力只为该插件授予
  `http://`/`https://` URL 的打开权限；本地 Connect 页面仍使用 `open_external`
  应用命令。顶层导航守卫检查已提交的页面加载并替换不允许的页面，但平台 WebView
  可能先开始或短暂提交某些重定向（例如 POST 307/308），因此守卫是纵深防御，
  边界是远程能力 ACL。
- **同源链接：** 仍留在应用内；非 http(s) 链接不受该分流影响。

### Android 登录与下载

Android 的 Google 登录使用系统浏览器和 PKCE deep link
（`waystation://oauth/callback`）返回应用；下载使用系统“另存为”选择器。官方安装包
默认指向托管实例，Connect 页面（下图）可填写任意其他 Server 地址。

Android 构建默认禁用明文传输，平台策略只对 `localhost`/`127.0.0.1` 服务器和
应用内置页面的本地资源源站 `tauri.localhost` 允许 `http://`；
连接页只接受 `localhost`/`127.0.0.1` 的 `http://`（不含 `::1` 等其他环回写法），
未写协议的局域网主机默认补全为 `https://`。
原先通过局域网 `http://` 部署的实例需要改用 TLS 或隧道，本地开发可使用
`http://127.0.0.1:8080`（指手机/模拟器自身）或 HTTPS 隧道。

![Web 客户端：新建会话](docs/images/web-overview.png)

*桌面浏览器体验：左侧是主机与工作区，中间是输入框和 Harness 选择器。*

![手机上的 Web 会话](docs/images/web-mobile-session.png)

*同一会话在手机上的布局；窄屏自适应，无需单独的移动应用。*

![首次连接页面](docs/images/connect-desktop.png)

*桌面壳与 Android 壳渲染的首次启动 Connect 页面。官方安装包已预填托管实例地址；
也可填写其他 Server 地址；桌面与 Android 共用同一个连接页，仅
`localhost`/`127.0.0.1` 可使用 `http://`（不含 `::1`），局域网和公网地址必须使用 HTTPS。*

> **预览版打包说明。** 桌面安装包未签名，CI 产出的 Android APK 使用仓库共享的
> 预览签名密钥（debug keystore）签名，仅用于预览/测试。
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
（`pnpm --filter @waystation/client build`）。Web 客户端内嵌的 DSH Web
`0.3.0-rc.3` 源码位于 `src/apps/client/vendor/dsh`；用
`node scripts/vendor-dsh.mjs` 可重复镜像并自动应用补丁，构建后可用
`node scripts/aw-boot-audit.mjs` 做启动审计。详见 [开发](docs/development.md)。

## 实现概览

- **Server**（`src/services/server`）是 Go 控制面：REST API、WTP v2 实时协议、
  账号与配对、会话事件镜像和附件。PostgreSQL 是持久事实源，Redis 可选。
- **Connector**（`src/services/connector`）安装在各工作机上，扫描 Codex、Claude
  Code、DSH 与 ACP 的原生会话并按需执行命令；它主动出站连接 Server，不开放
  入站端口。DSH 在可用时通过 DSH Web 桥接获取模型目录、实时流、审批/问题与转向：
  `turn/start`/`turn/end` 成为显式轮次边界，失败轮次保留错误原因（例如
  `429 RATE_LIMIT`），无人类用户消息的合成/续接轮次独立成轮；Server 检测已结束
  轮次在 `turn/end` 之后仍有事件时自动从原生会话 re-materialize 窗口，Connector
  重建 DSH 缓存时保留新 ordinal、只沿用旧 revision。
- **Web 客户端**（`src/apps/client`）是 React/TypeScript 界面，由 Server 在根
  路径提供；桌面与 Android 壳复用同一客户端。`aw.services` 适配 DSH 0.3 会话
  契约：历史加载与延迟 `consumeOlder`、retain facets 与连接计数、pending
  submissions 附件结构、`remote.$stream`/`sessionStatus`、`toolResults`、会话事件，
  以及 Cordis 4.2 session scope；AW 保留自有模型/Harness 选择器。`aw-services.client.ts`
  是精简入口，具体服务位于 `src/apps/client/src/aw-services/` 下的模块。vendored 源码由
  `node scripts/vendor-dsh.mjs` 镜像并自动应用
  `src/apps/client/vendor/dsh/patches/` 下的补丁；构建前离线校验
  `vendor/dsh/INTEGRITY.json`，首屏 gzip 预算 2 MB（生产构建超限即失败）；
  `scripts/aw-boot-audit.mjs` 检查启动入口、启动错误、已挂载槽位与根 UI 渲染。

完整的架构图、组件职责、协议与数据模型见 [架构](docs/architecture.md)；环境变量
与 Connector 参数见 [配置](docs/configuration.md)；实时接口见 [API](docs/api.md)。

## 环境要求与状态

**Agents Waystation 0.1.1 是预览版，使用协议 v2。** 接口与数据结构可能变化。
Server、Web 客户端以及 Linux/macOS Connector 是受支持的路径。

| 范围 | 状态 |
| --- | --- |
| Server + Web 客户端 | 可用。PostgreSQL 必需，Redis 可选。 |
| Linux / macOS Connector | 可用，含 systemd 用户级 unit 与 LaunchAgent 安装器。 |
| Windows Connector | 预览。通过当前用户登录启动项运行；尚未实现原生 Windows 服务。 |
| 桌面应用 | Windows/macOS 预览，内含 Connector sidecar。安装包**未签名**。 |
| Android 应用 | CI 产出的 arm64 预览 APK 使用仓库共享的**预览签名密钥**（debug keystore）；仅作查看器/控制器，无 sidecar，加载服务端 Web 客户端。 |
| 托管实例 | [aw.wkcaeser.top](https://aw.wkcaeser.top) ——尽力而为的预览服务，开放注册；用于试用，私有场景请自托管。 |
| iOS | 不支持。 |
| 横向扩展 | 单 Server 实例；不支持多副本部署。 |
| 语言 | 界面以简体中文为主，提供英文界面（覆盖仍在完善）；README 提供中英文，详细文档为英文。 |

## 文档

完整文档索引见[简体中文](docs/README.zh-CN.md)或 [English](docs/README.md)。常用入口按用途分组：

**开始使用**

- [快速开始](docs/getting-started.md) — Docker、首个用户、Connector 与客户端。
- [0.1.1 发布说明](docs/releases/v0.1.1.md) — 当前版本的完整行为与升级说明。

**部署与运维**

- [配置](docs/configuration.md) — Server 环境变量与 Connector 参数。
- [运维](docs/operations.md) — 备份、升级、反向代理与 systemd。
- [安全](docs/security.md) — 信任模型与加固。
- [主机监控](docs/monitoring.md) — 资源指标、进程与 Docker。
- [文件与附件](docs/files.md) — 主机文件预览与下载、会话文件与 Android 保存行为。
- [持久化发送队列](docs/queue.md) — 排队追问与派发。

**参考与开发**

- [架构](docs/architecture.md) — 组件、协议与数据模型。
- [API](docs/api.md) — REST 接口与 WTP v2 概览。
- [桌面端](docs/desktop.md) — Windows/macOS 应用、sidecar 与签名状态。
- [Android](docs/android.md) — APK 构建、Connect 页面与限制。
- [开发](docs/development.md) — 构建、测试、版本策略与 DSH Web vendoring。
- [DSH Web 镜像说明](src/apps/client/vendor/dsh/README.md) — vendor 目录、补丁策略与重新镜像步骤。

## 参与贡献

提交 PR 前请先阅读 [CONTRIBUTING.md](CONTRIBUTING.md) 与
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)。安全问题请通过
[SECURITY.md](SECURITY.md) 报告，不要公开发 issue。

- 推送前运行 `make check`：仓库检查、第三方依赖完整性、首屏体积预算门禁、版本与
  协议检查、Go 测试与 vet，以及 TypeScript 类型检查和客户端单元测试。`make test-race`
  运行 Go 竞态测试；完整 `e2e/v2` 套件需要隔离栈，可通过手动触发的 `e2e.yml`
  工作流（自托管 `waystation-e2e` 运行器）或本地运行；公共 CI 还会运行桌面和手机
  启动审计与第三方依赖重放。`scripts/e2e-stack.sh` 默认启用 mock steering 与 15 秒
  慢轮次，非默认开发数据库容器名可设置 `E2E_DB_CONTAINER`。命令与隔离栈说明见
  [开发](docs/development.md)。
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

这是早期公开预览，不承诺具体时间表。近期工作包括：

- 签名桌面安装包，以及正式签名的 Android 发布；
- Connector 的 Windows 服务封装；
- 外壳的更多设备与平台测试；
- 覆盖更多 Harness，并更清晰地报告能力；
- 升级、存储与多用户部署的运维打磨。

路线图跟随真实使用情况。如果你的环境缺少某项能力，请带上工作流开 issue。

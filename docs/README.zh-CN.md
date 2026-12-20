# Agents Waystation 文档

[English](README.md) | 简体中文

Agents Waystation 是面向编程智能体的自托管控制平面。Go Server 将账号、会话和对话历史存入
PostgreSQL；你拥有的每台受控机器上都有一个 Connector 进程来运行 Codex CLI、Claude Code、
DeepSeek Harness（DSH）或 ACP 智能体；Web 客户端由 Server 从同源根路径提供，也可以使用可选的
桌面端和 Android 外壳。

**状态：0.1.1 预览版，协议 v2。** 接口和部署细节仍可能变化。如果文档与实现不符，以源码为准。

[0.1.1 发布说明](releases/v0.1.1.md)介绍了当前版本；[变更日志](CHANGELOG.zh-CN.md)记录已发布和未发布的变更。
仓库根目录的[中文版 README](../README.md)和[英文版 README](../README.en.md)是简明的快速入门指南。
本目录提供更详细的参考文档，下面按任务分类。

<a name="what-the-preview-currently-implements"></a>

## 当前预览版已实现的功能

- **客户端与分发。** Server 从同源根路径提供 Web 客户端。Windows/macOS 桌面外壳随包提供
  Connector 伴随进程；Android 外壳不带 Connector，直接加载 Server 的 Web 客户端。官方安装包默认连接
  托管实例 <https://aw.wkcaeser.top>；也可在连接页面改用其他实例。Android 上的 Google 登录通过使用
  PKCE 的深度链接（`waystation://oauth/callback`）返回应用，下载文件时则使用系统的「另存为」选择器。
  Android 过早到达的 OAuth 回调以待投递 10 分钟有效期持久化，保留最多 8 个、有效期 24 小时的
  已消费 SHA-256 指纹集合，使用每次交接投递令牌及独立的 2 秒看门狗和 1.5 秒探测回退；
  只匹配 `http://tauri.localhost/connect.html`（80 端口）或 `tauri://localhost/connect.html`，
  并只在页面确认 `ok`/`reload` 后清除；每次 OAuth 回调（成功、无效或已取消）都会取代之前的回调/兑换和待处理导航，
  注册/Google/登录异步链在每次 await 后重新检查导航序号，原生 Google 登录在 `remember_server`、`sign_in` 和令牌兑换之间
  保持单飞，浏览器回退仅用于当前尝试。
- **安全与审计。** 设备被撤销后其访问令牌立即失效；v2 实时套接字绑定到访问令牌或票据声明的设备
  （凭据设备是权威来源，不同的客户端设备 ID 会被忽略；已声明但不存在的设备会被拒绝；票据是单次使用的 60 秒握手凭据，
  到期只在 WebSocket 认证消费时检查，不会关闭已建立的套接字；签发票据会校验或创建传入的查看器设备，或推导访问令牌设备；空闲套接字按 `min(30s, 访问令牌到期时间)` 重新校验，
  临时存储错误会保持连接打开）。门户登录/注册表单与 API 共用限流；Connector WebSocket
  只接受 Authorization Bearer 令牌；推送端点必须是白名单推送服务主机上的 https 地址。Server 尽力记录按用户限定的审计事件
  （按 `WAYSTATION_AUDIT_RETENTION` 清理，没有管理员全局视图，登录失败行不可通过 API 查看）。桌面内容 WebView 带导航限制，其远程 Tauri 能力
  仅授予限定范围的 `opener:allow-open-url` 以及 Tauri 注入的 Notification 垫片所需的通知权限检查/请求/通知命令；
  已提交的不允许导航会被替换为本地连接页，但请求可能在替换前已开始或短暂提交（wry 不会暴露每个重定向，尤其是 POST 307/308），
  因此守卫属于纵深防御，安全边界是 ACL。Android 除 `localhost`/`127.0.0.1`（不含 `::1`）和应用本地 `tauri.localhost` 资源源站外禁用明文传输。
- **Web 客户端。** 在 `src/apps/client/vendor/dsh` 嵌入随项目维护的 DeepSeek Harness Web
  `0.3.0-rc.3`（28 个浏览器包和一个 Vite 外壳）。`scripts/vendor-dsh.mjs` 重新镜像该源码树、应用已记录的补丁并写入
  `vendor/dsh/INTEGRITY.json`；每次构建都会离线校验该清单，生产构建首屏 gzip 超过 2 MB 时默认失败
  （需传入 `--allow-budget-overrun`）。`scripts/aw-boot-audit.mjs` 检查构建产物的启动入口和挂载项。
  入口模块 `aw-services.client.ts` 组合 `src/apps/client/src/aw-services/` 下的职责模块，插槽注册优先使用原版生命周期，
  带有限看门狗、卸载清理，并单独报告延迟注册失败。客户端在账号对话框中提供浏览器推送设置、基于 REST 的会话搜索、带别名规范化的 `/s/<id>`
  URL 同步和键盘可操作的对话框和行；只有确认拒绝才按终态认证错误处理，临时的刷新/探测失败会保持“未验证”（`auth_unverified`）并重试，
  认证探测和刷新各 8 秒超时；认证恢复校验（`ensureAuth` + `me`）有一个 8 秒总期限；连接准备只有一个 20 秒总期限，
  失败的初始连接按 1–30 秒退避重试；恢复重连失败或套接字连接超时会关闭旧套接字并布防临时退避；每个 401 周期只发一次刷新 POST 并复用结果 1 秒；
  并发连接加入临时恢复时返回可重试的 `reconnect_pending`（除非显式重试，用户主动新建会话会传入 `retryNow`）。启动认证/脚本加载分别在 15/20 秒超时后显示重试面板。
  `aw.services` 负责套接字唤醒，`aw-v2-sessions` 只刷新 REST 目录：短暂隐藏不会重置健康连接，隐藏至少 60 秒才可能强制替换连接，
  `online` 只在离线时唤醒，bfcache 的 `pageshow` 恢复会强制唤醒；在隐藏标签页中首次打开的页面会记录隐藏时间戳。
  路由同步只把 2 秒意图窗口内发生在侧边栏容器中会话/工作区控件上的手势当作选择意图；
  `fold` 会把流式 delta 消息重新归属到结算回合（仅在临时流式 ID 未结算时采用拆分的 `part0`，为 `part1` 创建独立分段，
  并丢弃被清空的隐式脚手架回合）；待处理深链只由该用户手势取代（用户新建草稿会清理 `/s/<id>`）。
  AW 适配 DSH 0.3 会话接口约定（历史加载和延迟调用 `consumeOlder`、retain facets、待提交消息的附件、
  `remote.$stream`/`sessionStatus`、`toolResults`、会话事件和 Cordis 4.2 会话作用域），并保留自己的可搜索模型选择器。
  模型按提供商分组，手机上使用底部面板。Codex 的可选模型来自所选主机的本地 CLI。AW 通过默认插槽为侧边栏和
  新会话欢迎区加入 AW 品牌元素；聊天界面通过带保护条件的构建覆盖在推理期间显示 AW 图标，同时保留默认的状态和计时器。
  参见[功能清单](DSH_WEB_FEATURES.zh-CN.md)。
- **文件和链接。** Markdown 中的文件链接（`fileMention`/`fileLink` 按钮和 `dsh-resource://file/...` 资源）
  在由 `/api/file` 提供数据的 AW 预览面板中打开：支持文本和图片，按会话工作目录解析相对路径，支持定位行号及下载，
  面板宽度适配移动端。主机文件通过 `/api/file` 和 Connector 流式下载；Android 使用「另存为」选择器。
  外部 HTTP(S) 链接在 Web 客户端的浏览器新标签页或窗口打开。在桌面端和 Android 上，由 Tauri 的 opener 插件
  通过 `open_url` 命令交给系统默认浏览器（远程能力只授予限定范围的 `opener:allow-open-url` 仅限 `http://`/`https://`，
  以及注入的 Notification 垫片所需的权限检查/通知命令）。两种外壳都把顶层导航限制在已配置/授权的服务器源站和本地页面，
  并把已提交的不允许页面替换为本地连接页；wry 可能在替换前已开始或短暂提交某些重定向（尤其是 POST 307/308），
  因此守卫属于纵深防御。Android 对所有服务器要求 HTTPS，仅 `localhost`/`127.0.0.1`（不含 `::1` 等其他环回写法）可在本地测试时使用 `http://`。
- **DSH 桥接。** `turn/start` 和 `turn/end` 显式标记回合边界；失败的回合保留错误信息（例如 `429 RATE_LIMIT`），
  没有真人用户消息的合成或续接回合单独开启一个新回合。已关闭的回合如果在 `turn/end` 后仍收到事件，Server 会重建该事件窗口；
  Connector 重建 DSH 缓存时沿用原有修订号，同时保留新分配的条目顺序号。
- **构建与检查。** `make check` 覆盖仓库检查、随项目分发的 DSH 完整性清单、2 MB 首屏体积预算门禁、
  版本与协议漂移、Go 测试/vet 和 TypeScript 测试；`make test-race` 运行 Go 竞态测试。公共 CI 还会运行
  竞态、启动审计和第三方依赖重放任务，完整的 Playwright 套件则在自托管 `waystation-e2e` 运行器上手动触发。
  参见[开发](development.md)。

<a name="start-here"></a>

## 从这里开始

| 我想…… | 参阅 |
| --- | --- |
| 不安装任何软件，先体验产品 | [托管实例](https://aw.wkcaeser.top)（尽力维护的预览服务），然后阅读[快速入门](getting-started.md) |
| 用几分钟安装并运行 Server | [快速入门](getting-started.md) |
| 配对一台机器并在上面运行智能体 | [快速入门](getting-started.md) |
| 构建或使用桌面应用 | [桌面应用](desktop.md) |
| 构建或使用 Android 应用 | [Android 应用](android.md) |
| 查找下载地址和升级指引 | [0.1.1 发布说明](releases/v0.1.1.md) |

<a name="run-and-operate"></a>

## 部署与运维

| 我想…… | 参阅 |
| --- | --- |
| 查找 Server 环境变量或 Connector 命令行参数 | [配置](configuration.md) |
| 部署到生产环境，执行备份、升级或配置反向代理 | [运维](operations.md) |
| 了解安全模型或加固部署 | [安全](security.md) |
| 了解消息排队发送和引导 | [持久化发送队列](queue.md) |
| 监控主机 CPU、内存、进程和 Docker | [主机监控](monitoring.md) |
| 预览或下载已连接主机上的文件 | [主机文件](files.md) |

<a name="understand-and-extend"></a>

## 了解与扩展

| 我想…… | 参阅 |
| --- | --- |
| 了解项目当前的功能、组件、协议和存储 | [项目功能架构](architecture.zh-CN.md#当前功能一览) |
| 基于 REST 或实时协议开发集成 | [API](api.md) |
| 从源码构建、运行测试或贡献代码 | [开发](development.md) |
| 了解嵌入式 DSH Web 的架构、改动及客户端功能 | [嵌入式 DSH Web 功能清单](DSH_WEB_FEATURES.zh-CN.md) |
| 逐项验证 DSH Web 升级 | [DSH Web 升级检查清单](DSH_WEB_UPGRADE_CHECKLIST.zh-CN.md) |
| 重新镜像随项目维护的 DSH Web 客户端，或为其打补丁 | [随项目维护的 DSH Web 客户端](../src/apps/client/vendor/dsh/README.md) |
| 按时间查看已发布和未发布的变更 | [变更日志](CHANGELOG.zh-CN.md) |

<a name="deployment-shapes"></a>

## 部署方式

| 方式 | 适用场景 | 从这里开始 |
| --- | --- | --- |
| Docker Compose 快速部署 | 在一台机器上搭建首个实例、评估产品或供小团队使用 | [快速入门](getting-started.md) |
| 生产环境 Docker Compose 部署 | 长期运行的单主机部署，配有自己的 PostgreSQL/Redis、可选的栈内 Connector 和反向代理 | [运维](operations.md#production-docker-compose) |
| 原生二进制文件 + systemd | 已有服务管理体系或有运维经验的操作者 | [运维](operations.md#native-systemd) |

每种方式都只运行**一个 Server 实例**，连接一个 PostgreSQL 数据库。没有集群模式，参见[运维](operations.md#single-instance)。

<a name="scope-and-expectations-for-this-preview"></a>

## 本预览版的范围和限制

- 自托管、单租户：信任部署操作者，产品中没有管理员角色。仅限操作者执行的操作通过环境变量和 Server CLI 命令完成。
- Web 客户端优先支持简体中文（zh-CN），也提供英文界面。项目架构、客户端功能清单、
  升级检查清单和变更日志均维护中英文版本。
- 桌面安装包未签名。CI 生成的 Android APK 用仓库共享的预览（调试）密钥库签名；仅供预览和测试，不是用生产密钥签名的发布包。
  没有 iOS 构建。
- Server 从自身源站提供 Web 客户端，因此更新 Server 或 Web 不必重装客户端。桌面包附带 Connector 伴随进程，
  仅在该进程或原生外壳变更时才需要重新安装；Android 外壳不带伴随进程，直接加载 Server 的 Web 客户端。
- 浏览器客户端使用随项目分发的 DSH Web `0.3.0-rc.3` 源码树，不读取本机安装的 DSH。
  重新构建或镜像客户端的方法见[开发](development.md)。
- 附件仅使用本地磁盘存储；尚未实现对象存储。
- 每个部署只运行一个 Server 进程；实时状态、应用交接码和推送发送均在进程内处理。
- 审计日志存储在 PostgreSQL 中并随数据库备份；尚无导出任务，超过 `WAYSTATION_AUDIT_RETENTION` 的行会被清理，登录失败行不可通过 API 查看，
  会话搜索只覆盖元数据而不搜索对话正文。

<a name="project-policies"></a>

## 项目政策

- 安全问题报告和受支持版本：[SECURITY.md](../SECURITY.md)。
- 贡献流程和行为准则：[CONTRIBUTING.md](../CONTRIBUTING.md)。
- 许可证：[MIT](../LICENSE)；第三方声明：[THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md)。

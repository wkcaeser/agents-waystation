# Agents Waystation 变更日志

[English](CHANGELOG.md)

本日志按时间记录仓库的功能变更及其原因。在**未发布**下添加带日期的条目，最新的放在最前；发布后，将这些条目归入对应的 AW 版本。同一次变更还需更新[当前项目功能架构](architecture.zh-CN.md#current-feature-map)中的对应条目或相关功能详情。各版本的下载和安装说明请查阅[发布说明](releases/v0.1.1.md)。

<a name="unreleased"></a>

## 未发布

### 2026-12-20

一次控制面加固重构收紧了投递真实性、并发、认证和客户端可靠性，未改变 WTP v2 线协议格式。

- **实时投递与顺序。** 浏览器订阅在发送初始快照或重放期间，将实时广播缓冲到有界待发队列（256 帧或 2 MiB），
  随后原子激活，并在快照/运行状态/队列帧之后按顺序刷新缓冲帧；溢出时关闭连接，让客户端重连并重新同步，
  而不是静默漏事件。事件帧按字节预算拆分。会话日志写入方改用带引用计数的按会话写锁注册表，不再共用固定条带表；
  写锁跨提交和广播持有，窗口读取在单个可重复读事务内完成。重置和删除使用同一把锁，修复了接收工作线程空闲退出的竞态，
  服务端状态事件也与接收事件保持顺序。嘈杂的 fetch 日志降为 debug。
- **真实的命令投递。** Connector 写入方无法接收帧时会报告失败，因此命令不会被误标为已派发，队列行会退回排队状态
  而不是消失。命令结果只按上报 Connector 的主机和用户生效；主机文件 stat 等待者总会清理；订阅失败会释放 priming。
- **边界迁移安全。** Connector 更换事件身份方案重放时，新 ID 的开始事件可能与既有行冲突，
  而结束边界又因尾部新增原生条目移到了新的顺序号。Server 现在会丢弃属于被拒绝回合/步骤开始的事件，
  并拒绝缺少对应开始边界的孤立 `step/end`/`turn/end`；客户端折叠会忽略孤立终止事件而不是合成空回合；
  包含孤立结束边界的窗口会被视为损坏并从原生会话重新物化。
- **认证、限流与传输加固。** 门户登录和注册表单提交现在与 API 共用按 IP 的限流作用域；Connector WebSocket 只接受
  `Authorization: Bearer`（移除了旧的 `?token=` 查询方式）；访问 JWT 所声明的设备一旦撤销，REST 和 WebSocket 路径都会拒绝。
  Redis 限流调用 200 ms 超时，失败后打开 5 秒熔断并回退到有界内存限流器。静态响应发送
  `X-Content-Type-Options: nosniff`、`Referrer-Policy`，以及不限制脚本的非脚本 CSP（`frame-ancestors 'none'`、
  `object-src 'none'`；`base-uri 'self'` 让客户端的 `<base href="/">` 在 `/s/<id>` 深链刷新时仍从源站根路径解析
  `plugins/` 和 `shell/`，门户和 Google 页面继续使用 `base-uri 'none'`）。推送订阅校验端点为白名单推送服务主机上的 https 地址（可用
  `WAYSTATION_PUSH_ALLOWED_ENDPOINT_HOSTS` 追加）。队列深度指标改为一个无标签 gauge，不再按会话产生序列。
- **迁移。** `Migrate` 现在持有 PostgreSQL advisory lock，在 `schema_migrations` 中为每个已应用迁移记录 SHA-256 校验和，
  为旧记录回填校验和，并在已应用迁移的校验和与内嵌文件不一致时拒绝启动。迁移脚本由能识别 PostgreSQL 引号字符串/标识符、
  注释和美元引用体的拆分器拆分。
- **会话 API。** `GET /api/v1/sessions` 支持 `query`（别名 `q`）、`limit`（默认 100，最大 200）和不透明 `cursor`，
  以 keyset 分页返回 `{sessions, nextCursor?}`，搜索范围包括标题、工作目录、原生会话 ID 以及 Harness/主机元数据。
  归档会话和禁用的 Harness 仍被排除；不搜索对话记录正文。
- **审计日志。** 迁移 `025_audit_events.sql` 新增 `audit_events` 表，Server 为认证、配对、主机、队列、资源、文件下载、
  推送、会话归档和 WebSocket 命令等操作尽力写入审计行。`GET /api/v1/audit` 仅列出当前用户的事件，可按精确 action 过滤，
  按时间倒序并用游标分页。尚无保留清理任务；登录失败行没有用户 ID，不会通过按用户限定的 API 暴露。
- **Connector 的 DSH 与投递正确性。** 通过 DSH Web 发送提示词前会持久化其所有权；当 DSH Web 暂时不可用时，
  已归 Web 所有的会话会失败关闭，不再回退到无界面 CLI 或 Desktop Bridge。Desktop Bridge 2.x 的 `interruptSession` RPC
  携带平台会话 ID 和原生会话 ID，为桥接拥有的回合提供 Stop：成功会释放挂起的回合，失败则保留挂起回合和计时器并返回映射后的错误。
  已接受的桥接回合保持进行中，直到原生会话稳定或 30 分钟超时。非 UUID 的 DSH Web 请求 ID 确定性地映射为 UUIDv5，
  Bridge 优先使用稳定的客户端消息 ID；发件箱对可重试拒绝按有界指数退避重试，并保持同一会话内的顺序。
  子智能体进程继承过滤后的环境，移除所有 `WAYSTATION_*` 变量。
- **Claude Code 与 ACP 的稳定事件身份。** Claude 的用户回合锚定到对话记录条目 ID，助手和工具步骤锚定到原生 `message.id`；
  ACP 使用会话更新中可选的 `messageId`/`message_id`、工具的 `toolCallId` 以及按内容寻址的 raw 条目 ID。
  省略消息 ID 的智能体保留会话范围内的位置回退方案。源顺序号和数字回合/步骤索引保持不变。
  Server 会忽略 `(type, source_ordinal)` 已以不同 `event_id` 存在的原生重放事件，
  因此 Connector 更换事件 ID 方案时不会向既有保留窗口追加重复的边界或消息。
- **Connector 文件、生命周期和缓存。** 主机文件打开和 stat 通过 `os.OpenRoot` 约束，拒绝符号链接和路径穿越逃逸；
  批量 stat 只使用工作区根目录，因为其协议请求不带会话 ID（下载仍允许会话工作目录）。会话快照采用写时复制，
  发布锁按会话区分，`Close` 取消活动回合并停止 ACP、通知和受跟踪的后台工作；DSH 监视器识别 `session.vN.jsonl(.zstd)`，
  扫描错误不再伪造缺失会话，`doctor` 报告不支持的 DSH 版本，DSH 事件 ID 使用原生回合/条目身份。本地 SQLite 缓存每小时清理，
  `status.json`（0600）记录连接、扫描、监视器和发件箱健康状态，`doctor` 检查 DSH Web/Bridge/ACP/watcher/outbox，
  可选的 `--notice-max-wait` / `WAYSTATION_NOTICE_MAX_WAIT` 为无 TTL 的审批/提问通知设置上限。能力路由在
  Claude/Codex/DSH 回退到 ACP 时保留原生能力集合。清理已发布会话事件可能导致后续重放，Server 会按事件 ID 去重。
- **Web 客户端。** `aw-services.client.ts` 拆分为精简入口和 `src/apps/client/src/aw-services/` 下的职责模块；
  插槽注册使用原版 `slots.inject` 生命周期，并带有有界看门狗和卸载清理，不再使用长时间重试定时器。
  浏览器推送开关现可从账号设置对话框进入；活动会话与 `/s/<id>` 同步（`pushState`/`replaceState`/`popstate`，
  包括别名规范化）；对话框支持焦点陷阱和 Escape 后恢复焦点；文件路径和主机行可用键盘操作；会话搜索使用新的 REST 搜索端点，
  带取消处理和短时页面缓存。致命的认证和协议错误会停止重连循环，单飞刷新处理一次 401 周期，终态未授权会跳转登录，
  协议不匹配视为终态；临时 1008 关闭仍会重连。流式渲染缓存折叠后的视图模型，把瞬时增量合并到 33 ms，
  用条目内容哈希替代整窗 JSON.stringify，并把默认保留的较早历史限制为 50,000 个事件
  （`UNLIMITED_EARLIER_EVENTS` 可取消上限）；服务层用户文案为中英双语，`?bootAudit=1` 会等待 `aw.services` 上下文。
- **原生外壳与 Android。** 桌面内容 WebView 限制顶层导航只能前往已配置/授权服务器源站或本地页面；远程 Tauri 能力缩减为
  限定范围的 `opener:allow-open-url` 授权以及 Tauri 注入的 Notification 垫片所需的通知权限检查/请求/通知命令
  （移除了 `core:default` 和 `notification:default` 其余部分）。Connector 自动启动/配对要求
  内容页源站等于已配置服务器，并使用外壳自有的 `connector-pairing.json`（0600）记录，确保已存令牌只用于签发它的服务器；
  更改服务器会停止 Connector，且需要显式重连或重新配对；设置和配对文件以 0600 写入。Android 通过生成的 `network_security_config` 默认拒绝明文传输，
  仅允许 `localhost`/`127.0.0.1` 服务器和应用本地 `tauri.localhost` 资源源站（内置页面）使用 `http://`，并设置 `usesCleartextTraffic=false`；连接页拒绝非环回 `http://`，
  局域网服务器必须使用 HTTPS，未写协议的局域网主机默认补全为 https。局域网 `http://` 部署必须迁移到 TLS 或隧道。
- **构建、第三方依赖完整性和 CI。** 生产客户端构建在首屏 gzip 超过 2 MB 时以非零状态退出，除非传入
  `--allow-budget-overrun`；`--dev` 只发出警告。随项目分发的 DSH 最终源码树记录在 `vendor/dsh/INTEGRITY.json`，
  每次构建前由 `scripts/check-vendor-integrity.mjs` 离线校验（并在 `make check-vendor` 中运行），
  `make check-vendor-replay` 则从 npm 重新镜像并在临时目录重放补丁。Makefile 新增 `test-race`、`check-vendor`、
  `check-vendor-replay` 和 `check-boot`；`make check` 包含第三方依赖完整性和体积预算测试。CI 新增竞态测试（PostgreSQL）、
  桌面/手机 Playwright 启动审计和第三方依赖重放任务；新增的 `e2e.yml` 仅在手动触发时于自托管 `waystation-e2e` 运行器上运行完整
  Playwright 套件。

## 0.1.1 预览版 — 2026-12-20 更新

### 2026-12-20

- 修复内嵌 DSH Web 客户端中正在推理的指示器，使其显示 Agents Waystation 标志，同时保留原版运行状态、计时器和等待行为。聊天组件负责单独渲染此标志，不经过侧边栏和欢迎区品牌插槽；如果上游的渲染位置发生变化，构建会失败，避免后续升级第三方依赖时悄悄恢复原版的鲸鱼标志。
- 新增持续维护的内嵌 DSH Web 改动与客户端功能清单、架构图和逐项升级检查清单。即使新版上游包可以成功构建和启动，也能逐项识别并验证 DSH 兼容性变更。项目架构、客户端功能清单、升级检查清单和变更日志均提供中文和英文版本。

<a name="011-preview--2026-12-19"></a>

## 0.1.1 预览版 — 2026-12-19

此仓库历史上记录的首个发布版本是 [`v0.1.1`](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1)。

- 发布可自行部署的 Server 和 Connector，为 Codex CLI、Claude Code、DeepSeek Harness 和 ACP 代理提供 WTP v2 会话流式传输、同步及持久化队列发送。原生会话文件仍是权威来源；Server 镜像事件，并可重建损坏的事件窗口。
- 内嵌 DSH Web `0.3.0-rc.3`，提供可重复生成的包和外壳镜像，以及可重新应用的补丁，用于分块直连 URL、失败的队列项和引导限制；同时接入 AW 自己的协议和会话、工作区及品牌适配器。
- 新增由 Host 提供数据的代理和模型选择功能，包括实时 Codex 目录、按提供商分组和搜索，以及手机选择面板。会话运行期间，即使代理不支持引导，仍可停止。
- 支持有窗口上限的历史记录，加载较早轮次时保持视口位置；支持附件和历史图片、应用内 Markdown 文件预览、经认证的 Host 文件下载，以及在原生外壳中通过系统浏览器打开链接。
- 提供账号注册和验证、Host 配对、浏览器推送、Host 监控、Windows 和 macOS 桌面外壳，以及 Android 预览外壳。Android 支持经浏览器完成 OAuth 后通过深层链接返回应用，并支持通过系统另存为下载文件。可下载的产物和预览限制见 [0.1.1 发布说明](releases/v0.1.1.md)。

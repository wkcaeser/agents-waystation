# Agents Waystation 变更日志

[English](CHANGELOG.md)

本日志按时间记录仓库的功能变更及其原因。在**未发布**下添加带日期的条目，最新的放在最前；发布后，将这些条目归入对应的 AW 版本。同一次变更还需更新[当前项目功能架构](architecture.zh-CN.md#current-feature-map)中的对应条目或相关功能详情。当前版本的下载和安装说明请查阅[发布说明](releases/v0.1.3.md)。

<a name="unreleased"></a>

## 未发布

暂无未发布条目。

## 0.1.3 预览版 — 2026-12-26

[下载、升级说明和已知限制](releases/v0.1.3.md#简体中文)

### 2026-12-26 — 区分正常运行与会话占用冲突

- 确认正在运行的任务归 Connector 管理时，输入框只保留常规停止按钮，底部不再重复显示占用警告和停止操作。任务开始或结束、发生 Codex 写入冲突或重连时会重新检查归属。仅在持久化队列确有失败项时显示手动重试提示。

### 2026-12-26 — 对齐手机输入框底部的状态与按钮

- 窄屏上让 Harness 名称、会话占用状态和「检查」按钮在首行对齐。缩短「未知」状态的文案，空间不足时优先省略过长的标签；确认说明和提示在状态下方单独排版。

### 2026-12-25 — 在输入框下方检查会话占用

- 为现有的内置 Codex、Claude Code、DSH 和 ACP 会话在输入框下方提供统一的会话占用检查。检查会显示 Connector 管理的活动，并仅在对应驱动能够安全停止时，针对检查时观察到的那个 Connector 活动任务提供停止操作。无法核实外部占用的驱动会显示可能存在的原生未结束回合或未知状态，而不会报告为可用。DSH Web 管理会话时使用其原生只读等待/状态 API 判断可用或占用，并且只能远程停止其跟踪中的任务。
- 不提供通用的跨客户端解锁。对外部占用者的接管仅限此前经核实的 Linux 专用 Codex 写入进程，并且需要用户确认；共享或无法核实的占用者必须由原客户端释放。检查和停止都不会自动重试失败消息，失败消息留在队列中供手动重试。

## 0.1.2 预览版 — 2026-12-21

[下载、升级说明和已知限制](releases/v0.1.2.md#简体中文)

### 2026-12-21 — 静态文件、下载与验证邮件

- Server 将静态文件访问（包括符号链接解析）限制在 Web 根目录内；Connector 限制每一块下载的读取量，不按请求声明的大小预分配内存。
- 验证邮件仅在 SMTP 信封中指定收件人，并将正文与邮件头分开编码。

### 2026-12-21 — 导航和重连时保留最新会话状态

- **Connector 恢复。** 在历史重放分块之间重启时，不再把只完成一部分的重放当成已经修复。持久化代次区分修复分块与普通窗口请求；只有当前代次被完整确认后，才清除修复标记。
- **实时订阅。** 缓冲中的旧快照不再覆盖更新的初始对话窗口。序号相同的快照仍可送达，例如用于结束空窗口的物化等待。
- **更早历史。** 重放已经淘汰的原生回合不再让「加载更早内容」消失。仍在保留窗口中的历史起点，不会因收到后续分块而被撤销。
- **会话分页。** Connector 重连后，如果目录内容不变，原生更新时间相同的会话不会再跨过已有分页游标而漏掉。
- **浏览器历史。** 前进或后退会取消早先的会话别名查询，即使回到已选会话或 `/` 上的临时草稿也是如此。迟到的响应不会再重新打开上一会话。
- **Codex 文本。** 只有在 Codex 附件包装中才剥离 `## My request:`；正常 Markdown 不再丢失标题前面的正文。
- **Codex 回合。** 运行中发送的引导消息留在同一个原生回合内，不再拆出额外回合；中止或失败结果也留在原回合。
- **登录刷新。** 刷新宽限期为 0 时明确禁用宽限，不受数据库时间戳相同的影响。

### 2026-12-21 — 不再将未开始的 DSH 草稿列入对话历史

- DSH 可以在发送首条提示词前写入会话日志。Connector 现在区分只有初始化信息的草稿和已开始的对话。升级后的
  Server 将空草稿从会话列表和元数据搜索中隐藏，但不删除或归档。升级后的 Connector 下次扫描会纠正存量空草稿；
  队列工作、已有对话记录和直接地址保持不变。草稿开始对话后以同一 ID 进入历史。
- DSH Web 会话的回退标题不再统一截成 `session-`。首条真实文本提示词可替换旧的自动回退标题。

### 2026-12-21 — 草稿 URL 清理与选择器历史守卫

- **草稿 URL 清理与 popstate。** 只要当前选择是临时草稿，路线同步就会把陈旧的
  `/s/<上一会话>` URL 替换为 `/`，不再只在取消待处理深链时才这样做。草稿激活时
  popstate 到 `/` 会保留草稿，且不再调用 `clearMain`。
- **Harness/模型选择器历史守卫。** 共享的 `picker-history.ts` 协调选择器打开时的同
  URL 历史条目，以及 Apply/Cancel 关闭所用的 `history.back()` 周围短暂的 1.5 秒回退窗口。
  任一状态激活时路线同步都会忽略 popstate，避免其较早注册的 window `popstate` 监听器
  看到陈旧的 `/s/<上一会话>` URL 并在草稿背后重新打开上一会话。选择器在 UI 关闭、返回、
  路由变化或卸载时释放条目守卫，并在被抑制的 popstate 或超时后清除回退窗口。回归测试覆盖
  草稿 URL 清理、选择器 Apply/Cancel 回退、`/` popstate 保留草稿，以及选择器条目激活期间忽略 popstate。

### 2026-12-21 — 会话切换过渡守卫

- 新建会话守卫泛化为会话切换守卫（`session-transition-guard.ts`，由 `installSessionTransitionGuard` 安装）：
  除已知新建会话控件（`新建会话`、`新会话`、`new session`/`chat`/`conversation` 及工作区行变体）外，
  还会拦截侧边栏会话树行（`[data-row-key^="session:"]`），但跳过已选行以及行内控件（操作菜单、按钮）上的点击，
  并从行 key 取得已知目标会话 ID。它还会拦截搜索结果会话行（带 `searchResult` 类且无 row key 的 `role="treeitem"`），
  这类行不暴露目标 ID。
- 每条被拦截流程都会先绘制全屏点击阻断过渡守卫，模糊旧输入区/IME 焦点，并在两帧后重放原点击。
  新建会话显示 `正在打开新会话… / Opening a new session…`，会话切换显示 `正在切换会话… / Switching session…`。
  守卫在同步 React/DOM 切换期间阻止点击落到仍可见的旧页面（包括文件下载卡片），并在活动
  `[data-conversation-session]` 变化后清除。已知目标流程（新建会话和侧边栏行）4 秒兜底；搜索结果切换会在会话变化、
  结果行消失（例如选择当前会话关闭搜索）或 1.5 秒后清除。该时序/竞态问题并非 Android 专属，但在较慢 Android WebView 上更容易触发。

### 2026-12-21 — Codex 自动化输入与 DSH 流式步骤对齐

- **Codex 自动化触发输入。** 顶层 rollout `response_item` 中以 `<external_automation_run` 或 `<heartbeat` 开头的
  用户消息会捕获为 `automation_input` 条目，仅携带自动化名称/ID 元数据（`Automation:`、`Automation ID:`、`<automation_id>`）；
  原始指令不存储也不渲染。转换器在助手/工具事件前输出标记为 `自动化任务：<干净线程名>` 的用户/消息输入气泡
  （依次回退到 `automationName`、`automationId`、`自动化任务`），若该回合已有真实 `UserMessage` 则跳过。
  Codex 缓存规范化升级为 `native-turns-titles-automation-v2`，使既有会话重新解析并刷新。
- **DSH 流式步骤身份。** `dshStreamDurableTurnKey` 从持久转换推导流式回合键：存在原生回合的 `turn_start` 时使用
  `native-turn:<n>`，否则使用位置回退 `turn:<n>`。临时的 `assistant/delta` 步骤 ID 现在与持久的 `step/start` 及助手结算 ID 一致，
  避免 DSH 完成回合折叠时出现幽灵步骤和隐藏最终答复。受影响的既有 DSH 窗口会被重新物化并丢弃过期 delta。

### 2026-12-21 — Codex 原生回合与自动化显示修复

- **原生回合边界。** Codex rollout 解析器捕获 `event_msg` 的 `task_started`、`task_complete`、`turn_aborted`
  标记（回合 ID 及开始/完成时间戳）和条目的 `turn_id`；SQLite 历史回退读取 `thread_turns` 与 `thread_items.turn_id`。
  转换器为每个原生回合输出显式的 `turn/start`/`turn/end`，把 interrupted/aborted 结果映射为 `aborted`、failed 映射为
  `error`，并让进行中的运行回合保持打开。被中断的用户回合不再与之后的自动化/心跳运行合并成一个超长回合；
  缺少回合元数据的日志仍保留旧版位置折叠。
- **自动化与心跳显示清理。** 助手文本中任意位置（开头、结尾、嵌入或多个，大小写不敏感）的完整
  `<heartbeat>...</heartbeat>` 块都会被移除并保留周围报告文本；若只剩心跳块，则提取其中的 `<message>` 文本
  （没有消息时丢弃该条目）。字面量或未闭合的 `<heartbeat` 会原样保留；`::inbox-item{...}` 提示指令随后按配对花括号和
  带引号字符串规则剥离；rollout 与 SQLite 两条路径都会过滤合成用户提示词
  （`<external_automation_run>`、`<heartbeat>`、`<turn_aborted>` 及环境/技能/权限块）。自动化会话仍作为带干净标题和
  消息文本的对话可见，不会并入用户聊天。带 `## My request:` 标记的用户消息附件前言会缩减为去掉首尾空白的请求文本
  （兼容 LF/CRLF）；普通用户文本保持不变。
- **标题与缓存刷新。** 当原始标题为空、为心跳/自动化提示词或通用 `Codex session …` 回退时，扫描摘要、SQLite 发现和
  SQLite 历史会优先使用 `state_5.sqlite` 的 `threads.name`（或非合成的 `first_user_message`），同时保留正常标题。
  Connector 索引持久化 `native_turns_json` 和条目的 `turn_id`，并执行一次 `native-turns-titles-v1` 缓存规范化，
  使既有 Codex 会话被重新解析并按需刷新/重新物化。

### 2026-12-21 — 握手、priming、流式与外壳后续修复

后续实现收紧了票据握手、priming/扫描协调、Connector 发件箱/ACP/Bridge 顺序、客户端恢复和 Android OAuth 信任。

- **实时票据握手。** 票据到期时间现在只在 WebSocket 认证消费实时票据时检查；票据认证建立的套接字不会在 60 秒票据生命周期结束时关闭。
  `POST /api/v1/realtime/ticket` 会校验或创建传入的查看器设备（拒绝属于其他账号或已撤销的设备），
  并在省略 `deviceId` 时从访问令牌推导设备；票据设备仍是权威来源，不同的客户端 `auth.device_id` 会被忽略。
- **priming 与扫描协调。** Connector 公布 `events.materialization.final`。支持该能力的 Connector 只在收到
  `EventBatch.Final` 时完成 priming（10 秒初始/兜底超时，分块到达会延长，并带在途看门狗）。若看门狗在分块仍在途时到期，
  Server 会立即移除 priming 门控且不进行数据库 I/O，先在内存记录修复义务/epoch，再由有界重试工作线程持久化
  `needs_repair`；不会广播未加锁的回退快照。只要看门狗触发前的多分块流仍打开，重置/重建和新门控会推迟到该流结束：
  Final-capable Connector 等到 `Final`，旧版 Connector 等到空闲/静默，或 Connector 断开。旧流的分块和 `Final` 绝不会关闭或
  清除新的修复门控；Connector 断开也会结束旧流并调度修复。流结束后修复会重置/物化窗口并发布 `Final` 快照。成功的 `Final`
  仅在门控仍存在、修复 epoch 未变且没有待处理看门狗修复时清除推测性的 `needs_repair`。没有该能力的旧 Connector
  仍通过 2 秒分块空闲回退完成。Connector hello 之后，Server 会等待首个完整的非 delta 会话快照（`Complete=true`），
  最多 10 秒后兜底，再重新派发命令。Connector 在连接 Server 前完成初始扫描，并在 hello 之后立即发送最新元数据
  （异步先连接后扫描的实验已回退）。迁移 `028_session_runtime_source.sql` 增加 `session_runtime.source`；断开时只要主机仍离线，
  Server 就会在会话锁下无条件把忙碌运行时降级为 `interrupted`（服务器时间、`source='server'`），而 Connector 编写的运行时更新
  不受时钟偏差影响，会覆盖服务器行。迁移 027 增加四个身份查询索引；迁移 `029_session_event_source_ordinal_index.sql`
  增加 `(session_id, type, source_ordinal)` 索引。
- **ACP、发件箱与 Bridge。** ACP 持久事件先于流式 delta 发布；带 `messageId` 的分块可以采用/重键当前的位置消息或被工具调用
  挂起的位置分段，合并为一个身份已锁定的条目；工具边界之后的无 ID 分块会在工具之后开启新的位置条目以保持顺序，
  不会并回工具前条目；只有身份已锁定的助手消息才输出流式 delta。运行中未锁定的助手结算会跨工具调用边界暂扣
  （实时工具事件仍会发布），只在身份/回合边界最终确定；拆分结算的 `part0` 保持流式消息身份。Connector 事件合成把
  `step/end` 排在工具调用/结果/unknown 条目之后、`turn/end` 之前。发件箱在入队前记录 pending/在途标记，清理快速确认留下的
  孤立标记；永久拒绝的事件批次会被隔离（最多保留 1,000 行，不参与活动裁剪，并在 `status`/`doctor` 中以
  `outboxQuarantined` 计数；`status`/`doctor` 也能读取隔离列出现之前的 index.db 结构）。Harness/会话元数据快照按类型全局有序，
  旧快照在途或等待重试时新快照不会越过它；`upsert_failed` 元数据拒绝会重试而不是隔离。永久拒绝的事件批次会立即触发合并的
  全窗口物化重同步，并在重同步被接受前暂扣该会话的后续事件帧；持久化的 `outbox_resync` 标记只在所有重放物化批次
  （使用 Materialization 和 Final）都在一轮完整重放中被确认后清除；重放期间若发生快速永久拒绝或裁剪，该轮重放会中止、
  丢弃部分重放行并保留/重写持久标记，因此被拒绝、部分完成或被裁剪的重放分块绝不能被误认为已接受。每个连接都会根据持久标记和发件箱行重建内存重同步状态，
  被裁剪的重放行会再次重放，重启后重同步重放仍排在后续事件行之前。来自旧对端的过期帧会把会话标记为积压，避免后续帧越过它；
  在 `StartTurn` 期间到达的 Bridge Stop 会等待启动完成，只中断已接受的回合；接受前的 Stop 会取消暂存，不会启动回合。
- **Web 客户端。** 只有一个恢复唤醒负责方：`aw.services` 负责套接字唤醒（`visibilitychange`、仅离线时的 `online`、
  强制唤醒的 bfcache `pageshow`；在隐藏标签页中首次打开的页面会记录隐藏时间戳），`aw-v2-sessions` 只刷新 REST 目录。
  认证 HTTP 探测和刷新各 8 秒，认证恢复校验（`ensureAuth` + `me`）有一个 8 秒总期限，连接准备只有一个 20 秒总期限，
  失败的初始/建连前连接从 1 秒到 30 秒退避重试。恢复重连失败或套接字连接超时会关闭旧套接字并布防临时退避。
  每个 401 周期只发一次刷新 POST，其结果复用 1 秒；并发 `connect()` 加入临时恢复时返回可重试的 `reconnect_pending`，
  除非调用方传入 `retryNow`（用户主动的 `createSession` 会传入）。折叠会把流式 delta 消息重新归属到其持久结算回合，
  仅在临时流式 ID 未结算时采用拆分的 `part0`，为 `part1` 创建独立分段，并迁移尝试记录/丢弃被清空的隐式脚手架回合；
  路由同步只把 2 秒意图窗口内发生在侧边栏容器中会话/工作区控件上的手势当作选择意图，并处理选择被清空的情况。
- **外壳与 Android。** Android OAuth 回执保留最多 8 个、有效期 24 小时的已消费 SHA-256 指纹集合，清除启动 Intent 数据，
  以同步 `commit()` 持久化，并只在页面确认 `ok`/`reload` 后清除；投递使用每次交接令牌、独立的 2 秒看门狗和 1.5 秒探测回退，
  等待本地连接页加载完成，且只匹配 `http://tauri.localhost/connect.html`（80 端口）或 `tauri://localhost/connect.html`。
  每次 OAuth 回调（成功、无效或已取消）都会取代之前的回调/兑换和待处理导航；注册、Google 和登录异步链在每次 await 后
  重新检查导航序号；原生 Google 登录在 `remember_server`、`sign_in` 和令牌兑换之间保持单飞，浏览器回退仅用于当前尝试。
  Connector 启动尝试在监控线程、手动重连和启动之间串行化，避免并发生成两个配对码或启动两个 sidecar；
  在另一尝试进行中手动重试会返回“已在进行中”错误（监控线程在竞争时跳过）。退出时持久化服务器地址要求已配置服务器 URL，
  并拒绝 login/register/portal/API/auth/资源/sw/本地 URL，已退出登录的页面绝不会被重新保存为服务器。Android 补丁标记
  （`AW_SAFE_AREA`、`AW_DOWNLOAD_BRIDGE`）在预期锚点缺失时会明确报错。连接页的 12 秒自动恢复看门狗与取消守卫已纳入测试。

### 2026-12-20 — 凭据绑定、恢复与投递后续修复

第二次后续修复关闭了认证、窗口修复、发件箱顺序、客户端恢复和原生外壳中剩余的边界问题，未改变 WTP v2 线协议格式。

- **WebSocket 凭据绑定与过期。** v2 `auth` 帧绑定到访问令牌或实时票据所声明的设备：凭据所声明的设备是权威来源，
  不同的 `AuthFrame.device_id` 会被忽略，也不会创建客户端设备；在 `devices` 中缺失的已声明设备会被拒绝
  （没有设备声明的旧版凭据保留原有的查看器设备创建行为）。
  实时票据只能单次使用，其 60 秒到期时间只在认证消费时检查；空闲重校验定时器按 `min(30s, 访问令牌到期时间)` 安排，
  不再只依赖 30 秒心跳。重校验期间的临时存储查询错误会保持连接打开，而不会当作凭据过期。
  Cookie 令牌会重新解析设备声明，过期或已轮换的凭据会被拒绝，而不会降级为无设备声明的 AuthFrame 设备。
- **订阅 priming、修复与重连。** priming 现在按订阅者记录引用声明，带 10 秒初始超时和 2 秒分块空闲静默定时器：
  设置 `EventBatch.Final` 的 Connector 在最后一个物化分块到达时立即完成，省略 `Final` 的旧 Connector 在最后一个分块空闲约
  两秒后完成。无 relay 时的全量回填回退会发布非 pending 快照。释放一个失败订阅者的声明不会打开其他订阅者的门控，
  只有最后一个是未请求物化的声明才会发布刷新后的非 pending 快照。Connector 重连时，Server 会恢复已订阅的会话：
  为空的已订阅窗口重新布防并请求物化，对正常窗口做尾部对账。身份冲突（包括在带作用域 ID 下重新描述的开放步骤）会设置
  `session_event_coverage.needs_repair`，并立即为活动订阅者重置/重新物化；重放与身份检查只针对已保留事件运行，
  迁移 `027_session_event_identity_indexes.sql` 为这些身份查询添加复合索引，迁移
  `029_session_event_source_ordinal_index.sql` 添加 `(session_id, type, source_ordinal)` 索引。
  断开时，只要主机仍离线，Server 会在会话写锁下无条件把忙碌会话降级为 `interrupted`（服务器时间与 `source='server'`；
  迁移 `028_session_runtime_source.sql` 增加 `session_runtime.source`），Connector 编写的运行时更新不受时钟偏差影响，
  会覆盖服务器写入的行；只要持久日志没有开放回合，`interrupted` 运行时也允许派发队列。
- **Connector 来源、发件箱与 ACP/Bridge 顺序。** 当服务器被显式配置（`--server` 或 `WAYSTATION_SERVER_URL`，即使显式写出内置默认值）时，
  缺少 `serverUrl` 的 `state.json` 令牌会被拒绝，除非提供新的 `--token` 或 `--pair-code`；未显式指定服务器的运行仍可在默认服务器上使用它，
  且不会改写 `state.json`。`doctor` 报告 `token_origin_mismatch`。配对前加载不再重写已存来源。
  发件箱每个会话最多只有一个未确认的持久事件批次（瞬时 delta 帧除外）；后续批次保持持久，直到队头被确认，
  确认会立即唤醒刷新循环。`internal` 和 `upsert_failed` 拒绝可重试，永久拒绝通过新增的 `outbox.quarantined` 列隔离。
  永久拒绝的事件批次会立即触发合并的物化重同步，并在重同步被接受前暂扣该会话的后续事件帧；重同步标记保持持久，
  直到所有重放 Materialization/Final 批次都被确认（每个连接根据标记/发件箱行重建状态；被裁剪的重放行会重新重放，
  且重启后重同步重放仍排在后续事件行之前）。元数据快照在旧快照在途或重试时按类型保持有序。
  来自已关闭旧连接的命令结果不会在新连接上被标记为在途。ACP 拆分结算让 `part0` 保持流式消息身份；
  带 `messageId` 的分块会把当前或工具挂起前的位置分段采用/重键为一个身份已锁定条目，而工具边界之后的无 ID 分块会在工具之后
  开启新的位置条目（保持顺序）；运行中未锁定的助手结算会跨工具边界暂扣，只在身份/回合边界最终确定；`step/end` 排在工具调用/
  结果/unknown 之后、`turn/end` 之前；`LastMessage` 从活动提示词当前的用户条目之后开始计算。
  DSH Bridge 的 Stop 按命令序号限定作用范围，不会预先取消后续发送；基线在 `StartTurn` 前立即从原生会话刷新。
  Connector 在连接 Server 前完成初始扫描，并在 hello 之后立即发送最新元数据。ACP 物化携带 `Materialization=true`，
  没有事件时仍通过持久发件箱发送空的最终标记。
- **Web 客户端认证恢复、恢复策略与深链。** 刷新改为三态（`refreshed`/`rejected`/`failed`）：只有确认的 401/403（或缺少凭据）
  才算认证拒绝；网络失败、超时、5xx 和 429 会让会话保持“未验证”状态并返回可重试的 `auth_unverified`，不会跳转登录页。
  认证探测/刷新与连接准备有超时限制（每次探测 8 秒，连接准备 20 秒总期限）；启动认证（15 秒）和模块/脚本加载（20 秒）超时后显示致命错误/重试面板。
  短暂隐藏不会打扰健康连接；隐藏至少 60 秒可能会强制替换，bfcache 的 `pageshow` 恢复单独处理。
  连接页 12 秒自动恢复看门狗即使原生 IPC 卡住也会回到凭据表单。待处理的深链只会被 2 秒意图窗口内的真实用户手势取代，
  用户主动新建草稿会取消正在打开的深链并清理 `/s/<id>`。插槽的延迟注册失败会与插槽缺失超时分开报告。
- **原生外壳与 Android。** Android OAuth 回调持久化到应用私有的 `SharedPreferences`（10 分钟待投递有效期、同步提交、最多 8 个且有效期 24 小时的已消费 SHA-256 指纹集合），
  只投递给已加载的精确本地连接页；两种外壳还会检查已提交的页面加载，
  把不允许的顶层页面替换为本地连接页；由于 wry 不会在提交前报告所有导航（尤其是 POST 307/308 重定向），
  被拒绝的请求可能在替换前已经开始或短暂提交，因此该守卫属于纵深防御，并不能承诺“永不加载任何不允许的文档”。
  桌面 Connector 监控线程使用封顶指数退避（12 秒到 120 秒），并在生成配对码前检查 sidecar 是否可用；
  配对码请求使用 15 秒总超时和 10 秒连接超时。退出时持久化服务器地址只在桌面端执行（Android 在 Exit 时避免调用
  `Webview::url()`）；环回明文许可严格限定为 `localhost`/`127.0.0.1`（不含 `::1`）。

### 2026-12-20 — 复核后续加固

对控制面重构的对抗式复核发现了一些边界问题，以下后续修复在不改变 WTP v2 线协议格式的前提下关闭这些问题：

- **Server 信任、认证与资源限制。** 启用 `WAYSTATION_TRUST_PROXY=true` 时，Server 只使用最右侧通过校验的
  `X-Forwarded-For` 跳（单层可信代理看到的对端地址），客户端伪造的前缀不能污染限流或审计 IP；部署示例改为用
  `$remote_addr` 覆盖 `X-Forwarded-For`。API 与门户 logout 路由增加按 IP 限流（30 次/分钟），匿名 logout
  不写审计行；`WAYSTATION_AUDIT_RETENTION`（默认 `720h`）由定期 GC 清理旧审计行。推送端点在每次投递前重新校验，
  旧数据中不合规的行会被跳过并删除。已打开的 WebSocket v2 连接通过 30 秒心跳定期校验、非命令帧节流校验以及每条命令前的
  强制校验来检查访问令牌过期与设备撤销。阻塞的 `ws.Close` 握手改为在 hub/会话锁之外异步执行；runtime 帧广播与窗口写入
  串行化；缺失的 `/assets`、`/plugins`、`/shell` 文件返回 404 而不是 SPA HTML；`isTauriOrigin` 与门户使用同样严格的
  Tauri 源站判断。
- **Connector 来源校验与投递正确性。** `Pair()` 会持久化显式 `serverUrl`；已存令牌的解析服务器与来源不一致时拒绝使用，
  `doctor` 报告同样的不匹配。Stop 请求按命令序号限定作用范围，不再预取消后续 `session.send`。Outbox 中处于重试或重发排队的
  队头会阻塞同一会话的所有后续批次（包括刚刚重新入队的重试批次），退避期间的新实时帧持久化为会话积压，过期重试项会被清理。
  DSH Bridge 挂起回合会把平台/原生 ID 持久化到本地索引，Connector 重启后 Stop 仍会调用 `interruptSession`；完成/超时会清理
  `pendingReply`，仅文件元数据变化不再错误结算回合。物化分块只在最后一块标记 `Final=true`。ACP 流式输出只以瞬时 delta 发布增长中的
  助手文本，最终稳定输出一次性的 `:part0`/`:part1` 拆分结算；ACP 实时与重放的 user 回合共用 `messageId`，中途出现的 ID 会重键当前条目，
  step ID 带回合作用域。扫描器的缺失检测按失败路径/目录局部化，不再全局冻结；子进程环境过滤对 `WAYSTATION_*` 大小写不敏感；
  修正过时的 DSH Bridge `doctor` 文案。
- **Server 入库与窗口修复。** 拆分消息族的身份冲突不再“丢弃 `part0` 却接收尾部”；冲突的拆分部分会一起被拒绝，并通过
  `session_event_coverage.needs_repair`（迁移 `026_session_window_repair.sql`）走既有重置/重新物化修复路径。稳定身份随 ordinal
  整体偏移的重放会通过 `turn_id`/`step_id`/`message_id`/`call_id` 检测并请求修复，而不是追加重复的 newest turn；修复检测也会发现
  早于更新完整回合的开放回合。tail 物化发送失败会补发非 pending 快照；多分块物化只在 `Final` 批次结束 priming。
- **已读游标确认。** `MarkSessionRead` 现在显式把提交的 `seq` 转成 `bigint`。此前的 `GREATEST($3, 0)` 会让
  PostgreSQL 把参数推断为 `int4`，导致使用 `1,000,000,000,000` 序列基数的会话每次已读确认都在参数编码时失败并返回 500；
  现在可接受并正确钳制完整位宽的序列号。
- **Web 客户端可靠性与深链。** 认证恢复区分真实 401/认证失败与网络错误、5xx：暂时性失败保留会话并进入正常重连退避，不再跳转登录页。
  旧式 `turnId:""` 孤立结束事件不再覆盖前一回合；失败的命令乐观回显会使视图缓存失效；空快照应用会增加事件日志 revision 并清理
  prepend 上限状态；重连 socket 会关闭/摘除旧连接并忽略旧帧；slot 看门狗只报告一次慢声明，不再永久关闭规范的 `slots.inject` 订阅；
  用户选择优先于进行中的深链规范化；推送通知点击会校验同源目标并把旧的 `/?session=<id>` 转换为 `/s/<id>`；连接页忽略 `?server=`，
  注册时保存 `SERVER_KEY`，调用仅限本地页面的 `remember_resume_server`，shell 授权被拒绝时不导航。`index.html` 不再声称能隐藏
  Tauri 不可配置的 `__TAURI_INTERNALS__`，文档明确以受限远程 ACL 为安全边界。
- **桌面与 Android 外壳信任。** Connector 令牌复用同时要求外壳配对记录与 `state.json` 中令牌的 `serverUrl` 匹配已配置源站；
  配对记录只在来源确认之后同步，失败的重配对不会把旧服务器的令牌发给新服务器。导航守卫改为所有 webview 生效的 Tauri 插件
  （覆盖 Android 由配置创建的主 WebView）；`authorize_navigation`/`remember_server`/`remember_resume_server`
  通过 Tauri ACL 仅限本地页面调用，目标必须是外壳已知源站；这些命令不再调用 `Webview::url()`，
  避免 Android UI 线程事件循环等待主线程 pipe 造成阻塞/超时。退出登录会在内容 WebView 实际所在的已配置/已授权源站撤销会话。外壳拒绝非环回明文 HTTP（仅
  `localhost`/`127.0.0.1` 可用 `http://`，与 Android 和连接页一致），清理遗留的局域网 HTTP 设置，macOS/iOS 本地页面改用 WebKit 源站。
- **文档一致性。** 架构、安全、配置、运维、桌面、Android、API、README 与变更日志已统一共享的 HTTPS/环回策略、深链
  `base-uri 'self'`、基于 ACL 的远程沙箱说明、Unix 0600 与 Windows ACL 文件保护、最右侧可信代理 IP、推送发送前校验、审计保留
  和 Android 导航守卫。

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
  `WAYSTATION_PUSH_ALLOWED_ENDPOINT_HOSTS` 追加）；后续修复在每次投递前重新校验已存端点。队列深度指标改为一个无标签 gauge，不再按会话产生序列。
- **迁移。** `Migrate` 现在持有 PostgreSQL advisory lock，在 `schema_migrations` 中为每个已应用迁移记录 SHA-256 校验和，
  为旧记录回填校验和，并在已应用迁移的校验和与内嵌文件不一致时拒绝启动。迁移脚本由能识别 PostgreSQL 引号字符串/标识符、
  注释和美元引用体的拆分器拆分。
- **会话 API。** `GET /api/v1/sessions` 支持 `query`（别名 `q`）、`limit`（默认 100，最大 200）和不透明 `cursor`，
  以 keyset 分页返回 `{sessions, nextCursor?}`，搜索范围包括标题、工作目录、原生会话 ID 以及 Harness/主机元数据。
  归档会话和禁用的 Harness 仍被排除；不搜索对话记录正文。
- **审计日志。** 迁移 `025_audit_events.sql` 新增 `audit_events` 表，Server 为认证、配对、主机、队列、资源、文件下载、
  推送、会话归档和 WebSocket 命令等操作尽力写入审计行。`GET /api/v1/audit` 仅列出当前用户的事件，可按精确 action 过滤，
  按时间倒序并用游标分页。本变更当时尚无保留清理任务（后续由 `WAYSTATION_AUDIT_RETENTION` 配置）；登录失败行没有用户 ID，不会通过按用户限定的 API 暴露。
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

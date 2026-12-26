# 架构

[English](architecture.md) | 简体中文

Agents Waystation 是面向编程智能体的自托管控制平面。智能体继续运行在保存代码仓库、凭据和工具链的机器上；
Server 在这些机器和你用来查看、引导智能体的设备之间转发命令和对话事件。

本页介绍各组件、事件模型和存储边界。逐项请求的详细说明见 [API 和实时协议](api.md)。

<a name="contents"></a>

## 目录

- [当前功能一览](#current-feature-map)
- [组件](#components)
- [Harness 模型：原生存储与驱动](#harness-model-native-stores-and-drivers)
- [实时协议（WTP v2）](#realtime-protocol-wtp-v2)
- [对话事件模型](#conversation-event-model)
- [数据持久化](#persistence)
- [单实例部署](#single-instance-deployment)
- [安全边界](#security-boundaries)
- [不在范围内](#not-in-scope)
- [相关文档](#related-documentation)

<a name="current-feature-map"></a>

## 当前功能一览

下图反映当前源码中的实现。行为发生变化时，更新受影响的分支及其链接的设计文档，并在[变更日志](CHANGELOG.zh-CN.md)中记录迁移方式或变更原因。

```mermaid
flowchart TD
    AW[Agents Waystation]
    AW --> Identity["账号与访问"]
    AW --> Hosts["主机与 Harness"]
    AW --> Sessions["会话与对话记录"]
    AW --> Work["智能体命令与协作"]
    AW --> Files["资源与主机文件"]
    AW --> Clients["Web 与原生客户端"]
    AW --> Runtime["部署与运维"]
    Identity --> Pairing["登录、验证、配对和访问隔离"]
    Hosts --> Discovery["原生存储、驱动、模型目录和遥测"]
    Sessions --> Events["会话发现、有界事件历史和同步"]
    Work --> Queue["输入框、队列、引导、审批和停止"]
    Files --> Transfer["附件、预览和下载"]
    Clients --> Render["内嵌 DSH Web、AW 界面和 Tauri 交互"]
    Runtime --> Storage["单 Server、PostgreSQL、可选 Redis 和回滚"]
```

| 功能 | 当前设计与限制 |
| --- | --- |
| 账号与访问 | 登录和验证、与所属账号绑定的主机配对、按所有者隔离的会话/命令/文件访问，以及尽力维护、按用户限定的审计记录。刷新宽限期为 0 时不保留宽限。参见[安全](security.md)和 [API](api.md)。 |
| 主机与 Harness | 原生存储和绑定的执行驱动共同提供合并后的能力与各主机的模型目录。主机详情展示 Connector 能采集的资源监控数据。参见 [Harness 模型](#harness-model-native-stores-and-drivers)和[监控](monitoring.md)。 |
| 会话与对话记录 | Connector 发现原生会话；Server 管理共享的有序事件窗口和已读状态，以 keyset 分页列出会话并只搜索元数据。确认没有对话记录和待处理队列的 DSH 空草稿不进入列表，但保留会话身份。客户端通过 WTP v2 同步。参见下文各组件及 [API](api.md)。 |
| 智能体命令与协作 | 主机执行已获准的提示词，处理审批和提问，并在声明支持时提供引导功能。Server 管理持久化队列，向所属 Connector 派发命令并如实报告失败。现有内置 Codex、Claude Code、DSH 和 ACP 会话共用会话占用检查。输入框处于运行状态且确认任务归 Connector 管理时，只使用常规停止按钮；底部单独报告外部占用、归属未确认等访问状态。若输入框未显示运行，底部仅在令牌绑定了具体活动任务且驱动能安全停止时提供停止操作。无法核实外部占用的驱动会显示可能存在的原生未结束回合或未知状态，而不会报告为可用；DSH Web 管理会话时使用其原生只读等待/状态 API 判断可用或占用，并且只能远程停止其跟踪中的任务。不存在通用的跨客户端解锁：外部接管仅限此前经核实的 Linux 专用 Codex 写入进程，共享或无法核实的占用者必须由原客户端释放。失败消息留在队列中供手动重试。参见[队列行为](queue.md)。 |
| 资源与主机文件 | 附件由 Server 存储；主机文件请求转发给 Connector，由后者在授权路径内处理，并通过符号链接安全的根目录约束进行限制。客户端可预览和下载受支持的资源。参见[文件](files.md)。 |
| Web 与原生客户端 | 托管的 Web 构建将 DSH 渲染适配到 AW 服务；桌面和 Android 端通过带导航守卫的外壳加载托管客户端。输入框底部可省略过长的 Harness 名称和会话占用状态，保持「检查」按钮对齐；确认文案和提示在下方换行。浏览器推送、会话搜索、`/s/<id>` URL 同步和 AW 自有设置位于客户端。参见[客户端功能清单](DSH_WEB_FEATURES.zh-CN.md)和 [DSH Web 升级检查清单](DSH_WEB_UPGRADE_CHECKLIST.zh-CN.md)。 |
| 部署与运维 | 每个部署运行一个 Server、PostgreSQL、可选的 Redis，以及任意数量的已配对 Connector。迁移带校验和，构建会校验随项目分发的 DSH 源码树。参见[配置](configuration.md)和[运维](operations.md)。 |

<a name="components"></a>

## 组件

```text
Browser / phone ─┐
Desktop app ─────┼── REST + WTP v2 WebSocket (HTTPS/WSS) ──▶ Go Server
Android app ─────┘                                            │
                                                              ├── PostgreSQL   durable state
                                                              ├── Redis        optional presence/rate limits
                                                              └── asset dir    attachments
                                                                   ▲
                                                                   │ outbound WSS
                                                                   │ (the Connector dials out)
                                                          Go Connector (one per machine)
                                                                   │
                                        ┌──────────────────────────┼──────────────────────────┐
                                        ▼                          ▼                          ▼
                                  Codex Native Store        Claude Native Store        DSH Native Store
                                  (~/.codex)                (~/.claude)                (~/.dsh)
                                        │                          │                          │
                                  drivers: codex CLI/       drivers: Claude CLI/       drivers: DSH CLI,
                                  app-server, ACP           ACP wrapper                DSH Web, optional
                                                                                        DSH Desktop bridge, ACP
                                        │                          │                          │
                                        └──────────── one canonical Harness per Native Store ┘
                                                       (standalone ACP-only agents → ACP Harness)
```

桌面应用也自带 Connector 伴随进程，因此 Windows 或 macOS 桌面端无需单独安装即可控制本机。
Android 应用仅用于查看和控制。

<a name="server-srcservicesserver"></a>

### Server（`src/services/server`）

- Go HTTP 服务。在 `/api/v1` 下提供 JSON API，由服务端渲染登录、注册和账号管理门户，并在源站根路径提供构建好的 Web 客户端。
- 为浏览器在 `/api/v1/realtime` 提供一个多路复用的 WTP v2 WebSocket，也为 Connector 在 `/api/v1/connector/ws`
  提供相应连接，二者都使用 `waystation.v2` 子协议。浏览器请求使用 Cookie 或票据/访问令牌认证；
  Connector 只能通过 `Authorization: Bearer` 发送配对令牌（拒绝查询字符串令牌）。访问令牌在对应设备被撤销后会被拒绝。
  浏览器套接字绑定到访问令牌或实时票据声明的设备：凭据声明的设备是权威来源，`auth` 帧指定的不同设备会被忽略且不会创建客户端设备；
  声明了设备但 `devices` 中不存在时会被拒绝（没有设备声明的旧版凭据保留原有的查看器设备创建行为）。实时票据只能单次使用且必须在 60 秒内消费；
  该到期时间只在 WebSocket 认证时检查，不约束已建立的套接字。签发票据时会校验或创建传入的查看器设备（拒绝属于其他账号或已撤销的设备），
  省略 `deviceId` 时从访问令牌推导设备。空闲连接按 `min(30s, 访问令牌到期时间)` 重新校验，重校验期间的临时存储错误会保持连接打开。
- PostgreSQL 是账号、主机、会话、保留的事件窗口、已读状态、队列记录、命令、附件元数据、会话文件索引和最新主机指标快照的权威数据源。
  PostgreSQL 还保存只追加的审计日志。Redis 可选，不保存任何持久化的权威数据。
- 为每个会话分配连续的 `seq`，校验并持久化来自 Connector 的事件，再分发给订阅者；打开空窗口时从原生会话生成内容，
  也会识别受损窗口并从原生会话重建。订阅在初始快照/重放发送期间缓冲实时广播，缓冲溢出时关闭连接让客户端重新同步。
  序号早于已发送窗口的缓冲快照会被丢弃，但序号相同的快照仍可用于结束物化或修复。只有保留了原生起点（或确认原生窗口为空）才标记历史完整；
  后续分块不会抹掉仍保留的起点，重放已淘汰的首回合也不会关闭更早历史入口。
  同一会话的日志写入由按会话的锁保护，锁跨提交和广播持有，因此不会阻塞事件接收。尾部物化由按订阅者的引用声明门控。
  Connector 公布 `events.materialization.final`：支持该能力的 Connector 只在 `EventBatch.Final` 时完成
  （10 秒初始/兜底超时，分块到达会延长，并带在途看门狗）。若看门狗在分块仍在途时到期，Server 会立即移除 priming 门控且不进行数据库 I/O，
  先在内存记录修复义务和 epoch，再由有界重试的持久化工作线程标记 `needs_repair`；不会广播未加锁的回退快照。只要看门狗触发前的
  多分块流仍然打开，重置/重建和创建新门控都会等到该流结束：Final-capable Connector 等到 `Final`，旧版 Connector 等到空闲/静默，
  或 Connector 断开。旧流的分块和 `Final` 会被排空，绝不会关闭或清除新的修复门控；流结束后修复会重置/物化窗口并发布 `Final` 快照；
  Connector 断开也会结束旧流并调度修复。成功的 `Final` 仅在门控仍存在、修复 epoch 未变且没有待处理看门狗修复时清除推测性的
  `needs_repair`。没有该能力的旧 Connector 在最后一块空闲约两秒后完成；无 relay 回退和最后一个失败的订阅者都会发布非 pending 快照。
  Connector 重连会恢复已订阅会话（为空窗口重新布防物化、对健康窗口做尾部对账），身份冲突会立即为活动订阅者重置并重新物化。
  已接受的物化请求会重新布防初始超时和 generation。
- 将命令（`session.create`、队列或引导模式的 `session.send`、`session.interrupt`、`notice.respond` 和 `selection.update`）
  派发给对应主机的 Connector，也负责派发持久化队列中的命令。只有 Connector 写入方接收了帧之后才把命令标记为已派发；
  否则队列行会退回，并如实报告结果。
- Connector hello 之后，待派发命令会等到它发布首个完整的非 delta 会话快照（`Complete=true`）后再重新派发，
  最多等待 10 秒兜底，以免排队的发送和中断与初始扫描竞争。
- 提供支持 keyset 分页的 `GET /api/v1/sessions`（`limit` 默认 100、最大 200，不透明 `cursor`）和仅限元数据的搜索
  （`query`，别名 `q`），以及按用户限定、可按 action 过滤的 `GET /api/v1/audit` 审计时间线。
  Connector 重扫且目录内容不变时，不会刷新用于打破同时间戳排序并列的更新时间，避免会话越过已有游标。
- 在 PostgreSQL advisory lock 下应用内嵌迁移，为每个已应用迁移校验 SHA-256 校验和，不一致时拒绝启动。
- 从 `WAYSTATION_WEB_DIR` 提供静态客户端；单节点部署不需要额外的 Web 服务器。静态响应带有
  `X-Content-Type-Options`、`Referrer-Policy` 和不限制脚本、仅固定框架/基准/对象来源的 CSP。

<a name="connector-srcservicesconnector"></a>

### Connector（`src/services/connector`）

- 每台机器安装一个 Go 进程（也可作为桌面应用的伴随进程随包提供），并与一个 Server 配对。已存令牌绑定到 `state.json`
  中记录的服务器来源：服务器被显式配置（`--server` 或 `WAYSTATION_SERVER_URL`，包括内置默认值）时，缺少来源的令牌会被拒绝，
  除非提供新的 `--token` 或 `--pair-code`；未显式指定服务器的运行仍可在内置默认服务器上使用它，且不改写该文件。
  `doctor` 报告 `token_origin_mismatch`。
- 扫描 Codex、Claude Code、DSH 及已配置 ACP 智能体的原生会话存储，监视会话文件的变化，并将原生记录转换为统一的对话事件。
  原生存储是一个智能体系列以文件为后端的权威数据源；只有没有原生文件存储且仅支持 ACP 的智能体才使用独立 ACP 存储。
- 将绑定的驱动（原生 CLI/app-server、ACP 封装、DSH Web 和可选的 DSH Desktop 桥接）归并到每个原生存储对应的唯一规范 Harness，
  合并其能力，并将命令路由到能够执行的驱动（在确认尚未交付时可安全回退到 ACP）。
- 将原生回合和错误映射到统一的事件模型。DSH 的 `turn/start`/`turn/end` 记录转换为规范的回合边界，保留
  `completed`/`aborted`/`interrupted`/`error`/`max_tokens` 结果和可读的错误原因；没有真人用户消息的合成续接回合单独开启。
  DSH Web 驱动使用 DSH Web 0.3 Typert Remote API（`models/catalog`，可回退到旧版 `session/modelCatalog`；另包括会话创建、
  提示词/引导和事件流的应答瀑布）。本地 DSH 缓存重建时保留新分配的条目顺序号，以便回合边界排在其划分的事件之前。
- 执行命令，并上报命令结果、运行状态和通知。
- 使用本地 SQLite 索引进行增量扫描，并用持久化发件箱应对离线。Server 仍是共享时间线的唯一写入者，主机上的原生会话仍是权威记录。
  本地索引每小时清理一次（旧的终态命令结果、通知修订号、已发布事件去重行和缺失会话缓存）；清理已发布事件行可能导致之后重放，
  Server 会按事件 ID 去重。
- Connector 在连接 Server 前完成初始扫描，并在 hello 之后立即发送最新元数据；重连时也先重新扫描再连接。发件箱在入队前记录
  pending/在途标记（并清理孤立标记），每个会话最多只有一个未确认的持久事件批次（瞬时 delta 帧除外）；后续批次在队头确认前保持持久，
  确认会唤醒刷新循环。`internal` 和 `upsert_failed` 拒绝可重试，永久拒绝通过新增的 `outbox.quarantined` 列隔离（最多保留 1,000 行、
  不参与活动裁剪，并以 `outboxQuarantined` 上报）。Harness/会话元数据快照按类型全局有序，旧快照在途或等待重试时新快照不会越过它。
  被永久拒绝的事件批次会立即触发合并的全窗口物化重同步，并在重同步被接受前暂扣该会话的后续事件帧。持久化的 `outbox_resync`
  标记以最终批次 ID 区分重放代次；重连只继续最终批次已落盘的当代重放，不完整或已失效的代次从原生历史重建。普通窗口请求不会
  完成或越过重放。重放分块或新入队事件若遭永久拒绝或裁剪，可使该代失效。只有当前代全部批次（含最终批次）获确认后，
  才在删除最终发件箱行的同一事务内清除其标记。
  来自旧对端的过期帧会把会话标记为积压，避免后续帧越过它；来自已关闭旧连接的结果不会在新连接上被标记为在途。
  只读的 `status`/`doctor` 无需写入即可读取隔离列出现之前的 index.db 结构。
- 采集主机资源指标，通过同一条已认证的 WebSocket 按需提供文件数据块；受控机器不开入站端口。
- 文件访问通过 `os.OpenRoot` 约束：工作区根目录和下载时的会话工作目录作为根，符号链接或路径穿越逃逸会被拒绝。
  批量文件 stat 协议请求不带会话 ID，因此只限工作区根目录。
- 启动的智能体和 ACP 进程获得过滤后的环境，移除所有 `WAYSTATION_*` 变量，避免智能体看到控制面令牌和配对码。
- 写入运行时自有的 `status.json`（权限 0600），记录连接、扫描、监视器和发件箱健康状态（包括隔离的发件箱行数）供 `status` 和 `doctor` 读取。
  `doctor` 还检查 DSH Web、Desktop Bridge、ACP 配置、监视器状态、发件箱年龄/隔离行和已知但不受支持的 DSH 会话格式；
  只读检查同样支持隔离列出现之前的 index.db 结构。
- DSH 同一时间只有一个写入方。一旦 DSH Web 拥有某个会话，其所有权会被持久化；DSH Web 暂时不可用时发送会失败关闭，
  不会回退到 CLI 或 Desktop Bridge。Desktop Bridge 2.x 的 `interruptSession` RPC 为桥接拥有的回合提供 Stop；
  已接受的桥接回合保持进行中，直到原生会话稳定或 Stop 成功（并有 30 分钟超时兜底），
  中断失败会如实报告且不会清除挂起的回合状态。Bridge Stop 按命令序号限定作用范围，只取消 Stop 之前收到的发送，
  不会预先取消之后的独立发送；桥接基线在 `StartTurn` 前从原生会话刷新；在 `StartTurn` 期间到达的 Stop 会等待启动完成，
  只中断已接受的回合；接受前到达的 Stop 会取消暂存，不会启动回合。
- ACP 物化会把回填批次标记为 `Materialization=true`；没有事件的 ACP 会话仍会发送一个空的最终批次，
  并通过持久发件箱发送，以释放 Server 的 priming 门控。

<a name="web-client-srcappsclient"></a>

### Web 客户端（`src/apps/client`）

- React/TypeScript 集成客户端以随项目维护的 DeepSeek Harness Web `0.3.0-rc.3` 外壳为基础，包含 28 个浏览器包和一个 Vite 外壳。
  构建产物从 `plugins/<id>/` 提供各个包（含各包独立的代码分块），从 `shell/` 提供外壳；成品运行时不需要 Vite 构建步骤或 Node 运行环境。
- `aw.services` 将 Waystation 的能力接入原版外壳，实现 DSH 0.3 客户端接口约定：会话、历史加载状态与延迟消费「加载更早内容」、
  待提交消息的附件、会话状态与阅读、远程事件流、会话级 Cordis 上下文、主机、审批、队列、附件、账号、模型与权限选择，以及主机监控。
  入口模块只是轻量的组合层，服务实现位于 `src/apps/client/src/aw-services/` 下按职责拆分的模块；插槽注册使用原版
  `slots.inject` 生命周期（优先使用；不可用时回退到有界重试，并带 15 秒看门狗和卸载清理），不再使用长时间重试定时器；
  插槽延迟注册失败会与插槽缺失超时分开报告。
- 账号设置对话框提供 Web Push 启用/停用开关（不支持、已拒绝、服务端未启用、已启用、已停用和错误状态）。
  会话搜索调用 `GET /api/v1/sessions`，支持取消和短时页面缓存；活动会话通过 `pushState`/`replaceState`/`popstate`
  与 `/s/<id>` 同步，并规范化旧别名。浏览器前进或后退会取消旧查询，即使目标已经选中。对于选择变化，只有 2 秒意图窗口内
  的侧边栏会话/工作区控件操作才会取代待处理的深链。用户主动新建草稿会取消正在打开的深链并清理 `/s/<id>`；选择被清空时不会写入会话 URL。
  对话框支持焦点陷阱、Escape 关闭和焦点恢复；文件路径和主机行可用键盘操作。
- 只要选中了临时草稿，路线同步就会把陈旧的 `/s/<上一会话>` URL 替换为 `/`；草稿激活时
  popstate 到 `/` 会保留草稿而不调用 `clearMain`。Harness/模型选择器通过 `picker-history.ts`
  协调其同 URL 历史条目和 `history.back()` 周围的短暂（1.5 秒）回退窗口；选择器条目激活或正在回退期间，
  路线同步会忽略 popstate；选择器在 UI 关闭、返回、路由变化或卸载时释放条目守卫，并在被抑制的
  popstate 后清除回退窗口。这样关闭选择器（包括 Apply/Cancel）时不会在新建草稿背后重新打开上一会话。
- 会话切换守卫（`src/apps/client/src/aw-services/session-transition-guard.ts`，由 `installSessionTransitionGuard` 安装）
  拦截已知新建会话控件（`新建会话`、`新会话`、`new session`/`chat`/`conversation` 及工作区行变体）、
  侧边栏会话树行（`[data-row-key^="session:"]`，跳过已选行以及操作菜单或按钮等行内控件上的点击，并从行 key 取得已知目标 ID），
  以及搜索结果会话行（带 `searchResult` 类且无 row key 的 `role="treeitem"`，不暴露目标 ID）。
  它先绘制带提示药丸的全屏点击阻断守卫（新建会话显示 `正在打开新会话… / Opening a new session…`，切换显示
  `正在切换会话… / Switching session…`），模糊旧输入区/IME 焦点，并在两帧后重放原点击。守卫在同步 React/DOM 切换期间
  阻止点击落到仍可见的旧页面（包括文件下载卡片），并在活动 `[data-conversation-session]` 变化后清除。
  新建会话与侧边栏目标 4 秒兜底；搜索结果切换还会在结果行消失（例如选择当前会话关闭搜索）或 1.5 秒后清除。
  该时序/竞态问题并非 Android 专属，但在较慢 Android WebView 上更容易触发。
- 认证恢复为三态：只有确认的 401/403（或缺少凭据）才算认证拒绝；网络失败、超时、5xx 和 429 会让会话保持“未验证”并返回可重试的
  `auth_unverified`，不会跳转登录页。认证 HTTP 探测和刷新各限时 8 秒，认证恢复校验（`ensureAuth` + `me`）有一个 8 秒总期限；连接准备（`beforeConnect` 和设备身份）只有一个 20 秒总期限，
  失败的初始/建连前连接从 1 秒到 30 秒退避重试。每个 401 周期只发一次刷新 POST，其结果复用 1 秒；并发 `connect()`
  加入临时恢复时返回可重试的 `reconnect_pending`，除非调用方传入 `retryNow`（用户主动的 `createSession` 会传入）。
  恢复重连失败或套接字连接超时会关闭旧套接字并布防临时重试退避。启动认证（15 秒）和启动脚本/模块加载（20 秒）超时后会显示致命错误/重试面板。致命的认证和协议错误会停止重连循环；
  每个 401 周期执行一次单飞认证刷新；终态未授权会跳转登录，协议不匹配视为终态。临时的 1008 关闭（限流、慢消费者）仍会退避重连。
  `aw.services` 负责套接字唤醒，`aw-v2-sessions` 只刷新 REST 目录：短暂隐藏不会打扰健康连接；隐藏至少 60 秒可能会强制替换连接；
  `online` 事件只在离线时唤醒连接，bfcache 的 `pageshow` 恢复会强制唤醒；在隐藏标签页中首次打开的页面会记录隐藏时间戳。
- 流式渲染缓存折叠后的视图模型，把瞬时增量合并到 33 ms，并用内容哈希而不是整窗字符串化来识别条目。
  `fold` 会把流式 delta 消息重新归属到其持久结算回合，仅在临时流式 ID 未结算时采用拆分的 `part0`，为 `part1` 创建独立分段，
  迁移尝试记录并丢弃被清空的隐式脚手架回合。
  默认把保留的较早历史限制为 50,000 个事件（`UNLIMITED_EARLIER_EVENTS` 可取消限制）；服务层用户文案提供中英文。
- 客户端通过 `/api/file` 支撑的已认证文件预览打开 `dsh-resource://file/...` 资源、文件引用按钮和行内文件路径。相对路径以会话工作区为基准解析，
  并提供下载功能。桌面和 Android 外壳拦截外部 HTTP(S) 链接，交给 Tauri 的 opener 插件执行 `open_url` 命令（远程页面的调用权限仅限
  `http://` 和 `https://`）；Web 客户端则在新浏览器标签页打开。
- 工作区跨 Harness 按规范化后的工作目录对会话分组（Windows 扩展长度路径的 `\\?\` 前缀形式会转换为普通路径），
  用上报该路径的主机标注工作区标题；若路径由多台主机共享，则列出所有主机。
- `src/packages/client-core` 包含 WTP v2 事件日志、折叠逻辑、同步控制器和套接字，以及与桌面外壳共用的平台能力接口，不依赖 React。
- 客户端由 Server 的源站提供，因此 API、WebSocket、登录和资源 URL 均为同源。

<a name="shells"></a>

### 外壳

- `src/apps/shell-desktop` 是供 Windows/macOS 桌面应用使用的 Tauri 2 项目。安装包将 Go Connector 声明为 `externalBin` 伴随进程，
  由 Rust 宿主启动并监控（见 `src-tauri/src/lib.rs` 的 `start_connector`）。内容 WebView 的顶层导航被限制在已配置的服务器源站、
  连接页明确授权的源站或本地应用页面；外部 HTTP(S) 链接通过 opener 插件打开。两种外壳还会检查已提交的页面加载，把不允许的
  顶层页面替换为本地连接页。由于 wry 不会在提交前报告所有导航（尤其是 POST 307/308 重定向），被拒绝的请求可能在替换前
  已经开始或短暂提交；该守卫属于纵深防御，安全边界仍是远程能力的 ACL。监控线程仅在内容 WebView 位于已配置服务器的
  已登录工作区时启动 Connector。只有外壳自有的配对记录（`connector-pairing.json`）指明该服务器、
  且 Connector 状态记录中的令牌属于该源站时才复用已存令牌；
  全新机器可在该源站上自动配对，而缺少匹配记录的令牌或属于另一服务器的记录会阻止自动启动，直到显式重连或重新配对。
  监控线程使用封顶指数退避（12 秒到 120 秒）重试启动失败，在生成配对码前检查 sidecar 是否可用，配对码请求使用
  15 秒总超时/10 秒连接超时。监控重试、启动和手动重连共享串行化的尝试守卫，因此不会并发生成两个配对码或启动两个 sidecar
  （监控线程在竞争时跳过，手动重试收到“已在进行中”错误）。退出时持久化服务器地址要求已配置服务器 URL，
  并忽略 login、register、portal、`/api/`、`/auth/`、资源、`/sw` 和本地页面，因此已退出登录的页面绝不会被重新保存为服务器。
  它在退出登录时停止 Connector；更改服务器会停止 Connector，并要求显式重连或重新配对。
  本地设置页的 **本机 Connector** 面板可查看状态和重新连接；
  Unix 风格主机上设置和配对文件以 0600 写入，Windows 依赖按用户隔离的应用配置目录 ACL。
- Android 构建使用同一个 Tauri 项目，但将 `externalBin` 设为空列表，不带 Connector 伴随进程，仅用于查看和控制。
  应用从本地连接页面启动，再加载所配置 Server 的 Web 客户端。Android 生成的清单和网络安全配置默认禁用明文传输，
  Tauri 导航插件钩子在 Android 上执行与桌面相同的顶层导航允许列表（仅已配置/授权的服务器源站和内置本地页面），
  上述已提交页面的回退同样适用。Android OAuth 回调持久化到应用私有的 `SharedPreferences`，待投递有效期 10 分钟，
  使用同步 `commit()`，清除启动 Intent 数据并保留最多 8 个、有效期 24 小时的已消费 SHA-256 指纹集合。
  投递使用每次交接令牌、独立的 2 秒看门狗和 1.5 秒探测回退，等待本地连接页加载完成，
  只匹配 `http://tauri.localhost/connect.html`（80 端口）或 `tauri://localhost/connect.html`，
  并只在页面确认 `ok`/`reload` 后清除待投递回执。每次 OAuth 回调（成功、无效或已取消）都会取代之前的回调/兑换和待处理导航；
  注册、Google 和登录异步链在每次 await 后重新检查导航序号。原生 Google 登录在 `remember_server`、`sign_in` 和令牌兑换之间保持单飞，
  浏览器回退仅用于当前尝试。退出时持久化服务器地址只在桌面端执行
  （Android 在 Exit 时避免调用 `Webview::url()`，而从连接页记录受信源站）。
  仅允许 `localhost`、`127.0.0.1`（不含 `::1` 等其他环回写法）和应用内置页面的本地资源源站 `tauri.localhost` 使用 `http://`；
  连接页只接受 `localhost`/`127.0.0.1` 的 `http://`，局域网服务器必须使用 HTTPS，未写协议的局域网主机默认补全为 https。
- 两种外壳都是可选的。浏览器本身就是一个完整的客户端。

<a name="harness-model-native-stores-and-drivers"></a>

## Harness 模型：原生存储与驱动

*Harness* 和*驱动*指不同的层：

- **原生存储（Native Store）**是真正保存智能体会话的目录或数据库：Claude Code 用 `~/.claude`，Codex 用 `~/.codex`，
  DeepSeek Harness 用 `~/.dsh`。该存储的文件解析器是会话身份、标题、工作目录、有序历史和事件转换的权威来源。
- **Harness** 是每个原生存储唯一的对外标识。它出现在主机的 Harness 列表里，拥有会话 ID，并提供合并后的能力列表。
- **驱动（driver）**是绑定到该 Harness 的执行通道，可以是原生 CLI 或 app-server、ACP 封装、DSH Web 或 DSH Desktop 桥接。
  驱动不会独立发布自己的 Harness 或会话记录。

```text
Claude Native Store (~/.claude)
  ├── native Claude CLI/app-server driver ── history, create, send, selection,
  │                                             approvals, attachments, resume
  └── Claude ACP driver (name maps to "claude") ─ create, send, approve,
                                                    attachments, resume
        ↓ resolved by Connector Harness Resolver
  Claude Code Harness (capabilities = union of bound drivers)
```

Connector 在发布扫描快照前应用以下规则：

1. **Harness 归并：每个原生存储只有一个 Harness。** 如果 ACP 智能体配置的名称映射到某个原生系列（`claude`、`codex`、`dsh` 或常用别名），
   就将它绑定到该系列的原生 Harness。它的独立 ACP 描述条目会从主机目录移除，能力并入原生描述（取并集，保持配置修订号稳定）。
   没有文件型原生 Harness 的 ACP 智能体（例如独立的 Gemini ACP 智能体）仍以单独的 ACP Harness 显示。
2. **会话归并：每个原生会话只有一条记录。** 对于完成绑定的系列，由原生文件解析器负责发现会话；扫描时丢弃该系列的 ACP 会话列表，
   将实时 ACP 快照归并到原生 Harness 和原生会话 ID 下，记录方言为 `acp`。一旦有序的原生文件投影可用，就替换该方言，因此 Server 不会收到第二个 ACP 会话 ID。
3. **取能力并集。** Harness 描述会公布任一绑定驱动提供的能力（`discover`、`read`、`tail`、`create`、`send`、`interrupt`、
   `approve`、`catalog`、`selection`、`attachments`、`resume`、`steer`，以及桌面宿主中的 Codex 驱动所提供的 `desktop_host`）。
   能力不是根据名称推断的；每个驱动的描述来自它的探测或握手。
4. **驱动路由。** 按能力和会话状态派发命令：
   - 创建会话使用原生驱动。创建 Claude 会话时，仅当命令尚未交付就因不可用或不受支持而失败，才可回退到绑定的 ACP 驱动；如果请求包含
     ACP 驱动无法满足的模型、推理强度或权限选择，则不能回退。Codex 和 DSH 的创建在相同的“尚未交付”条件下可回退到绑定的
     ACP 驱动，并保留原生能力集合用于回退判断。创建 DSH 会话时，如果请求带有选择项或附件，或无界面控制不可用，
     则使用 DSH Web 控制器；否则使用原生 CLI；
   - 历史和事件投影优先使用原生文件解析器；
   - 方言为 `acp` 的会话、正在执行的提示词由 ACP 管理的会话，或原生控制路径不可用的 Claude 会话，其发送和中断操作路由到 ACP 驱动；
     正在运行的 ACP 回合也由该驱动处理中断和审批；
   - ACP 权限通知与结果中的会话 ID 会被改写为规范会话 ID；
   - 可能已经产生副作用的失败（`session_busy`、协议错误、超时）不会触发回退，以免重复发送提示词。
5. **Server 状态收敛。** 完整的 Harness 快照会禁用该主机上不在当前有效集合中的所有 Harness，因此升级后旧的 ACP 封装描述条目会从选择器中消失。

<a name="native-event-projection"></a>

### 原生事件投影

原生存储解析器决定规范事件流；执行驱动只运行回合和报告控制状态。解析器根据稳定的原生行标识生成确定性的事件 ID，保留原生回合顺序，
并在原生日志没有边界（如旧版 Codex 日志和 ACP）时合成规范的 `turn/start`/`turn/end` 事件。DSH v4 显式记录 `turn/start` 和 `turn/end`：
转换器将 DSH 的 `TurnEndReason` 联合类型映射到规范的 `completed`/`aborted`/`interrupted`/`error`/`max_tokens` 原因，
保留模型回合失败时可读的错误消息（如 `429 RATE_LIMIT`），并为没有真人用户消息的合成续接开启新回合。扫描过程中，正在运行的原生回合保持打开状态。
Codex rollout 或 SQLite `thread_turns` 标记会变成显式原生回合边界，保留 interrupted/aborted 与 failed 结果，进行中的运行回合保持打开。

DSH 实时流从持久回合键推导临时 `assistant/delta` 步骤 ID：回合由带原生回合号的 `turn_start` 边界开启时使用
`native-turn:<n>`，否则回退到位置式 `turn:<n>`。因此临时 delta 与持久的 `step/start` 和助手结算 ID 一致，
避免完成回合折叠时出现幽灵步骤和隐藏最终答复；受影响的既有 DSH 窗口会被重新物化并丢弃过期临时 delta。

Codex rollout 的 `event_msg` `task_started`、`task_complete`、`turn_aborted` 标记（带 `turn_id` 及开始/完成时间戳）和条目的
`turn_id` 是权威来源；SQLite 历史回退读取 `thread_turns` 与 `thread_items.turn_id`。转换器为每个原生回合输出显式
`turn/start`/`turn/end`，把 interrupted/aborted 结果映射为 `aborted`、failed 映射为 `error`，进行中的运行回合保持打开；
同一个原生回合内记录的引导消息保留为该回合的额外用户输入，不会开启新回合。
仅在缺少回合元数据时回退到旧版位置折叠。因此被中断的用户回合不会与之后的自动化或心跳运行合并为一个超长回合。

顶层 rollout `response_item` 中以 `<external_automation_run` 或 `<heartbeat` 开头的用户消息会捕获为
`automation_input` 条目，仅携带自动化名称/ID 元数据（`Automation:`、`Automation ID:` 或 `<automation_id>`），
原始指令不存储也不渲染。转换器在助手/工具事件前输出标记为 `自动化任务：<干净线程名>` 的用户/消息输入气泡，
依次回退到 `automationName`、`automationId`、`自动化任务`，并在该回合已有真实 `UserMessage` 时跳过。

Codex 显示清理会移除助手文本中任意位置（开头、结尾、嵌入或多个，大小写不敏感）的完整 `<heartbeat>...</heartbeat>` 块，
保留周围报告文本且不会重复附加内嵌消息；若只剩心跳块，则提取其中的 `<message>` 文本（没有消息时丢弃该条目），
字面量或未闭合的 `<heartbeat` 文本会原样保留。随后按配对花括号和带引号字符串规则剥离 `::inbox-item{...}` 提示指令，
并在 rollout 与 SQLite 两条路径过滤合成用户提示词
（`<external_automation_run>`、`<heartbeat>`、`<turn_aborted>` 及环境/技能/权限块）。只有开头带 Codex 附件前言，且有单独一行
`## My request:` 时才提取请求正文（兼容 LF/CRLF）；普通 Markdown 中的同名标题保持不变。自动化会话仍作为带干净标题和消息文本的
对话显示，不并入用户聊天；自动化输入会以带标签的输入气泡显示在助手/工具事件之前。扫描摘要、SQLite 发现和 SQLite 历史在原始标题为空、为心跳/自动化提示词或通用 `Codex session …`
回退时，使用 `state_5.sqlite` 的 `threads.name`（或非合成的 `first_user_message`），同时保留正常标题。

Connector 的 SQLite 缓存存储解析后每个条目的内容哈希、修订号和顺序号。全量重建 DSH 缓存时，未变化条目沿用原修订号，但不沿用原顺序号：
保留新分配的顺序号，使新插入的回合边界和生成条目排在其划分的事件之前，避免把续接回合折叠进上一回合。
对 Codex 还持久化会话的 `native_turns_json` 与条目的 `turn_id`；一次性的 `native-turns-titles-automation-v2` 规范化会清除
Codex 缓存的偏移与条目，使既有会话（包括自动化输入）被重新解析并按需刷新或重新物化。

DSH 可以在发送首条提示词之前持久化普通会话。当可读的受支持原生日志只有已知的初始化或选择记录时，Connector 报告
`dsh_blank`。存在已接收的输入、命令、回合、显式标题或不认识的事件时保持可见；日志缺失或读失败不能作为草稿为空的证据。
除非 AW 还保留对话事件或进行中、可重试的队列工作，Server 会在分页前将确认的空草稿从列表和元数据搜索中排除，不删除、
不归档，也不改变其直接地址。Connector 升级后会在首次扫描时重新分类现有草稿；检测到真实活动后，同一条会话重新可见。
无显式标题的 DSH 会话优先使用首条提示词，无法取得时使用去掉 `session-` 前缀的短 ID。

DSH Web 是 DSH 原生存储可选的环回驱动。它用 `web.log` 中的 DSH Web 启动令牌换取 API Cookie，通过 0.3 的 `models/catalog`
Remote 读取模型目录（较旧主机回退到 `session/modelCatalog` 端点），并使用 DSH Web 会话控制器处理提示词、引导（`session/prompt`，
`mode=steer`）和附件。请求需要选择模型或推理强度、附带附件，或无界面控制不可用时，也使用该控制器创建会话；驱动还会应答发出审批和提问通知的事件流瀑布。
稳定的客户端消息 ID 会作为提示词的 `requestId` 传入，这是 DSH Web 原生的去重键，因此重新交付同一条排队的提示词不会启动第二个回合。
UUID 形式的请求 ID 原样使用；其他稳定 ID（例如队列的 `req_...`）确定性地映射为 UUIDv5，而不是新的随机 UUID。
发送提示词前会持久化 DSH Web 所有权；当 DSH Web 暂时不可用时，已归 Web 所有的会话会失败关闭，不回退到 CLI 或桥接。
主动配置 DSH Desktop 桥接后，对于尚未归 DSH Web 所有的会话，由桥接而非 CLI 负责 DSH 提示词；如果已配置的桥接失败，不会静默回退到另一个写入方。
桥接优先使用稳定的客户端消息 ID 作为去重键；它通过协议 2.x 的 `interruptSession` RPC（携带平台会话 ID 和原生会话 ID）支持 Stop，
已接受的桥接回合保持进行中，直到原生会话稳定或 30 分钟超时。

DSH 事件 ID 由原生回合和条目身份派生，因此重新扫描或缓存重排不会改变已发布事件的标识。扫描器识别
`session.vN.jsonl` 和 `session.vN.jsonl.zstd`；已知但无法解析的版本（例如未来的 v5）由 `doctor` 报告，
而不是被当作缺失会话；扫描或遍历错误会保留之前的会话状态，不再伪造缺失行。
Claude Code 采用同样的方式：用户回合锚定到对话记录条目 ID，步骤锚定到原生 `message.id`；
ACP 使用会话更新中可选的 `messageId`、工具的 `toolCallId` 和按内容寻址的 raw 条目 ID。
省略消息 ID 的 ACP 智能体保留会话范围内的位置回退方案。拆分后的助手结算让 `:part0` 使用独立事件 ID，
而 `MessageId` 保持逻辑流式消息身份（后续分段使用各自的分段 ID），使第一部分可以就地结算实时气泡。
ACP 持久事件先于流式 delta 入队。带原生 `messageId` 的分块可以采用/重键当前的位置消息或被工具调用挂起的位置分段，并合并为
一个身份已锁定的条目；工具边界之后到达的无 ID 分块会在工具之后开启新的位置条目以保持事件顺序，不会并回工具前条目。
只有身份已锁定的助手消息才输出流式 delta，因此稍后到达的 `messageId` 可以开始流式输出且不会留下重复的部分气泡。
ACP 完成结果的 `LastMessage` 会在重键后从活动提示词当前的用户条目开始计算。提示词运行期间，尚未锁定身份的 ACP 助手结算会跨工具调用
边界暂扣（实时工具事件仍会发布），只在身份/回合边界最终确定，使被挂起的位置分段可以在不截断、不拆分消息的情况下重键。
源顺序号和数字回合/步骤索引保持不变。
当 Connector 更换事件 ID 方案时，如果某个重放事件的 `(type, source_ordinal)` 已以另一个 `event_id` 存在，
Server 会忽略该重放事件，以保留的行为准，不会追加重复的边界或消息；真正新的原生位置仍会追加。

会话身份由规范 Harness ID 和原生会话 ID 确定，两者相同即为同一会话。没有按会话协调执行方竞争的表，也没有重复的侧边栏条目。
同一个归并机制也处理 CLI 和 Web 的关系：以 CLI 或文件为后端的 Harness 仍是唯一的 Harness，ACP 或 Web 通道作为驱动补充能力，
并在需要时接管执行。

<a name="migrating-existing-acp-claude-sessions"></a>

### 迁移现有的 Claude ACP 会话

以前同时公开 `Claude Code` 和 `Claude Code (ACP)` 的部署会在 ACP 会话 ID 下保留历史记录。迁移采用显式的增量方式：

- 迁移脚本 `024_session_aliases.sql` 添加 `session_aliases(old_session_id, user_id, canonical_session_id)`；
- 当规范原生会话到达时，Server 将旧 ACP 记录的队列记录、附件、命令、文件和选择项元数据移到规范记录上，归档旧 ACP 记录，并将旧 ID 记为别名；
- **不复制**旧的对话记录。原事件、回合和消息的 ID 由已废弃的 ACP 会话身份派生，重放时会与规范 ID 冲突。规范日志窗口会重置，
  打开会话时由 Connector 根据原生文件重新生成对话记录；队列和附件元数据通过别名或迁移原样保留；
- Harness 状态收敛会禁用旧的 ACP Harness；
- REST、实时协议、队列和命令入口都会解析别名；Web 客户端会解析 `/s/<legacy-id>` 深度链接中的别名，并将 URL 改写为规范 ID；
- `session_aliases` 让旧书签和已打开的标签页继续可用，同时避免在会话列表中保留重复记录。

<a name="realtime-protocol-wtp-v2"></a>

## 实时协议（WTP v2）

浏览器客户端使用 `waystation.v2` 子协议连接 `GET /api/v1/realtime`，并在第一帧（`auth`）中用会话 Cookie、票据或访问令牌认证。
Connector 使用配对令牌连接 `GET /api/v1/connector/ws`，令牌只放在 `Authorization: Bearer` 请求头中；不接受查询字符串令牌。

浏览器套接字绑定到访问令牌或实时票据声明的设备：凭据声明的设备是权威来源，因此不同的客户端 `auth.device_id` 会被忽略，
  也不会创建客户端设备；不存在的已声明设备会被拒绝（没有设备声明的旧版凭据保留原有的查看器设备创建回退）。实时票据在 60 秒内只能消费一次，
  到期时间只在 WebSocket 认证时检查；已建立的票据认证套接字不会在票据生命周期结束时关闭。
  空闲认证观察器按 `min(30s, 访问令牌到期时间)` 重新校验，重校验期间的临时存储错误会保持连接打开，而不是报告凭据过期。

客户端帧：`auth`、`subscribe`、`unsubscribe`、`ack`、`fetch`、`command`、`ping`。

Server 帧：`hello`、`snapshot`、`events`、`transient_delta`、`fetch_result`、`command_result`、`runtime`、`queue`、`resync`、`error`、`pong`。

命令包括 `create_session`、`send_message`（`queue` 或 `steer` 模式）、`interrupt_session`、`respond_notice` 和 `update_selection`。
每条命令都带有客户端提供的 `command_id`，使交付具有幂等性。命令帧还包含 `session_id`、`host_id`、`harness_id` 和 `client_message_id`；
持久化队列使用客户端消息 ID 将提示词与界面中乐观显示的条目关联起来。

Server 在 `hello` 中公布协议能力：`events.v2`、`snapshot.v2`、`fetch.v2`、`ack.v2`、`runtime.v2`、`backfill.v2`、`command.v2`、
`session.selection`、`notice.v2`，以及启用持久化队列时的 `queue.v2` 和 `steer`。`GET /api/v1/meta` 返回相同的列表，
另外带上传输标记 `host.desktop` 和 `connector.wss`。

Connector 在 `hello` 中公布自己的能力：`steer`、`conversation.v2`、`history.relay.v1`、`uninstall.v1`、`host.file.v1`、`host.metrics.v1`、
`host.metrics.details.v1`，以及 `events.materialization.final` 和可选的指标分区能力 `host.metrics.docker`、
`host.metrics.gpu.nvidia`、`host.metrics.gpu.ascend` 和 `host.metrics.gpu.dcu`。

### 订阅顺序与背压

- 订阅在读取并发送初始快照或重放期间以非激活状态注册。实时广播追加到有界待发缓冲（256 帧或 2 MiB），
  不会等待套接字，因此慢订阅者不会阻塞事件接收；缓冲溢出会以策略违规状态关闭该连接，让客户端重连并重新同步，
  而不是静默漏掉事件。
- 订阅处理程序先发送快照/重放以及非时间线的 `runtime`/`queue` 帧，然后原子激活订阅并按顺序刷新待发帧。
  处于快照/重放水位线及以下的事件会被过滤，因此实时广播不会重复或越过初始内容。
- 出站事件帧同时按事件数量和由 `WAYSTATION_MAX_FRAME_BYTES` 推导的字节预算分块。
- 尾部物化由带按订阅者声明的 priming 门控保护。公布 `events.materialization.final` 的 Connector 只在
  `EventBatch.Final` 时完成，带 10 秒初始/兜底超时（分块到达会延长）和在途看门狗。看门狗在分块仍卡住时到期时，会立即移除门控
  且不进行数据库 I/O，先在内存记录修复义务/epoch，再由有界重试工作线程持久化 `needs_repair`；不会广播未加锁的回退快照。
  旧多分块流仍打开期间会推迟重置/重建和新门控，直到该流以 `Final`（Final-capable）、空闲/静默（旧版）或 Connector 断开结束；
  旧流的分块和 `Final` 不会关闭或清除修复门控，之后修复会重置/物化并发布 `Final` 快照。成功的 `Final` 仅在门控仍存在、epoch 未变且没有待处理看门狗修复时
  清除推测性的 `needs_repair`。已接受的物化请求会重新布防初始超时/generation。没有该能力的旧 Connector
  会在最后一块空闲约两秒后完成。无 relay 的全量回填回退和最后一个
  失败的订阅者都会发布非 pending 快照；释放一个订阅者的声明不会打开另一个订阅者的门控。Connector 重连时，Server 会恢复已订阅会话：
  为空窗口重新布防物化，对健康窗口做尾部对账。
- 当入库或物化报告身份冲突（包括在带作用域的新 ID 下重新描述的开放步骤）时，Server 会标记
  `session_event_coverage.needs_repair`，并立即为活动订阅者重置窗口、请求物化。重放与身份检查只针对已保留事件运行，
  因此物化空窗口不会被误认为重放。
- 每个会话日志写入方（Connector 接收、服务器状态事件、窗口重置/修复和 GC 删除）都从带引用计数的注册表获取按会话锁；
  锁跨提交和广播持有，订阅者会看到严格递增的 seq。`WindowForClient` 在单个可重复读事务中读取会话、覆盖范围、回合索引和事件；
  接收工作线程也不会在生产者入队时退出队列。

<a name="conversation-event-model"></a>

## 对话事件模型

会话的保留窗口是 PostgreSQL 中只追加的事件日志。每个事件包含：

| 字段 | 含义 |
| --- | --- |
| `seq` | 由 Server 为每个会话分配的连续序号 |
| `event_id` | Connector 提供的幂等标识 |
| `ts_unix_ms` | 事件时间戳 |
| `type` | 下列已文档化的事件类型之一 |
| `body` | JSON 负载（传输时使用 protobuf） |
| `turn_id`、`step_id`、`message_id`、`attempt_id`、`call_id`、`client_message_id` | 在各层间传递的对话标识 |
| `source_ordinal` | 原生顺序锚点，用于适配器对账和重新扫描时去重 |
| `synthetic`、`ignorable` | 适配器合成标记和前向兼容标记 |
| `surface` | 呈现层事件的放置方式：追加或替换 |

事件类型：`turn/start`、`turn/end`、`step/start`、`step/end`、`user/message`、`assistant/delta`、`assistant/message`、
`assistant/attempt`、`tool/call`、`tool/result`、`notice_created`、`notice_resolved`、`runtime_state`、`session_meta`、`queue_state` 和
`unknown_native`（适配器无法映射的原生记录所用的可忽略占位符）。

- Connector 事件合成把 `step/end` 排在 `tool/call`、`tool/result` 和 `unknown_native` 条目之后、`turn/end` 之前，
  保证工具是回合最后一项时仍保持工具顺序。
- `turn/end` 携带的原因必须是 `completed`、`aborted`、`interrupted`、`error` 或 `max_tokens` 之一；可选的可读失败消息不包含提示词文本。
- Connector 批量发布事件。Server 校验顺序和 ID，分配 `seq`，然后持久化并分发。客户端重连后从最后应用的 `seq` 恢复；如果游标在保留窗口之外，就收到新的快照；
  如果重放发现日志存在缺口，`resync` 帧会要求客户端重新订阅。
- `session_event_coverage` 记录保留范围、是否已回填到原生历史起点、原生历史锚点。`session_turn_index` 索引已完成的回合，
  让快照和「加载更早内容」每页均以完整回合为边界。
- PostgreSQL 保留最近两个完整回合加一个打开的回合（`WAYSTATION_EVENT_RETAIN_TURNS`）。回合保留规则在接收 `turn/end` 的事务内执行。
- 72 小时无活动的会话会清除整个事件日志，下次打开时再从主机重建。全局存储预算（默认 512 MiB）通过回收最旧且无人订阅的日志来腾出空间；
  该维护任务每 10 分钟运行一次。
- 主机在线时打开空窗口，会触发尾部重建：Server 暂停接收该会话的实时事件，请求 Connector 提供最近的完整回合及当前打开的回合，
  并发送等待中的快照；收到该批事件后，用重建后的窗口替换它。旧版 Connector 若缺少 `history.relay.v1`，则收到全量回填请求。
- 以下情况视为窗口受损：有事件但没有回合元数据；事件引用已被淘汰的回合；已关闭的回合在 `turn/end` 后又收到事件；或当前打开的回合缺少保留范围内与它相邻的最新完整回合。
  当主机 Connector 上线或客户端订阅时，Server 会重置此类窗口并从原生会话重建；`latest_seq` 永不回退。
- `session_event_coverage.needs_repair` 也会记录入库期间检测到的身份/重放冲突；每个会话的修复是单飞的，
  如果物化请求无法送达，该标记会保留到下次重连或订阅。Connector 断开时，主机仍在离线的忙碌会话运行时会在按会话写锁下无条件降级为
  `interrupted`，使用服务器时间并标记 `source='server'`（迁移 `028_session_runtime_source.sql` 增加 `session_runtime.source`）。
  Connector 编写的运行时更新会覆盖由服务器写入的 interrupted 行，不受时钟偏差影响；只要日志没有开放回合，队列就可以派发处于
  `interrupted` 的会话。
- 终止边界 `turn/end` 和 `step/end` 必须引用日志中已保留、或在同一批次中已被接受的开始边界。
  入库守卫会丢弃缺少开始边界的终止事件（以及属于因身份方案冲突而被拒绝的回合/步骤开始的事件）；
  客户端折叠会忽略孤立的终止事件而不是合成空回合；包含孤立结束边界的保留窗口会被视为损坏，并从原生会话重新物化。
- 较早的历史按需从 Connector 的原生会话转发（`history.relay.v1`），Server 从不持久化这部分历史。请求窗口之前内容的 `fetch`
  使用低于实时序列范围的编号直接流式转发，不写入数据库。
- 新会话的序号从 `1,000,000,000,000` 开始，为实时窗口之前转发的历史分页留出空间。
- 不属于对话内容的状态（`queue_state`、`session_meta`、`runtime_state`）也作为持久化事件保存，之后加入的设备可通过同一事件流同步到一致状态。
- 助手实时输出的文本也通过 `transient_delta` 发送，不分配序号，也不持久化。定期的持久化检查点在步骤流式输出期间每 5 秒以 `assistant/delta`
  事件保留相同的文本，重连时便不会丢失消息。

持久化队列为每个会话保存一个由 Server 管理的收件箱；每次发生变更，都追加一条 `queue_state` 事件。参见[持久化发送队列](queue.md)。

<a name="persistence"></a>

## 数据持久化

内嵌迁移脚本创建的 PostgreSQL 表：

| 用途 | 表 |
| --- | --- |
| 账号与认证 | `users`、`devices`、`auth_refresh_tokens`、`email_verifications`、`oauth_identities`、`oauth_link_challenges`、`registration_codes` |
| 审计 | `audit_events`（只追加，按用户限定读取；默认保留 30 天后清理） |
| 主机与配对 | `connectors`、`pairing_codes`、`harnesses` |
| 会话与事件 | `agent_sessions`、`session_events`、`session_turn_index`、`session_event_coverage`、`session_runtime`、`session_view_sync`、`session_files`、`session_aliases` |
| 队列 | `session_queue`、`session_queue_assets` |
| 命令与附件 | `commands`、`attachments` |
| 推送与监控 | `push_subscriptions`、`host_metrics_latest` |

Redis 仅用于在线状态的 TTL 和限流计数器。Redis 不可用不会导致用户数据丢失；Server 会回退到受限的内存限流器，仍可处理请求。
Redis 限流调用 200 ms 超时，失败后熔断 5 秒，将流量交给内存回退。

已应用的迁移记录在 `schema_migrations` 中，并保存内嵌 SQL 的 SHA-256 校验和。启动时获取 PostgreSQL advisory lock，
为没有校验和的旧记录回填，并在已应用迁移的校验和与内嵌文件不一致时拒绝启动。迁移脚本由能识别 PostgreSQL 引号字符串/标识符、
注释和美元引用体的拆分器拆分。迁移 `027_session_event_identity_indexes.sql` 为 `session_events` 增加按回合、步骤、消息和调用 ID
查询已保留身份的复合索引；`029_session_event_source_ordinal_index.sql` 增加 `(session_id, type, source_ordinal)` 索引；
`026_session_window_repair.sql` 增加
`session_event_coverage.needs_repair` 修复标记；`028_session_runtime_source.sql` 增加 `session_runtime.source`
（默认 `connector`，旧的断开 interrupted 行标为 `server`）。

附件存储在 `WAYSTATION_ASSET_DIR` 下的本地磁盘中，使用内容寻址键和签名 URL。如果横向扩展 Server，就需要共享卷，但目前不支持横向扩展。

<a name="single-instance-deployment"></a>

## 单实例部署

实时订阅中心、WebSocket 票据、应用登录交接码和推送去重都在进程内处理，因此 Server 假定只运行一个实例：

- 同一部署的客户端和 Connector 必须连接同一进程；
- 第二个 Server 副本不会共享实时订阅、票据或交接状态，因而不是受支持的配置；
- Redis 不会让实时层变成分布式系统。

请一同备份 PostgreSQL 和资源目录。备份、升级和反向代理指引见[运维](operations.md)。
审计日志存储在 PostgreSQL 中，因此数据库备份会包含它；按 `WAYSTATION_AUDIT_RETENTION`（默认 `720h`，`0` 禁用）定期清理，
目前没有单独的审计导出任务。

<a name="security-boundaries"></a>

## 安全边界

- Server 从不运行智能体进程；Connector 以其操作系统用户的权限运行这些进程。
- Server 只提供配置的 Web 根目录内的普通静态文件，不跟随指向目录外的符号链接。验证邮件将正文与邮件头分开编码，并通过 SMTP 信封指定收件人。
- 主机文件下载按实际读取的字节生成每一块响应，读取量受分块上限约束。
- Connector 只能访问已配置的工作区根目录及所选会话的工作目录，并通过符号链接安全的 `os.Root` 约束强制执行。
  批量文件 stat 请求不带会话 ID，只使用工作区根目录。
- 浏览器会话使用 HttpOnly Cookie；访问令牌是签名 JWT，刷新令牌和 Connector 令牌以哈希形式存储。
- 访问令牌在对应设备被撤销后会被拒绝；v2 WebSocket 认证绑定到令牌或票据声明的设备，凭据设备是权威来源，
  不同的客户端 auth 帧设备会被忽略且不会创建设备，缺失的已声明设备会被拒绝；票据到期只在认证消费时检查。
  已退出登录或 login/portal/API/资源内容 URL 绝不会被持久化为已保存服务器。
- 门户登录/注册与 API 共用限流；限流不会让缓慢或不可用的 Redis 阻塞请求：调用最长 200 ms，失败后回退到内存。
- Connector WebSocket 只通过 `Authorization: Bearer` 认证；推送订阅端点必须是白名单推送服务主机上的 https 地址，且发送前会再次校验并清理无效旧行；
  静态响应带有 `nosniff`、引用策略和不限制脚本的 CSP。
- 桌面内容 WebView 只在已配置（或连接页授权）的服务器源站和本地页面之间导航，其远程 Tauri 能力只授予限定范围的
  `opener:allow-open-url` 以及 Tauri 通知插件注入的 Notification 权限检查/请求/通知命令；
  外壳仅在内容源站与已配置服务器一致时才启动 Connector；已存令牌只在外壳自有的配对记录指明同一服务器、
  且 Connector 状态记录中的令牌属于该源站时才复用。已提交的不允许导航会被替换为本地连接页，但请求可能在替换前已开始或短暂提交
  （例如 wry 的 POST 307/308 重定向），因此导航守卫属于纵深防御，边界是能力/ACL。Connector 自身也会对显式服务器拒绝缺少来源或来源不匹配的
  `state.json` 令牌。Unix 风格主机上设置和配对文件权限为 0600；
  Windows 依赖按用户隔离的应用配置目录 ACL。
- Android 构建禁用除 `localhost`、`127.0.0.1`（不含 `::1` 等其他环回写法）和应用本地 `tauri.localhost` 资源源站外的明文传输，
  连接页要求其他服务器使用 HTTPS。连接页的自动恢复在 IPC 步骤卡住时也会在 12 秒后回退到凭据表单。
- 子智能体和 ACP 进程获得过滤后的环境，不含 `WAYSTATION_*` 变量，避免控制面凭据暴露给提示词或工具。
- Connector 的状态目录含有它的持有者令牌（`state.json`，Unix 风格主机上权限 `0600`）、运行时状态（`status.json`，同样权限）
  和本地索引；Windows 依赖按用户隔离的状态目录 ACL；必须像保护其他凭据一样加以保护。
- 登录门户与客户端同源。单独托管的客户端必须加入 `WAYSTATION_ALLOWED_ORIGINS`。
- 尽力维护的审计日志记录认证、配对、主机、队列、资源、文件下载、推送、会话归档和 WebSocket 命令操作，并按用户限定读取；
  匿名 logout 按 IP 限流且不写审计；超过 `WAYSTATION_AUDIT_RETENTION`（默认 `720h`）的行会被清理。
  它不是完整的安全遥测，没有管理员全局 API，登录失败行（用户为空）不可列出。
- 生产 Docker 部署将 Docker 套接字以**可写**方式挂载到栈内 Connector，使它能在移除主机时删除自身容器。
  这相当于拥有该主机的 root 权限。启用前请阅读[主机监控](monitoring.md)和[安全](security.md)。
  `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` 会禁止远程卸载。

<a name="not-in-scope"></a>

## 不在范围内

- 云托管的智能体或集中式多租户控制平面。
- 统一不同 Harness 的原生会话格式。
- 附件的对象存储（仅使用本地磁盘）。
- Server 多副本部署。
- 对话记录全文搜索：会话搜索只覆盖标题、工作目录、原生会话 ID 和 Harness/主机元数据。
- 审计日志的导出或管理员全局审计视图；审计保留清理已由 `WAYSTATION_AUDIT_RETENTION` 控制。
- DSH Desktop Bridge 的完成/状态订阅 RPC；Stop 调用 `interruptSession`，而回合完成仍依赖原生会话扫描或 30 分钟挂起超时。
- 省略消息 ID 的 ACP 会话更新的原生消息身份；这些条目保留会话范围内的位置 ID。
- 主机文件批量 stat 请求上的会话工作目录；该请求不带会话 ID，范围仅限工作区根目录（下载仍允许所选会话的工作目录）。

<a name="related-documentation"></a>

## 相关文档

- [文档索引](README.zh-CN.md)
- [快速入门](getting-started.md)
- [API 和实时协议](api.md)
- [开发](development.md)
- [贡献指南](../CONTRIBUTING.md)
- [持久化发送队列](queue.md)
- [主机监控](monitoring.md)
- [主机文件](files.md)
- [配置](configuration.md)
- [运维](operations.md)
- [安全](security.md)
- [变更日志](CHANGELOG.zh-CN.md)

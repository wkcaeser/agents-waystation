# 架构

[English](architecture.md) | 简体中文

Agents Waystation 是面向编程智能体的自托管控制平面。智能体继续运行在保存代码仓库、凭据和工具链的机器上；
Server 在这些机器和你用来查看、引导智能体的设备之间转发命令和对话事件。

本页介绍各组件、事件模型和存储边界。逐项请求的详细说明见 [API 和实时协议](api.md)。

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
| 账号与访问 | 登录和验证、与所属账号绑定的主机配对，以及按所有者隔离的会话、命令和文件访问。参见[安全](security.md)和 [API](api.md)。 |
| 主机与 Harness | 原生存储和绑定的执行驱动共同提供合并后的能力与各主机的模型目录。主机详情展示 Connector 能采集的资源监控数据。参见 [Harness 模型](#harness-model-native-stores-and-drivers)和[监控](monitoring.md)。 |
| 会话与对话记录 | Connector 发现原生会话；Server 管理共享的有序事件窗口和已读状态；客户端通过 WTP v2 同步。参见下文各组件及 [API](api.md)。 |
| 智能体命令与协作 | 主机执行已获准的提示词，处理审批和提问，并在声明支持时提供引导功能。Server 管理持久化队列并将命令派发给对应的 Connector。参见[队列行为](queue.md)。 |
| 资源与主机文件 | 附件由 Server 存储；主机文件请求转发给 Connector，由后者在授权路径内处理。客户端可预览和下载受支持的资源。参见[文件](files.md)。 |
| Web 与原生客户端 | 托管的 Web 构建将 DSH 渲染适配到 AW 服务；桌面和 Android 端通过各自的外壳加载托管客户端。参见[客户端功能清单](DSH_WEB_FEATURES.zh-CN.md)和 [DSH Web 升级检查清单](DSH_WEB_UPGRADE_CHECKLIST.zh-CN.md)。 |
| 部署与运维 | 每个部署运行一个 Server、PostgreSQL、可选的 Redis，以及任意数量的已配对 Connector。参见[配置](configuration.md)和[运维](operations.md)。 |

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
  提供相应连接，二者都使用 `waystation.v2` 子协议。
- PostgreSQL 是账号、主机、会话、保留的事件窗口、已读状态、队列记录、命令、附件元数据、会话文件索引和最新主机指标快照的权威数据源。
  Redis 可选，不保存任何持久化的权威数据。
- 为每个会话分配连续的 `seq`，校验并持久化来自 Connector 的事件，再分发给订阅者；打开空窗口时从原生会话生成内容，
  也会识别受损窗口并从原生会话重建。
- 将命令（`session.create`、队列或引导模式的 `session.send`、`session.interrupt`、`notice.respond` 和 `selection.update`）
  派发给对应主机的 Connector，也负责派发持久化队列中的命令。
- 从 `WAYSTATION_WEB_DIR` 提供静态客户端；单节点部署不需要额外的 Web 服务器。

<a name="connector-srcservicesconnector"></a>

### Connector（`src/services/connector`）

- 每台机器安装一个 Go 进程（也可作为桌面应用的伴随进程随包提供），并与一个 Server 配对。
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
- 采集主机资源指标，通过同一条已认证的 WebSocket 按需提供文件数据块；受控机器不开入站端口。

<a name="web-client-srcappsclient"></a>

### Web 客户端（`src/apps/client`）

- React/TypeScript 集成客户端以随项目维护的 DeepSeek Harness Web `0.3.0-rc.3` 外壳为基础，包含 28 个浏览器包和一个 Vite 外壳。
  构建产物从 `plugins/<id>/` 提供各个包（含各包独立的代码分块），从 `shell/` 提供外壳；成品运行时不需要 Vite 构建步骤或 Node 运行环境。
- `aw.services` 将 Waystation 的能力接入原版外壳，实现 DSH 0.3 客户端接口约定：会话、历史加载状态与延迟消费「加载更早内容」、
  待提交消息的附件、会话状态与阅读、远程事件流、会话级 Cordis 上下文、主机、审批、队列、附件、账号、模型与权限选择，以及主机监控。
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
  由 Rust 宿主启动并监控（见 `src-tauri/src/lib.rs` 的 `start_connector`）。当内容 WebView 进入已登录的 Server 页面时，监控线程启动
  Connector；退出登录时停止。将窗口关闭到托盘不会停止 Connector。本地设置页的 **本机 Connector** 面板可查看状态和重新连接。
- Android 构建使用同一个 Tauri 项目，但将 `externalBin` 设为空列表，不带 Connector 伴随进程，仅用于查看和控制。
  应用从本地连接页面启动，再加载所配置 Server 的 Web 客户端。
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
     ACP 驱动无法满足的模型、推理强度或权限选择，则不能回退。创建 DSH 会话时，如果请求带有选择项或附件，或无界面控制不可用，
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
并在原生日志没有边界（如 Codex 和 ACP）时合成规范的 `turn/start`/`turn/end` 事件。DSH v4 显式记录 `turn/start` 和 `turn/end`：
转换器将 DSH 的 `TurnEndReason` 联合类型映射到规范的 `completed`/`aborted`/`interrupted`/`error`/`max_tokens` 原因，
保留模型回合失败时可读的错误消息（如 `429 RATE_LIMIT`），并为没有真人用户消息的合成续接开启新回合。扫描过程中，正在运行的原生回合保持打开状态。

Connector 的 SQLite 缓存存储解析后每个条目的内容哈希、修订号和顺序号。全量重建 DSH 缓存时，未变化条目沿用原修订号，但不沿用原顺序号：
保留新分配的顺序号，使新插入的回合边界和生成条目排在其划分的事件之前，避免把续接回合折叠进上一回合。

DSH Web 是 DSH 原生存储可选的环回驱动。它用 `web.log` 中的 DSH Web 启动令牌换取 API Cookie，通过 0.3 的 `models/catalog`
Remote 读取模型目录（较旧主机回退到 `session/modelCatalog` 端点），并使用 DSH Web 会话控制器处理提示词、引导（`session/prompt`，
`mode=steer`）和附件。请求需要选择模型或推理强度、附带附件，或无界面控制不可用时，也使用该控制器创建会话；驱动还会应答发出审批和提问通知的事件流瀑布。
稳定的客户端消息 ID 会作为提示词的 `requestId` 传入，这是 DSH Web 原生的去重键，因此重新交付同一条排队的提示词不会启动第二个回合。
主动配置 DSH Desktop 桥接后，由桥接而非 CLI 负责 DSH 提示词；如果已配置的桥接失败，不会静默回退到另一个写入方。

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
Connector 使用配对令牌连接 `GET /api/v1/connector/ws`。

客户端帧：`auth`、`subscribe`、`unsubscribe`、`ack`、`fetch`、`command`、`ping`。

Server 帧：`hello`、`snapshot`、`events`、`transient_delta`、`fetch_result`、`command_result`、`runtime`、`queue`、`resync`、`error`、`pong`。

命令包括 `create_session`、`send_message`（`queue` 或 `steer` 模式）、`interrupt_session`、`respond_notice` 和 `update_selection`。
每条命令都带有客户端提供的 `command_id`，使交付具有幂等性。命令帧还包含 `session_id`、`host_id`、`harness_id` 和 `client_message_id`；
持久化队列使用客户端消息 ID 将提示词与界面中乐观显示的条目关联起来。

Server 在 `hello` 中公布协议能力：`events.v2`、`snapshot.v2`、`fetch.v2`、`ack.v2`、`runtime.v2`、`backfill.v2`、`command.v2`、
`session.selection`、`notice.v2`，以及启用持久化队列时的 `queue.v2` 和 `steer`。`GET /api/v1/meta` 返回相同的列表，
另外带上传输标记 `host.desktop` 和 `connector.wss`。

Connector 在 `hello` 中公布自己的能力：`steer`、`conversation.v2`、`history.relay.v1`、`uninstall.v1`、`host.file.v1`、`host.metrics.v1`、
`host.metrics.details.v1`，以及可选的指标分区能力 `host.metrics.docker`、`host.metrics.gpu.nvidia`、`host.metrics.gpu.ascend` 和 `host.metrics.gpu.dcu`。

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
| 主机与配对 | `connectors`、`pairing_codes`、`harnesses` |
| 会话与事件 | `agent_sessions`、`session_events`、`session_turn_index`、`session_event_coverage`、`session_runtime`、`session_view_sync`、`session_files`、`session_aliases` |
| 队列 | `session_queue`、`session_queue_assets` |
| 命令与附件 | `commands`、`attachments` |
| 推送与监控 | `push_subscriptions`、`host_metrics_latest` |

Redis 仅用于在线状态的 TTL 和限流计数器。Redis 不可用不会导致用户数据丢失；Server 会回退到受限的内存限流器，仍可处理请求。

附件存储在 `WAYSTATION_ASSET_DIR` 下的本地磁盘中，使用内容寻址键和签名 URL。如果横向扩展 Server，就需要共享卷，但目前不支持横向扩展。

<a name="single-instance-deployment"></a>

## 单实例部署

实时订阅中心、WebSocket 票据、应用登录交接码和推送去重都在进程内处理，因此 Server 假定只运行一个实例：

- 同一部署的客户端和 Connector 必须连接同一进程；
- 第二个 Server 副本不会共享实时订阅、票据或交接状态，因而不是受支持的配置；
- Redis 不会让实时层变成分布式系统。

请一同备份 PostgreSQL 和资源目录。备份、升级和反向代理指引见[运维](operations.md)。

<a name="security-boundaries"></a>

## 安全边界

- Server 从不运行智能体进程；Connector 以其操作系统用户的权限运行这些进程。
- Connector 只能访问已配置的工作区根目录及所选会话的工作目录。
- 浏览器会话使用 HttpOnly Cookie；访问令牌和刷新令牌经过签名，刷新令牌和 Connector 令牌以哈希形式存储。
- Connector 的状态目录含有它的持有者令牌（`state.json`，权限 `0600`），必须像保护其他凭据一样加以保护。
- 登录门户与客户端同源。单独托管的客户端必须加入 `WAYSTATION_ALLOWED_ORIGINS`。
- 生产 Docker 部署将 Docker 套接字以**可写**方式挂载到栈内 Connector，使它能在移除主机时删除自身容器。
  这相当于拥有该主机的 root 权限。启用前请阅读[主机监控](monitoring.md)和[安全](security.md)。
  `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` 会禁止远程卸载。

<a name="not-in-scope"></a>

## 不在范围内

- 云托管的智能体或集中式多租户控制平面。
- 统一不同 Harness 的原生会话格式。
- 附件的对象存储（仅使用本地磁盘）。
- Server 多副本部署。

<a name="related-documentation"></a>

## 相关文档

- [API 和实时协议](api.md)
- [持久化发送队列](queue.md)
- [主机监控](monitoring.md)
- [主机文件](files.md)
- [配置](configuration.md)
- [运维](operations.md)
- [安全](security.md)

# 内嵌 DeepSeek Harness Web：当前功能清单

[English](DSH_WEB_FEATURES.md)

Agents Waystation（AW）使用 DeepSeek Harness（DSH）的 Web 渲染器来呈现自己的会话。浏览器既不直连 DSH Host，也不使用机器上安装的 DSH 来渲染应用。[第三方依赖清单](../src/apps/client/vendor/dsh/VERSIONS.json)将当前客户端基线锁定为 **DSH Web `0.3.0-rc.3`**（28 个浏览器包和一个预构建的 Web 外壳）。Connector 的可选 DSH Web 驱动是另一套集成，用于在 Host 上运行会话。更新随 AW 分发的浏览器客户端，不会升级这个驱动，也不会升级 Host 上安装的 DSH。

这是一份随代码维护的功能清单。依赖、插槽、覆盖层、受支持的功能或测试有变动时，请更新对应的表格行和[升级检查清单](DSH_WEB_UPGRADE_CHECKLIST.zh-CN.md)。已交付的变更应写入[变更日志](CHANGELOG.zh-CN.md)。部署和协议的其他部分见[产品架构](architecture.zh-CN.md)。

<a name="how-it-fits-together"></a>

## 整体结构

```mermaid
flowchart LR
    subgraph Build[Build time]
      NPM[Published DSH browser packages and Web shell] --> Mirror[Integrity-checked mirror and ordered patches]
      Mirror --> BuildAW[AW client build and chat glyph overlay]
      AWSrc[AW HTML, gateway shim, and services] --> BuildAW
      BuildAW --> Dist[Static shell, plugin rows, and boot graph]
    end
    subgraph Client[Browser or AW Tauri WebView]
      Shell[DSH Web shell and package loader] --> UI[DSH conversation, sidebar, and settings]
      Shell --> AW[AW service faces, slot content, and browser adapters]
      UI <-->|"slots, stores, scoped services"| AW
    end
    subgraph Backend[Waystation backend and connected hosts]
      Server[AW Server] <--> PG[(PostgreSQL)]
      Server <-->|"Connector protocol"| Connector[AW Connector]
      Connector <--> Agent[Host harness and native session store]
    end
    Dist --> Shell
    AW <-->|"REST and one WTP v2 socket"| Server
```

[镜像脚本](../scripts/vendor-dsh.mjs)校验 tarball 的完整性，记录包和外壳的来源，按顺序重新应用[第三方补丁](../src/apps/client/vendor/dsh/patches/README.md)，并写出最终源码树的 SHA-256 清单 `vendor/dsh/INTEGRITY.json`。[构建脚本](../src/apps/client/build.mjs)对照清单检查依赖图，在构建前离线校验 `INTEGRITY.json` 中每个随项目分发的文件，复制外壳以及各包的入口和分块文件，打包两个 AW 模块，并在 `window.__DSH_BOOT__` 中生成采用相对路径、带修订标识的插件入口及加载批次。Server 从自身源站提供生成的静态客户端。浏览器不下载 npm 包，也不需要 Node 进程。构建会报告首屏 gzip 体积是否满足 2,000,000 字节的预算，涵盖 HTML、外壳和立即加载的插件；生产构建超出预算时以非零状态退出，除非传入 `--allow-budget-overrun`。外壳字体和按需加载的语法规则分块虽一并分发，但不纳入该指标。

<a name="dsh-package-boundaries"></a>

### DSH 包与 AW 的职责边界

| 层 | 实现与 AW 的职责边界 |
| --- | --- |
| 模块和 UI 平台 | 预构建外壳提供平台模块，包括 Cordis 和 store。原版 module-loader、React/DOM/Virtual、slots、primitives、dockkit、renderer、theme 和 locale 包提供 UI 平台。AW 在 [HTML 入口](../src/apps/client/index.html)中提供依赖图、配置数据和兼容性引导代码。 |
| 导航与呈现 | 原版 layout、responsive、context-menu、sidebar、right-sidebar、workspace、session、session-status、shortcuts 和 resources 包负责界面框架与交互。AW 提供工作区和会话数据，并添加品牌和侧边栏内容。原版 `contextMenus` 和 `configForms` 仍由原版组件负责。 |
| 对话 | 原版 conversation、chat、trajectory、approval、tool、attachment、file-upload、file-drag、input-trigger 和 settings 包渲染并布置控件。AW 提供远程数据、策略、覆盖层，以及自定义选择器和通知界面。包列在依赖图中，并不意味着上游的所有功能都可用。 |
| 网关替换 | [AW 兼容层](../src/apps/client/src/aw-dsh-gateway-shim.client.ts)以 `@deepseek-ai/dsh-api-gateway` 模块名提供 `RemoteSnapshotStream`，以保持模块兼容性；其 `apply` 不执行任何操作。实际网关会安装另一个与 AW 冲突的 `remote`。[AW 服务模块](../src/apps/client/src/aw-services.client.ts)提供实际使用的 `sessions`、`workspaces`、`remote`（及其目录选择器、设置、会话、工具结果和会话状态接口）、`connection` 和 `remoteAccess`。 |

<a name="direct-changes-to-upstream-client-behavior"></a>

### 对上游客户端行为的直接改动

| ID | 机制 | 改动及原因 |
| --- | --- | --- |
| V1 | 模块加载器的第三方补丁 [`0001`](../src/apps/client/vendor/dsh/patches/0001-chunk-url-direct-package.patch) | 将包内分块解析为该包 `client.js` 直连 URL 的同级文件，因为 AW 没有上游的 `/??` 合并请求路由。此改动影响立即加载的依赖（包括 React）以及按需加载的文件（例如语法高亮规则）。 |
| V2 | conversation 的第三方补丁 [`0002`](../src/apps/client/vendor/dsh/patches/0002-queue-failed-and-steer-gating.patch) | 在 QueueDock 的失败项上显示失败信息和重试入口。引导（Steer）控件和快速提交路径仅在该会话的 `steeringAvailable` 为真时可用；停止和取消仍由运行、发送状态控制，因此不支持引导的代理也可以停止。 |
| V3 | conversation 的第三方补丁 [`0003`](../src/apps/client/vendor/dsh/patches/0003-aw-composer-placeholder.patch) | 修改中英文占位提示，指向 `+` 图片和文件附件选择器，不再暗示支持 `/` 命令或 `@` 引用。此补丁基于 V2 编写。 |
| V4 | 在 [`running-indicator.mjs`](../src/apps/client/running-indicator.mjs) 中为 chat 包应用构建覆盖层 | 原版 `RunningStatus` 直接渲染其内部的 `RunningWhaleTail`，侧边栏和欢迎区域的品牌插槽无法替换它。构建检查上游的标记，仅将正在推理时显示的装饰性子元素替换为静态 AW 标志（`aria-hidden`）。输出包的修订哈希基于替换结果计算。计时器、实时区域、布局和等待状态的处理仍沿用原版；镜像不变。 |

<a name="aw-service-contracts-and-transcript-data"></a>

### AW 服务约定和对话记录数据

| ID | 功能范围 | AW 提供的功能 |
| --- | --- | --- |
| C1 | 启动与连接 | [HTML 入口](../src/apps/client/index.html)提供 WebView 兼容层、启动诊断与致命错误的回退界面、加载原版 UI 前的认证检查，以及旧分块加载失败时的恢复操作；启动认证超时 15 秒，脚本加载超时 20 秒。[AW 服务](../src/apps/client/src/aw-services.client.ts)在登录时（打开会话前）建立一条共享实时连接，并独占 visibility/online/pageshow 的套接字唤醒；[AW v2 会话模块](../src/apps/client/src/services/aw-v2-sessions.ts)只刷新 REST 目录。[AW HTTP 客户端](../src/apps/client/src/services/aw-client.ts)和[实时客户端](../src/apps/client/src/services/aw-v2-client.ts)处理三态 Cookie 刷新、请求和连接建立：认证 HTTP 探测和刷新各 8 秒，认证恢复校验（`ensureAuth` + `me`）有一个 8 秒总期限，连接准备只有一个 20 秒总期限，失败的初始连接按 1–30 秒退避重试，恢复重连失败或套接字连接超时会关闭旧套接字并布防临时退避；每个 401 周期只发一次刷新 POST 并复用结果 1 秒，临时恢复期间的并发连接返回可重试的 `reconnect_pending`（除非传入 `retryNow`，用户主动新建会话会传入）；账号徽标反映共享套接字的状态。只有确认的认证拒绝才按终态处理：网络、超时、5xx 和 429 刷新失败会保持“未验证”（`auth_unverified`）并重试，终态未授权跳转登录、协议不匹配视为终态，临时的 1008 关闭仍会重连。在隐藏标签页中首次打开的页面会记录隐藏时间戳；短暂隐藏页面不会重置健康连接，隐藏至少 60 秒或离线时的 `online` 事件会唤醒/替换连接，bfcache 的 `pageshow` 恢复会强制唤醒。 |
| C2 | 会话约定 | [AW v2 会话模块](../src/apps/client/src/services/aw-v2-sessions.ts)负责会话列表和接口、将草稿创建为正式会话、选择会话、提交生命周期、停止、保留和会话搜索（`AwV2Sessions.search`，由 REST 搜索端点支撑，带取消处理和短时页面缓存）。保留接口跟踪使用方，并释放不再使用的窗口。[AW 服务适配器](../src/apps/client/src/aw-services.client.ts)为原版对话服务和审批创建与 Cordis 兼容的会话级作用域，并适配 `remote.$stream`、会话事件及状态、已读状态和 `toolResults.watch`。 |
| C3 | 对话记录与历史 | [客户端核心](../src/packages/client-core/src/v2/sync.ts)通过 WTP v2 同步有大小限制的规范事件窗口，其[折叠逻辑](../src/packages/client-core/src/v2/fold.ts)生成视图模型，并把流式 delta 消息重新归属到其持久结算回合、仅在临时流式 ID 未结算时采用拆分的 `part0`、为 `part1` 创建独立分段，并丢弃被清空的隐式脚手架回合。[DSH 映射器](../src/apps/client/src/dsh-mapping/events.ts)将该模型转换为原版轮次和步骤、提示词、助手文本和推理、工具与附件渲染器所需的数据。AW v2 会话模块负责加载较早的分页、延后执行 `consumeOlder` 以及保持视口锚定；较早历史默认最多保留 50,000 个事件（`UNLIMITED_EARLIER_EVENTS` 可取消限制）。流式渲染路径缓存折叠后的视图模型、把瞬时增量合并到 33 ms，并使用条目内容签名。在默认聊天设置下，折叠到最终回复时，中间进度仍保留在工作详情中。 |
| C4 | 输入区、队列和附件 | 原版输入区通过 AW 会话接口提交；草稿和待提交状态让输入区在对应事件到达前就能显示已受理的发送请求。编辑、移除、重试队列项和引导均通过 AW 队列操作完成。内置 Codex、Claude Code、DSH 和 ACP 共用[会话占用检查](../src/apps/client/src/aw-services/session-access.ts)，在任务开始或结束、发生 Codex 写入冲突或重连时刷新。确认正在运行的任务归 Connector 管理后，只保留输入框的常规停止按钮；其他情况下在底部单独报告占用状态，并且只有取得令牌才能确认停止或接管。无法核实外部占用的驱动会显示可能存在的原生未结束回合或未知状态，而不会报告为可用；DSH Web 管理会话时使用其原生只读等待/状态 API 判断可用或占用，并且只能远程停止其跟踪中的任务。外部接管仅限经核实的 Linux 专用 Codex 写入进程。队列确有失败项才显示重试提示；检查和停止都不会自动重发。AW 拦截原版 `+` 控件，打开附件界面共用的多文件选择器。内联上传桥接层和 `remote` 上传接口将原版上传约定适配为 AW 的资源 API；已提交和历史中的资源都会映射成可显示的内容，能发送什么取决于所选代理的能力。输入区 CSS 让选择器适应可用宽度，并隐藏根据部分记录计算、容易让人误以为覆盖整段会话的活动计数；令牌用量仍显示。见[队列指南](queue.md)、[HTML 入口](../src/apps/client/index.html)和 [AW 服务](../src/apps/client/src/aw-services.client.ts)。 |
| C5 | 审批与提问 | AW 在正确的会话作用域内打开原版审批卡片，将操作结果映射为适配器选项和通知修订号，并提供停止按钮和窄屏卡片样式。对于受支持且可作答的 DSH 问题，AW 在自己的提问面板内呈现问题，并发送带修订号的答案载荷，不会将其交给原版的二选一审批卡片。无法解析的问题继续显示等待输入的提醒。见[审批](../src/apps/client/src/services/aw-approvals.ts)和[提问](../src/apps/client/src/services/aw-questions.ts)适配器。 |
| C6 | 设置与语言 | 原版设置界面可编辑由 AW 提供、存于浏览器中的 `ui-conversation` 忙碌时回车行为和 `ui-chat` 的对话记录、折叠、用量与链接偏好。忙碌时回车默认采用 `queue`，回复折叠默认采用 `final`。AW 和原版组件的显示语言均与账号语言偏好（`zh`/`en`）同步，变更后会重新加载页面。见 [AW 服务](../src/apps/client/src/aw-services.client.ts)和[语言工具函数](../src/apps/client/src/i18n.ts)。 |
| C7 | 工作区导航与会话标识 | AW 按规范化的工作目录，将不同 Host 上的会话归入工作区；可通过 Host 筛选和行内徽标查看来源，固定状态仅在当前页面有效。受支持的会话操作仍可用，不支持的工作区登记项编辑不可用。活动会话通过 `pushState`/`replaceState`/`popstate` 与 `/s/<id>` 同步；旧别名会解析到规范会话并用 `replaceState` 改写 URL。待处理的深链只会被 2 秒意图窗口内发生在侧边栏容器中会话/工作区控件上的真实用户手势取代；用户主动新建草稿会取消正在打开的深链并清理 `/s/<id>`，选择被清空时不会写入会话 URL。见 [AW 服务](../src/apps/client/src/aw-services.client.ts)、[路由](../src/apps/client/src/aw-services/route-sync.ts)和[工作区分组](../src/apps/client/src/workspace-groups.ts)。 |

<a name="aw-owned-screens-slots-and-browser-hooks"></a>

### 由 AW 负责的界面、插槽及浏览器钩子

AW 在可用时通过原版 `slots.inject` 生命周期注册插槽内容，否则回退到有界短重试，并带 15 秒看门狗和卸载清理；插槽的延迟注册失败会与插槽缺失超时分开报告，插槽始终未出现时不会留下长时间运行的重试定时器。

| ID | 功能范围 | 入口与行为 |
| --- | --- | --- |
| U1 | 产品标识 | [AW 服务](../src/apps/client/src/aw-services.client.ts)向 `sidebar.brand.mark`、`sidebar.brand.name` 和 `conversation.hero.brand.mark` 注入 AW 品牌标识；[HTML 入口](../src/apps/client/index.html)保留产品标题，构建时加入网站图标。正在推理的标识使用 V4，不通过这些插槽。 |
| U2 | 代理和模型选择 | AW 选择器位于 `conversation.input.left`，`conversation.composer.dock` 显示当前会话使用的代理。新草稿可选择 Host 和代理，并按目标应用之前保存的偏好。已有会话可选择其支持的模型、推理强度和权限。可搜索的模型结果按提供商分组；窄屏在当前面板内显示选项选择器。目录声明支持手动输入时，保留相应文本框。AW 会刷新 Host 目录，无需上游的模型选择包。见[选择界面](../src/apps/client/src/aw-services.client.ts)、[模型选择器工具函数](../src/apps/client/src/model-picker.ts)和 Connector 的[目录实现](../src/services/connector/internal/catalog.go)。 |
| U3 | 侧边栏、Host 和账号 | `sidebar.session.row.trailing` 显示 AW 的代理、Host 和未读徽标。AW 的 Host 面板挂载到侧边栏，提供配对、筛选、Host 管理、指标详情（包括 Host 声明支持的加速器、进程和 Docker 视图），以及指定 Host 的文件入口。`sidebar.footer.action` 提供账号操作和实时连接徽标；`shell.bottom` 显示邮箱验证提醒（也可从账号和 Host 操作流程进入）。浏览器推送使用 [AW 通知](../src/apps/client/src/services/aw-notifications.ts)和 [Service Worker](../src/apps/client/sw.js)；账号设置对话框提供推送启用/停用开关，并显示不支持、已拒绝、服务端未启用、已启用、已停用和错误状态。对话框支持焦点陷阱、Escape 关闭和焦点恢复；文件路径和 Host 行可用键盘操作。见 [AW 服务](../src/apps/client/src/aw-services.client.ts)、[推送设置](../src/apps/client/src/aw-services/push-settings.ts)和 [Host 监控](monitoring.md)。 |
| U4 | 预览、下载与外部链接 | AW 包装 `sidebarRight.openResource`/`openResourceIn` 以处理 `dsh-resource://file/...`，并处理原版 Markdown 的文件按钮和链接 DOM。AW 面板从需认证的 `/api/file` 读取文件，解析相对于会话工作目录的路径，预览文本和图像，把文本滚动到指定行，并提供下载。Host 详情的文件标签页可按绝对路径下载位于已配置工作区根目录内的文件，HTML 也会拦截展示文件的下载操作。外部 HTTP(S) 链接在浏览器的新标签页或窗口打开，或通过 Tauri opener 在系统浏览器打开；同源导航留在应用内。Android 通过系统的另存为流程下载。见 [AW 服务](../src/apps/client/src/aw-services.client.ts)、[HTML 钩子](../src/apps/client/index.html)和 [Host 文件](files.md)。 |
| U5 | 原生外壳 | [连接界面](../src/apps/client/connect.html)、[桌面外壳界面](../src/apps/client/shell.html)和[本地设置页](../src/apps/client/settings.html)是与 Web 应用一并生成的 AW 资源。Windows 和 macOS 可以运行捆绑的 Connector 辅助进程；Android 不含该进程，加载的是同一个 Server URL。[原生应用](../src/apps/shell-desktop/src-tauri/src/lib.rs)和[远程能力配置](../src/apps/shell-desktop/src-tauri/capabilities/remote.json)实现了获准从 WebView 交给原生端处理的操作。顶层导航受守卫，已提交的不允许页面会被替换为本地连接页，但平台重定向（例如 POST 307/308）可能在替换前已开始或短暂提交。Android 会把过早到达的 OAuth 回调持久化到应用私有的 `SharedPreferences`（10 分钟待投递有效期、同步 `commit()`、清除启动 Intent 数据、最多 8 个且有效期 24 小时的已消费 SHA-256 指纹集合），使用每次交接令牌、独立的 2 秒看门狗和 1.5 秒探测回退，只在已加载的精确 `http://tauri.localhost/connect.html`（80 端口）或 `tauri://localhost/connect.html` 就绪后投递，并只在 `ok`/`reload` 后清除待投递回执；每次 OAuth 回调（成功、无效或已取消）都会取代之前的回调/兑换和待处理导航；注册/Google/登录异步链在每次 await 后重新检查导航序号；原生 Google 登录在 `remember_server`、`sign_in` 和令牌兑换之间保持单飞，浏览器回退仅用于当前尝试；自动恢复 12 秒后回退，主动操作凭据卡片会取消它。桌面 Connector 的启动尝试在监控线程、启动和手动重连之间串行化（监控线程在竞争时跳过，手动重试收到“已在进行中”错误）。退出时持久化服务器要求已配置 URL，并拒绝登录/注册/门户/API/auth/资源/sw/本地页面。Android 补丁标记 `AW_SAFE_AREA` / `AW_DOWNLOAD_BRIDGE` 在预期锚点缺失时报告错误。切换服务器、OAuth、托盘和平台注意事项见[桌面端](desktop.md)和 [Android](android.md)。 |

<a name="intentional-gaps-and-upgrade-sensitive-seams"></a>

### 有意留出的功能缺口和升级敏感的集成点

- 完整的上游 API 网关、上游模型选择插件、`ui-commands` 提供的命令面板功能、技能和交付物 UI 包、定时任务、终端，以及原版文档预览标签页都不在此依赖图中。即使随应用分发了 input-trigger 和附件包，AW 也未启用斜杠命令或 `@` 引用。AW 目录选择器接口报告不可用，与 AW 保存的工作目录值和文件预览功能是两回事。部分原版兼容 RPC 同样只返回不可用、空闲或空结果（见 `createRemote` 和 v2 会话约定）。
- 会话文件 API 以及会话和轮次的文件操作辅助函数依然存在，但当前浏览器插件没有注册这些操作。现有 UI 入口是 Host 详情的文件标签页、展示文件的下载和 Markdown 预览；单有 API 不会显示会话文件面板。
- 插槽和合成的服务作用域都是显式依赖。输入区布局、附件、审批布局和停止按钮、Host 面板位置、文件链接和下载所用的 DOM 钩子，依赖原版的选择器或标签。DSH 升级后，即使应用成功启动，这些功能仍可能失效。
- Connector 的 [DSH 桥接路由器](../src/services/connector/internal/dsh_bridge_router.go)和 [DSH Web 事件适配器](../src/services/connector/internal/dsh_web_events.go)独立于浏览器映射器。浏览器启动检查或模拟代理的冒烟测试，无法验证真实 DSH 传输、审批和提问、目录或原生历史记录行为。请按[升级检查清单](DSH_WEB_UPGRADE_CHECKLIST.zh-CN.md)执行适用于所改集成的检查。

# 升级内嵌 DSH Web 客户端

[English](DSH_WEB_UPGRADE_CHECKLIST.md)

升级 DSH Web 版本、重新生成镜像，或更改 AW 与原版组件的集成时，请使用这份清单。下方各 ID 对应[当前功能清单](DSH_WEB_FEATURES.zh-CN.md)。未勾选的项目视为尚未验证；CI 和启动审计仅覆盖其中一部分。

<a name="prepare-the-candidate"></a>

## 准备候选版本

- [ ] 记录旧版和候选版的 DSH Web 版本号以及 AW 的提交。保留一个已知正常的 AW 静态构建产物，以便对比和回滚。确认是否也要更改 Connector 中独立的 DSH Web 驱动或原生外壳。
- [ ] 阅读上游发布说明和迁移说明，对比已发布的浏览器清单与类型，检查启动、包和分块加载、Cordis 服务作用域、插槽、会话保留、数据流、对话记录事件、上传及设置。阅读打过补丁的组件，以及[功能清单](DSH_WEB_FEATURES.zh-CN.md#intentional-gaps-and-upgrade-sensitive-seams)列出的选择器。
- [ ] 在干净的分支或工作树中按[第三方依赖操作流程](../src/apps/client/vendor/dsh/README.md#upgrade--re-mirror-procedure)操作。运行 `node scripts/vendor-dsh.mjs --version <candidate>` 重新生成镜像并按顺序应用补丁。可用 `--out <scratch-dir>` 输出到临时目录供检查，补丁仍会重新应用。遇到第一个无法应用的补丁就暂停升级：基于未经修改的候选输出重写该补丁，重新应用依赖它的补丁，然后重新生成镜像。如果上游已解决某补丁处理的问题，先验证行为等价，再删除补丁。不要手工编辑镜像或生成的静态产物。
- [ ] 审阅重新生成的[第三方依赖清单](../src/apps/client/vendor/dsh/VERSIONS.json)（依赖图是否闭合、平台模块、npm 完整性校验值和外壳哈希值）、保留的所有许可证和字体，以及[构建脚本](../src/apps/client/build.mjs)对包、配置和入口的要求。采用候选版本时，更新默认镜像版本、涉及版本的文档和[第三方声明](../THIRD_PARTY_NOTICES.md)，并检查[浏览器映射器](../src/apps/client/src/dsh-mapping/types.ts)中的 `DSH_VENDOR_VERSION` 和事件类型。
- [ ] 将每个兼容钩子与新版上游的对应实现逐一核对。原版确实提供插槽或服务钩子时，优先使用；否则保留最小且可复现的补丁或构建覆盖层，并测试其确切作用点。此前匹配的选择器或插槽名称，不能单独证明其载荷、作用域或行为没有变化。

<a name="build-and-smoke-tests"></a>

## 构建和冒烟测试

在仓库根目录使用仓库指定的 Node/pnpm 工具链：

```bash
pnpm install --frozen-lockfile
pnpm --filter @waystation/client check
pnpm --filter @waystation/client test
pnpm --filter @waystation/client-core test
pnpm --filter @waystation/client build
pnpm exec playwright install chromium
node scripts/aw-boot-audit.mjs --dist src/apps/client/dist --out /tmp/aw-dsh-audit-desktop --viewport 1440x900
node scripts/aw-boot-audit.mjs --dist src/apps/client/dist --out /tmp/aw-dsh-audit-phone --viewport 390x844
```

- [ ] 检查构建报告：`budgetOk: true`、`firstScreenGzip <= 2000000`、第三方依赖完整性校验通过，以及预期的依赖图条目（当前为 28 个原版包条目，加上 AW 服务和网关兼容层）。验证已复制的外壳和字体、`plugins/<id>/client.js?rev=…`、同级分块，以及跨版本重新加载后的缓存失效。还要确认按需分块能在使用时加载。
- [ ] 审阅两份[启动审计](../scripts/aw-boot-audit.mjs)报告和截图：根节点在渲染后非空、输入区和会话树在对应视口下正确呈现、预期插槽就位、所有条目已启用，且没有致命错误面板、意外启动错误、失败的 HTTP 请求或浏览器页面错误。模拟服务会故意关闭 WTP 套接字；该次运行中的 `v2/connect` 不能说明真实认证、连接或流式传输是否可用。空闲状态审计不覆盖正在推理的标志、接管审批或队列失败。
- [ ] 运行 `make check` 和适用的 [Playwright 集成测试环境](../e2e/README.md)。使用一次性数据库和代理配置：`e2e-stack.sh reset` 会删除测试数据库。升级时运行 `make e2e`；定向复查时显式指定测试文件路径。浏览器测试和模拟冒烟测试无法代替真实 Host 和 Tauri 外壳中的检查。

<a name="feature-by-feature-acceptance"></a>

## 逐项验收功能

验证依据栏给出现有测试或供手工检查的源码入口。列出测试不等于该测试覆盖整行。如果功能涉及语言或响应式断点，请分别用 `zh` 和 `en`，以及桌面和手机布局进行验证。

| 检查项 | 通过条件 | 验证依据或检查方法 |
| --- | --- | --- |
| [ ] V1 · 模块 URL | 立即加载的平台模块正常启用，围栏代码块需要的按需语法规则通过包内同级 URL 加载；有缓存时重新加载，不产生 `/??` 请求、缺失分块或回退渲染。 | 查看启动审计，并在 DevTools 的网络面板检查一个带语法高亮的代码块。 |
| [ ] V2 · 队列失败和引导限制 | 手机上，失败行显示可读的失败原因，并提供重试和移除操作。重试仅重新受理一项。支持引导的运行中会话在输入区和队列均提供引导入口；不支持的会话不能使用这两个入口或快速提交快捷键，但仍提供停止操作。 | [手机队列失败](../e2e/v2/phone-queue-failed.spec.ts)、[引导](../e2e/v2/steer.spec.ts)、[停止操作竞态](../e2e/v2/stop-races.spec.ts)；明确检查代理支持和不支持引导两种情况。 |
| [ ] V3 · 占位提示 | 新会话和已有会话的输入区提示均指向 `+` 和附件，不会提示不受支持的 `/` 命令或 `@` 引用。 | 检查两种语言；附件选择器见[手机输入区](../e2e/v2/composer-mobile.spec.ts)。 |
| [ ] V4 · 正在推理时的品牌标识 | 推理耗时较长且仍在进行时，AW 标志占据原版标志的位置，经过时间计时器和无障碍状态保持正常。手机宽度下不会多出一行或出现溢出；减少动态效果模式下仍易于阅读。等待、空闲、完成和已停止状态保持原版的状态切换，不会显示重复或卡住的标志。构建前，对照候选版 chat 的输出审查这段带检查的覆盖逻辑，并按需调整。 | [运行指示器测试](../e2e/v2/running-indicator.spec.ts)，并在两种主题和等待状态下目视检查。 |
| [ ] C1 · 启动、认证和重连 | 已登录的首页在打开任一会话前建立连接。未登录时打开深层链接会跳转到登录，并在登录后返回。凭据过期后，恢复浏览器或 WebView，再重新加载或打开页面；共享套接字恢复，并同步会话和已读状态，不会出现重复连接或重复发送。被撤销/无效的会话会停止重连并跳转登录，协议不匹配视为终态，临时策略关闭仍会重连；网络、超时、5xx 或 429 的认证刷新失败会让会话保持“未验证”（`auth_unverified`）并重试，而不是退出登录。启动认证（15 秒）、脚本加载（20 秒）、认证 HTTP 探测/刷新（各 8 秒）、认证恢复校验（`ensureAuth` + `me`，8 秒总期限）和连接准备（单个 20 秒期限）超时后进入重试/凭据状态；失败的初始连接按 1 秒到 30 秒重试，恢复重连失败或套接字连接超时会关闭并重连进入临时退避，每个 401 周期只发一次刷新 POST 并缓存结果 1 秒，临时恢复期间的并发连接返回 `reconnect_pending`（除非显式重试，新建会话会传入 `retryNow`）。只有 `aw.services` 负责套接字唤醒：在隐藏标签页中首次打开的页面会记录隐藏时间戳；短暂隐藏不会重置健康连接，隐藏 60 秒以上、离线时的 `online` 事件或 bfcache `pageshow` 会唤醒/替换连接。 | [账号连接](../e2e/v2/account-status.spec.ts)、[多设备](../e2e/v2/multi-device.spec.ts)、[回归测试](../e2e/v2/regressions.spec.ts)、[认证恢复](../src/apps/client/src/services/aw-v2-client.test.ts)、[客户端刷新测试](../src/apps/client/src/services/aw-client.test.ts)、[恢复策略](../src/apps/client/src/aw-services/resume-policy.test.ts)；在真实会话中检查过期和恢复。 |
| [ ] C2 · 会话约定 | 选择草稿后发送，只新增一条正式会话记录，并保留对话记录和选中状态。在活动会话的作用域内执行停止操作。切换会话，确认使用方释放此前保留的历史记录；切回后，状态、工具和已读更新恢复流式传输。会话搜索返回元数据匹配（不搜索对话正文）、排除归档会话，并在取消请求时不会污染缓存。 | [新会话](../e2e/v2/new-session.spec.ts)、[停止操作竞态](../e2e/v2/stop-races.spec.ts)、[较早窗口释放](../e2e/v2/load-earlier-walk.spec.ts)、[会话单元测试](../src/apps/client/src/services/aw-v2-sessions.test.ts)及 [HTTP 搜索测试](../src/apps/client/src/services/aw-client.test.ts)；检查中英文。 |
| [ ] C3 · 对话记录与历史 | 流式提示词、答复、推理以及工具和错误状态按顺序显示。加载更早记录时按完整轮次加载，保持视口位置；记录完整或为空时不显示该入口。超大轮次、重连、合成或续接轮次，以及折叠到最终回复时，均保留正确的用户提示词和轮次边界；流式 delta 消息会重新归属到其持久结算回合，仅在临时流式 ID 未结算时采用拆分的 `part0`，为 `part1` 创建独立分段，并丢弃被清空的隐式脚手架回合。较早历史默认在 50,000 个事件处停止，合并后的流式渲染保持流畅。 | [映射器测试](../src/apps/client/src/dsh-mapping/events.test.ts)、[折叠测试](../src/packages/client-core/src/v2/fold.test.ts)、[长历史记录](../e2e/v2/long-history.spec.ts)、[超大轮次](../e2e/v2/long-giant-turn-load-earlier.spec.ts)、[DSH 写入](../e2e/v2/dsh-write.spec.ts)；驱动有改动时，在真实 DSH 上检查合成轮次和失败轮次。 |
| [ ] C4 · 输入区、队列和资源 | `+`、拖放和粘贴能将附件送到受支持的入口；在支持的情况下，手机上可以选择多个文件。在支持的代理上发送文本、图片和文件，并检查不支持的代理会拒绝相应发送。测试即时提示词反馈、编辑队列项时保留附件、队列发送和引导、停止，以及历史图片加载时没有失败的资源请求。令牌统计仍显示，但不显示容易误解的活动计数标签。 | [手机输入区](../e2e/v2/composer-mobile.spec.ts)、[延迟](../e2e/v2/latency.spec.ts)、[从队列发送](../e2e/v2/queue-send.spec.ts)、[图片](../e2e/v2/image.spec.ts)；手工验证拖放、粘贴和真实代理的限制。 |
| [ ] C5 · 审批与提问 | 允许、拒绝和停止操作使用通知所属的会话及其修订号，包括创建会话时触发的审批。手机宽度下仍可操作各按钮。对真实 DSH 问题提交答案，确认轮次继续执行、问题解决或撤回后面板关闭，且重新发出、修订号更高的通知仍可作答。 | [流程](../e2e/v2/flow.spec.ts)、[DSH 写入](../e2e/v2/dsh-write.spec.ts)、[审批](../src/apps/client/src/services/aw-approvals.test.ts)和[提问](../src/apps/client/src/services/aw-questions.test.ts)测试；在真实 DSH 上验证提问。 |
| [ ] C6 · 设置和语言 | 忙碌时回车选择 `queue` 或 `steer`，重新加载后仍保留，并遵守代理的能力限制；聊天视图、折叠、最终回复折叠、用量和链接设置均能正确保存和读回。更改账号语言后重新加载，确认原版和 AW 文案语言一致。 | [设置](../e2e/v2/settings.spec.ts)、[语言测试](../src/apps/client/src/i18n.test.ts)；查看 AW 和原版界面。 |
| [ ] C7 · 工作区和链接 | 两台 Host 上规范化结果相同的工作目录正确分组，且能查看来源。切换 Host 筛选条件，固定和取消固定会话，重命名、归档和取消归档会话；不支持的工作区登记项编辑不会出现在菜单中。打开规范和使用别名的 `/s/<id>` 路由；选择会话会更新 URL，前进/后退会重新打开会话，旧别名会被改写为规范 ID。待处理深链只由侧边栏容器中会话/工作区控件上的真实手势取代，恢复的旧选择或输入区交互不会取消它，用户新建草稿会清理 `/s/<id>`，清空选择不会写入会话 URL。 | [分组测试](../src/apps/client/src/workspace-groups.test.ts)和[路由测试](../src/apps/client/src/aw-services/routing.test.ts)；在浏览器检查原版侧边栏操作和深层链接。 |
| [ ] U1 · 静态标识与插槽标识 | 正常显示 AW 侧边栏标志和名称、空会话欢迎区标志、页面标题和网站图标。即使插槽较晚完成解析，这些标识也不会被意外替换成原版品牌；插槽注册使用有界原版生命周期，延迟注册失败与插槽缺失超时分开报告，卸载后不留下重试定时器或启动错误。 | 查看两份启动截图、新会话视图和[插槽生命周期测试](../src/apps/client/src/aw-services/slot-lifecycle.test.ts)。正在推理的标识见 V4。 |
| [ ] U2 · 代理和模型选择器 | 新会话和已有会话都使用正确的 Host 目录，支持刷新选项、按提供商分组、搜索、选择受支持的推理及权限设置，以及在需要时手动输入模型。手机上的选择器保留在当前面板内，并提供返回按钮；新会话偏好和跨设备选择均应用到预期的会话。 | [选择器](../e2e/v2/selection-picker.spec.ts)、[新会话](../e2e/v2/new-session.spec.ts)、[状态事件](../e2e/v2/state-events.spec.ts)、[模型单元测试](../src/apps/client/src/model-picker.test.ts)；比较真实 Codex 和 DSH 的目录。 |
| [ ] U3 · 侧边栏、Host 和账号 | 行内来源及未读标记、Host 配对和管理、监控详情和文件标签页、退出登录、连接徽标以及验证横幅和菜单均正常。账号设置对话框提供推送启用/停用开关，并正确显示不支持、已拒绝、服务端未启用、已启用、已停用和错误状态；在受支持的源站上订阅并点击通知可用。对话框支持焦点陷阱、Escape 关闭和焦点恢复；文件路径和 Host 行可用键盘操作。 | [配对](../e2e/v2/hosts-pairing.spec.ts)、[监控](../e2e/v2/host-monitor.spec.ts)、[账号状态](../e2e/v2/account-status.spec.ts)、[验证单元测试](../src/apps/client/src/services/aw-verification.test.ts)、[通知单元测试](../src/apps/client/src/services/aw-notifications.test.ts)、[推送设置测试](../src/apps/client/src/aw-services/push-settings.test.ts)和[无障碍测试](../src/apps/client/src/aw-services/accessibility.test.ts)。 |
| [ ] U4 · 文件与外部链接 | Markdown 文件按钮和 `dsh-resource://file/...` 可打开 AW 面板，正确使用会话工作目录和指定行号。检查文本、图片、二进制文件，拒绝访问允许的根目录以外的文件，通过 Host 详情的文件标签页和展示文件卡片执行认证下载，以及手机面板布局。外部链接在新标签页或系统浏览器中打开，同源链接保留在应用内，Android 的另存为能写入文件。 | [文件 API](../e2e/v2/files.spec.ts)和 [Host 监控](../e2e/v2/host-monitor.spec.ts)测试，并在浏览器和实际 Tauri WebView 中检查预览、打开和保存。 |
| [ ] U5 · 外壳及未接入的功能 | 在桌面端和 Android 上打开同一候选版本，登录（已配置的平台也要检查 OAuth 流程）、切换服务器，然后返回应用。新的原版控件不应提示使用 AW 不支持的 DSH 功能。已提交的不允许顶层页面会被替换为本地连接页（wry 的 POST 307/308 等重定向可能先短暂开始/提交）；Android 过早到达的 OAuth 回调在冷启动/恢复后仍保留最多 10 分钟，只匹配 `http://tauri.localhost/connect.html`（80 端口）或 `tauri://localhost/connect.html`，保留最多 8 个、有效期 24 小时的已消费 SHA-256 指纹，使用交接令牌和 2 秒看门狗/1.5 秒探测回退，且只在确认 `ok`/`reload` 后清除；每次 OAuth 回调（成功、无效或已取消）都会取代之前的回调/兑换和待处理导航，注册/Google/登录异步链在每次 await 后重新检查导航序号，原生 Google 登录在 `remember_server`/`sign_in`/令牌兑换之间保持单飞且浏览器回退仅用于当前尝试，自动恢复 12 秒后回退，主动交互会取消它；桌面 Connector 启动尝试串行化（监控线程跳过竞争，手动重试收到已在进行中错误）；退出时持久化服务器要求已配置 URL，并拒绝登录/API/auth/资源/sw/本地页面；Android 补丁标记 `AW_SAFE_AREA`/`AW_DOWNLOAD_BRIDGE` 会报告缺失锚点。 | [桌面端](desktop.md)、[Android](android.md)和功能清单中的[有意留出的功能缺口](DSH_WEB_FEATURES.zh-CN.md#intentional-gaps-and-upgrade-sensitive-seams)；使用已打包的预览版或预发布外壳验证 WebView 与原生端的交接。 |

<a name="finish-and-record-the-result"></a>

## 收尾并记录结果

- [ ] C4 会话占用检查：准备一个 Connector 管理的活动任务和一个被外部占用的会话，在手机和桌面上检查输入框下方。确认 Connector 管理的活动任务只显示常规停止按钮，刷新页面后也一样，任务结束后底部重新检查。确认内置 Codex、Claude Code、DSH 和 ACP 共用该检查，底部的备用停止操作只在安全时针对检查锁定的那个活动任务。无法核实外部占用的驱动显示可能存在的原生未结束回合或未知状态，而不是可用；DSH Web 用其原生只读等待/状态 API 判断可用或占用，且只远程停止其跟踪中的任务。确认不存在通用的跨客户端解锁，只有经核实的 Linux 专用 Codex 写入进程提供需确认的接管。确认队列为空时不提示重试；释放后手动重试失败的队列项，验证只运行一次。
- [ ] 如果 Connector 的 DSH 集成有改动，请单独运行它的 DSH 桥接、运行时和事件测试，并用隔离的真实 DSH Host 检查创建会话、目录、流式传输、附件、审批和提问、中断和引导，以及原生历史记录和回填。见[开发指南](development.md)和[集成测试指南](../e2e/README.md)。仅升级浏览器端 DSH 不会改变各 Host 上安装的 DSH 版本。
- [ ] 记录候选版本、构建和体积预算结果、审计报告、E2E 或指定测试文件的结果以及设备检查结果。明确记录测试覆盖缺口、尚未执行的手工检查以及静态回滚产物。必要检查缺失或已记录的功能丢失，必须在发布前解决。
- [ ] 更新[功能清单](DSH_WEB_FEATURES.zh-CN.md)、本检查清单、第三方依赖元数据和文档，以及[变更日志](CHANGELOG.zh-CN.md)。如果有意移除某项功能或集成点，请说明替代方案或用户可见的差异，并同步调整检查项。

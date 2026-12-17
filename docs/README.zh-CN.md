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
- **Web 客户端。** 在 `src/apps/client/vendor/dsh` 嵌入随项目维护的 DeepSeek Harness Web
  `0.3.0-rc.3`（28 个浏览器包和一个 Vite 外壳）。`scripts/vendor-dsh.mjs` 重新镜像该源码树并应用已记录的补丁；
  首屏资源的 gzip 压缩大小预算为 2 MB，`scripts/aw-boot-audit.mjs` 检查构建产物的启动入口和挂载项。
  AW 适配 DSH 0.3 会话接口约定（历史加载和延迟调用 `consumeOlder`、retain facets、待提交消息的附件、
  `remote.$stream`/`sessionStatus`、`toolResults`、会话事件和 Cordis 4.2 会话作用域），并保留自己的可搜索模型选择器。
  模型按提供商分组，手机上使用底部面板。Codex 的可选模型来自所选主机的本地 CLI。AW 通过默认插槽为侧边栏和
  新会话欢迎区加入 AW 品牌元素；聊天界面通过带保护条件的构建覆盖在推理期间显示 AW 图标，同时保留默认的状态和计时器。
  参见[功能清单](DSH_WEB_FEATURES.zh-CN.md)。
- **文件和链接。** Markdown 中的文件链接（`fileMention`/`fileLink` 按钮和 `dsh-resource://file/...` 资源）
  在由 `/api/file` 提供数据的 AW 预览面板中打开：支持文本和图片，按会话工作目录解析相对路径，支持定位行号及下载，
  面板宽度适配移动端。主机文件通过 `/api/file` 和 Connector 流式下载；Android 使用「另存为」选择器。
  外部 HTTP(S) 链接在 Web 客户端的浏览器新标签页或窗口打开。在桌面端和 Android 上，由 Tauri 的 opener 插件
  通过 `open_url` 命令交给系统默认浏览器（远程页面的调用权限仅限 `http://`/`https://`），不会在 WebView 内打开。
- **DSH 桥接。** `turn/start` 和 `turn/end` 显式标记回合边界；失败的回合保留错误信息（例如 `429 RATE_LIMIT`），
  没有真人用户消息的合成或续接回合单独开启一个新回合。已关闭的回合如果在 `turn/end` 后仍收到事件，Server 会重建该事件窗口；
  Connector 重建 DSH 缓存时沿用原有修订号，同时保留新分配的条目顺序号。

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

<a name="project-policies"></a>

## 项目政策

- 安全问题报告和受支持版本：[SECURITY.md](../SECURITY.md)。
- 贡献流程和行为准则：[CONTRIBUTING.md](../CONTRIBUTING.md)。
- 许可证：[MIT](../LICENSE)；第三方声明：[THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md)。

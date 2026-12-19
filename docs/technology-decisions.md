# 技术选型与当前架构

> 核对日期：2026-09-27，依据两仓当前源码与公共契约。保留原章节编号，供源码注释引用。
> 第一阶段的范围、估算和旧方案见[历史决策](archive/plans/technology-decisions-phase-1.md)；本文只描述当前架构与技术边界。

## 1. 产品定位

Pudding 是 local-first、多会话的 Electron 桌面产品：

- `pudding-core` 维护 Go daemon、公共契约、持久化与工具执行。
- `pudding-desktop` 维护 React UI、Electron shell、macOS Helper 与应用发布。
- 产品只支持 Electron 桌面端；独立 daemon API 不等于独立 Web 或移动端产品。
- 会话业务调用显式携带 `sessionID`；项目、全局配置、会话创建与列表按各自资源范围定义。
- 后端没有 focus/current session 业务状态；前端选中的会话只属于路由和本地 UI。

## 2. 后端

采用 Go、SQLite、cart v3。REST 用于业务请求和快照，SSE 用于会话事件，WebSocket 用于 MCP、browser tools 与 realtime bridge。

音频输入、工具循环、插件/MCP、附件、Studio 内容、上下文压缩、输入队列、协作与定时任务已有实现，不能再按第一阶段的“暂不做”解释。功能入口见[文档索引](README.md)。

core 独立构建，不读取 sibling desktop。公共运行协议版本和浏览器限额只来自 [contracts/runtime.json](../contracts/runtime.json)。desktop 锁定准确 core SHA，并从该版本生成 `web/contracts/`。

## 3. 前端

客户端采用 React、TypeScript、Vite、TanStack Router/Query、Zustand、React Hook Form、Zod、Tailwind 与 shadcn/ui。

| 状态 | 权威来源／边界 |
| --- | --- |
| 页面位置、selected session | TanStack Router |
| REST 快照 | TanStack Query |
| SSE overlay、未提交草稿与本地交互 | Zustand；不是 canonical 历史 |
| 表单 | React Hook Form + Zod |
| transcript | messages query + live event overlay，以 `clientMessageID` 对账 |

API 函数显式接收目标会话；query key 带实际资源作用域。localStorage 只保存 UI 偏好，不保存 messages。切换会话不写入后端 focus，也不改变音频输入归属。

## 4. 桌面

Electron 启动 daemon、承载 UI、托管 Chromium 网页与系统能力；Go 继续拥有业务会话。

| 通道 | 用途 |
| --- | --- |
| daemon loopback REST / SSE / WebSocket | 业务协议、事件及双向工具桥接 |
| Electron IPC / preload | 原生窗口、文件选择、系统通知、外链、权限和更新 |
| Vite 开发页面／外置 `web/dist` | UI 资源；不作为业务 API 代理 |

core 默认只提供 API；显式 `-ui-dir` 可挂载外置 UI。桌面构建、签名、公证和更新已有流程，见 [desktop 发布说明](https://github.com/teatak/pudding-desktop/blob/main/docs/releasing.md)。旧 shell 和 screencast 方案不再是当前路径。

## 5. LLM Provider

[Registry](../internal/provider/registry/registry.go) 已支持 `openai-compatible`、`openai-responses`、`google`、`anthropic`。Ollama 等兼容端点通过 profile 配置接入，不需要独立跨轮历史。

- 模型由 `session.provider + session.model` 显式选择；没有全局默认 profile/model 回退。
- profiles 与模型元数据来自 `<home>/config/profiles.yaml`；scalar settings、web tools 配置分别来自 `settings.yaml`、`web.yaml`。用户补充提示词来自 `<home>/pudding.md`。
- provider/model/effective config 在 BeginTurn 时生成快照；运行中的 turn 不受随后配置编辑影响。
- 每次请求由 canonical messages、当前输入以及明确的系统指令、工具和项目配置构造；provider client 不持有跨 turn 事实。
- 固定助手聊天额外由 Context Builder 读取当前助手资料，并通过 `assistant_sessions` 关联限定注入范围：名称（留空时中文「小布」、英文「Puddy」，按回复语言使用）、用户称呼、虚拟形象描述及个人交流偏好。当前资料优先于历史里的旧名称；普通会话不注入。交流偏好只取 `communication_preference`、`personal`，来源为 `user_settings` 或 `conversation`，清空后不再注入；资料字段按 JSON 编码，用户偏好不升级工具权限。读取失败明确返回错误，重启、切换模型与压缩预算投影均复用这一链路。已接通长期记忆写入和检索，助手调度尚未接入。
- `builtin_assistant_rename` 仅注入固定助手聊天，执行时再次核对聊天关联；普通聊天与子会话不可调用。提示词引导模型根据上下文识别「你叫小白吧」等自然命名意图，在当轮调用工具，无需再要求用户明确说“保存”或去设置；名字讨论和临时角色扮演由模型区分，不使用关键词硬匹配。改名复用 `SaveAssistant` 的版本检查和原子保存，保持其他资料与交流偏好；空名称恢复默认名。成功后工具循环重建当前身份提示词，Desktop 通过现有 `turn.tool` 成功事件刷新资料，重连时补取快照，无新增协议字段或 schema 变更。
- `builtin_assistant_user_name` 保存／清空用户的偏好称呼，复用名称边界校验和资料版本检查，保留助手名字、形象、历史及记忆。只在固定助手对话提供，普通／子会话不能调用。成功后重建当前提示词并由 Desktop 刷新资料；交流偏好继续通过 `builtin_assistant_memory` 的 `communication_preference` 记录管理，弹窗不再提供称呼／偏好表单。
- 助手专用工具的范围由当前执行会话与数据库中的固定助手关联决定；Chat／Work／Code 模式、同名会话或助手的子会话均不能扩大范围。模型伪造工具调用或在参数中传入助手会话 ID 不能绕过工具列表与执行检查。后续助手专用工具同样遵守这两层限制。
- `builtin_assistant_memory` 在固定助手聊天中提供 search/save/delete；由模型自行判断记忆价值，不要求用户说“记住”，不使用固定类别或关键词触发。保存记录真实来源会话与 turn，更新／删除要求最新记忆版本；个人和项目范围分别检索。`communication_preference` 复用现有个人偏好记录，工具修改也递增资料版本，防止旧弹窗覆盖。
- schema 54 使用本地分词索引（复用中文／英文分词，不依赖 FTS5 编译标签）。每次构建请求按最近用户消息检索相关个人记忆，有项目关联时再读取该项目记忆；最多注入 6 条、4000 个内容字符。模型可继续使用工具检索，当前实现不做向量语义召回。更新同步替换索引，删除不再检索注入；原始对话仍按历史生命周期保存。成功工具调用后重建提示词；Desktop 刷新资料快照，不重开聊天。记忆查看／编辑／删除界面暂缓。
- provider 只产出模型 delta / finish / error；生命周期事件由 engine 生成。
- Responses 不以服务端会话 ID 续聊，reasoning continuation 按协议从 canonical 数据构造。
- 图片与音频的模型投递按模型能力及 adapter 支持处理，不能把全部附件类型视为已原生支持。见 [附件说明](https://github.com/teatak/pudding-desktop/blob/main/docs/attachments.md)。

模型预设只是创建配置的模板，见 [provider-presets.md](provider-presets.md)。

## 6. 存储

[当前 schema](../internal/store/schema.sql) 定义运行数据，包括 sessions、turns、messages、events、queued_inputs、projects、工具文件变更、Studio 内容、浏览器、协作关系及定时任务。配置文件不迁入 SQLite；不再使用第一阶段“第一批／后续表”作为当前结构清单。

- canonical messages 是对话历史的事实源；turn 状态由 turns 保存，UI 不自建另一套状态。
- token delta 不逐条落库。最终 assistant 输出、turn 收尾状态与 lifecycle events 按既有事务契约提交；工具循环的 canonical 结果供后续请求和回读使用。
- SQLite 使用 WAL；持久化变更同步 schema、迁移和指纹，不改写已发布迁移。
- 升级前自动备份数据库。升级成功后保留每个来源 schema 的最新备份及本次备份，只清理同一 schema 的更旧副本；中途失败后重试不会删除原正式版本的回退点。跨 schema 回退必须恢复与旧版兼容的备份。
- 正式升级基线从 `0.1.1` 的 schema v1 起保留迁移链；已发布的 v1–32 迁移及指纹不改写。未发布的 v33–46 已收敛为 v47 入口：根据来源版本执行剩余数据转换，在同一事务内验证最终结构、外键并记录 v47；失败整笔回滚，迁移前仍按原机制备份。已有 v33–47 开发库继续支持，v47 实验遗留数据保持不动；不创建已撤回实验的表。
- 上下文压缩已实现，摘要落 canonical message；预算、保留边界与工具循环内触发见 [context-compaction.md](context-compaction.md)。

## 7. API 形状

完整路由以 [server.go](../internal/api/server.go) 和[契约对照](contracts-checklist.md)为准，基本会话路径为：

```text
POST   /sessions
GET    /sessions
GET    /sessions/{id}
PATCH  /sessions/{id}
DELETE /sessions/{id}
POST   /sessions/{id}/submit
POST   /sessions/{id}/cancel
GET    /sessions/{id}/events
GET    /sessions/{id}/messages
GET    /sessions/{id}/queued-inputs
```

submit 必须携带 `clientMessageID`，重复请求按同一输入对账。运行中的新输入可进入持久队列；显式 steer、编辑／撤回队列、重试有各自接口，不用第二个并发 turn 模拟。

禁止无会话作用域的 `/submit`、`/events` 和后端 `/focus`。全局配置、项目和定时计划等资源按自己的资源范围定义。cart 使用整段参数，静态路由优先于参数，catch-all 只出现在末尾。

## 8. 事件协议

[internal/event/types.go](../internal/event/types.go) 与 [contracts/events.ts](../contracts/events.ts) 定义字段；[契约对照](contracts-checklist.md)逐项区分 seq 和落库行为。

```text
turn.started → turn.delta / turn.tool / … → turn.completed | turn.failed | turn.cancelled
```

当前持久化 lifecycle 事件带 session 内单调递增 seq，作为 SSE `id`；`Last-Event-ID` 或 `?after=` 用于续传。`turn.delta`、`turn.tool` 等即时事件不落库、无 seq，不能声称断线后可逐 token 重放。历史和最终内容通过 canonical 快照恢复。

持久事件由 Store 在事务提交成功后统一交给 Hub；序号分配、提交与非阻塞发布共用写锁。
Engine 和 API 不再自行发布返回的持久事件，避免并发调用方在提交后发布颠倒、使 SSE
去重跳过较小序号。事务回滚或提交失败不发布；即时事件仍由原调用方直接交给 Hub。

新连接默认从尾部订阅；消息历史由 messages API 读取。overlay 在终态及对应 canonical 数据可见后对账清除。`turn.delta.part` 已区分 text/thought，工具流使用 `turn.tool`；原先拟议的 `partType`、`estimatedSteps` 和 `turn.progress` 不是现行协议。

## 9. 安全

- daemon 只监听 loopback，请求按启动 token 认证；Electron 启动页面注入连接信息，前端读取后清理地址栏。
- provider API key 和插件连接凭据通过 Electron `safeStorage` 使用系统保护的密钥加密；`profiles.yaml` / `plugin-connections.yaml` v2 只保存 `credential_ref`，密文分别存于 `credentials/providers/` / `credentials/plugins/`。不同命名空间独立清理，记录绑定配置 ID。编辑 API 只返回 `apiKeySet` / `tokenSet` 等状态，不返回已保存的秘密。
- 旧明文配置首次访问时迁移：加密并验证成功后原子替换配置，再清理旧密文；失败不回退到明文写入。后台模型请求和模型目录请求按需读取密钥；空 API Key 更新保留旧值，非空替换，删除配置清理其密文。系统加密桥不可用返回 `503 credential_storage_unavailable`；仅包含无密钥本地模型的配置不需要凭据桥。
- 模型配置备份需同时包含 `config/profiles.yaml` 和 `credentials/providers/`，并依赖原系统凭据库、桌面身份及数据目录路径；跨机器／系统用户／路径迁移可能需要重新填写密钥。不要用旧版本覆盖 v2 配置；迁移不会抹除外部旧备份。
- 模式、插件加载、项目目录和工具审批是不同边界。plugin load 不直接授予文件目录或操作权限。
- Code CLI 的 Ask / Auto / Full、host 请求和授权复用以 [沙箱说明](code-cli-sandbox-design.md)及当前 engine/tool 策略为准。

## 10. 数据目录与通道隔离

| 通道 | 默认 home | 默认 daemon 地址 |
| --- | --- | --- |
| dev | `~/.pudding-dev` | `127.0.0.1:9679` |
| release | `~/.pudding` | `127.0.0.1:9669` |

home 解析顺序为 `--home`、`PUDDING_HOME`、构建通道默认值。本地构建默认 dev；release 只由发布构建注入。两通道不自动同步或迁移数据；测试只使用临时 home 和独立端口。

常用内容包括 `data/pudding.db`、`config/*.yaml`、`pudding.md`、`daemon.token`、日志、附件与运行资源。实际路径以 [internal/home](../internal/home) 为准。不要只凭端口或窗口标题判定测试环境，桌面回归需核对源码 Electron 和实际页面来源。

## 11. Audio

普通语音输入与原音消息使用 PortAudio、Sherpa ONNX 和 WebRTC AEC/NS，由 daemon 管理硬件并按会话路由。macOS 小布实时通话复用采集和音频处理，单独播放 Gemini Live 返回的语音。普通消息仍不使用 TTS。详见 [Voice Input Architecture](https://github.com/teatak/pudding-desktop/blob/main/docs/voice-migration-plan.md)。

## 12. 验证边界

多会话隔离、幂等、cancel、SSE 恢复和重启历史保持由对应回归测试覆盖。Core 构建与测试入口见 [README](../README.md#development)，桌面检查见 [Desktop README](https://github.com/teatak/pudding-desktop/blob/main/README.md)。测试入口不等于本次已执行记录。

## 13. 历史范围与未完成事项

第一阶段的“暂不上 Electron”“后续增加 Gemini/Anthropic/Responses”“压缩先定形不实现”已过期，保留于[历史决策](archive/plans/technology-decisions-phase-1.md)。历史设想不自动成为当前待办。

## 14. 并发与中断

同一 session 不并发执行两个 turn，但新 submit 可以进入 `queued_inputs` 并在上一轮结束后推进；因此“运行时一律返回 409、排队未排期”不再成立。其他会话可独立运行。

失败或取消保留已产生的部分 canonical 输出并标注中断；不能因取消把已发生的工具副作用当成未执行，也不能由 UI 或 provider 内存恢复历史。

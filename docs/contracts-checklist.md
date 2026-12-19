# 契约字段对照 checklist

> 用途：当前事件协议与 REST payload 的 Go ↔ TS 字段对照；早期契约先行过程见[第一阶段计划](archive/plans/phase-1-plan.md)。
> 来源:Go = `internal/event/types.go` / `internal/store/store.go`;TS = `contracts/`（desktop 生成到 `web/contracts/`）。
> 规则:改任何一边必须同步另一边并更新本表,契约改动单独提交。

## 事件协议

| kind | seq | 落库 | 专属字段 |
| --- | --- | --- | --- |
| `widget.notice` | ✓ | ✓ | `turnID`, `clientMessageID`, `userMessageID`；只追加通知 canonical 条目，不启动模型或结束当前 turn |
| `assistant.call` | ✓ | ✓ | 同上，追加小布通话小结，不启动模型。Mac 本机 `/assistant/live` 以 NDJSON 提供通话状态，`/assistant/live/control` 接收当前通话控制。 |
| `turn.started` | ✓ | ✓ | `clientMessageID`, `userMessageID?`, `retryOfTurnID?`, `text?`，外部 Agent 可带 `payload.externalAgent`，system/retry 不含 user message |
| `input.queued` / `input.updated` | ✓ | ✓ | `clientMessageID`, `text?`, `status`;纯附件输入省略空 `text` |
| `input.steered` | ✓ | ✓ | `turnID`, `clientMessageID`, `userMessageID`, `text?`;在安全采样边界应用引导后发布，后续输出位于该引导之后 |
| `turn.delta` | — | — | `part(text/thought)`, `delta` |
| `turn.tool` | — | — | `callID`, `name`, `phase`, `argsDelta?`, `stream?`, `content?`, `ok?`, `summaryKind?`, `summaryCount?`, `attachments?`, `approval?`。`phase=output` 的 stdout/stderr 只进前端 overlay,最终以 message.parts 兜底 |
| `turn.completed` | ✓ | ✓ | `assistantMessageID` |
| `turn.compaction` | — | — | `turnID`, `phase(started/finished)`，覆盖当前轮的整次自动压缩，含全部摘要分批；压缩期间订阅可收到当前状态 |
| `turn.compacted` | ✓ | ✓ | `assistantMessageID`；摘要属于当前 turn，保持 running，刷新 canonical turn |
| `turn.failed` | ✓ | ✓ | `error`;有半截输出时 `assistantMessageID` + `interrupted` |
| `collaboration.changed` | ✓ | ✓ | 父会话子任务集合或结果变更；按父 sessionID 重新读取快照 |
| `turn.cancelled` | ✓ | ✓ | 有半截输出时 `assistantMessageID` + `interrupted` |
| `audio.bindings` | — | — | `inputOwner`, `inputMode`, `inputLevel`;音频输入 owner 快照 |
| `audio.input_level` | — | — | `inputLevel`;mic owner 的波形音量 |
| `approval.requested` | — | — | `approvalID`, `approvalKind`(`capability`/`tool_call`), `title`, `reason`, `risk?`, `payload?` |
| `approval.resolved` | — | — | `approvalID`, `approvalKind`(`capability`/`tool_call`), `status`, `reason?`, `payload?` |
| `process.started/finished/stopped/removed` | — | — | `turnID?`, `callID?`, `payload`(BackgroundProcess 快照);前端刷新 REST 快照,不落库 |
| `session.titled` | — | — | `title`;自动标题写回(首条消息摘要 / 首轮主题),不落库 |
| `ping` | — | — | — |

公共字段:`sessionID`(全部)、`turnID`(turn / approval 事件)。

输入事件的 `text` 遵循 Go `omitempty`：纯附件消息可以没有该字段，Web 契约将缺省值规范化为空字符串，不能因此丢弃事件。附件内容与引导顺序从 canonical `message.parts` / `turnIndex` 对账，运行中的 pending overlay 只承载暂态。

SSE 帧格式:lifecycle 事件带 `id: <seq>`;`event: <kind>`;`data: <Event JSON>`。
续传:`Last-Event-ID` header 或 `?after=<seq>`,服务端从 events 表补发缺口。
无位点的全新连接从尾部开始(tail),历史靠 turns 快照,不回放 lifecycle。

## 实体

| 实体 | Go | TS | 字段 |
| --- | --- | --- | --- |
| Session | `store.Session` | `session` | id, title, provider, model, approvalMode(ask/auto/full), approvalModel?, activeMode(chat/work/code), modeLease, projectID?, createdAt, updatedAt, running(读取时派生), backgroundProcessCount(读取时派生) |
| Project | `store.Project` | `project` | id, name, rootDirs, createdAt, updatedAt |
| ConversationTurn | `store.ConversationTurn` | `conversationTurn` | id, sessionID, clientMessageID, retryOfTurnID?, status, provider?, model?, mode?, error?, createdAt, updatedAt, messages[], fileChanges[] |
| TurnFileChange | `store.TurnFileChange` | `turnFileChange` | id, sessionID, turnID, rootPath, kind(added/modified/deleted/renamed), originalPath?, path, additions, deletions, binary, tooLarge, oldSize, newSize, oldContent?, newContent? |
| ContentPart | `store.ContentPart` | `contentPart` | type(text/thought/tool_use/tool_result), text?, id?, name?, args?, ok?, content?, summaryKind?, summaryCount?, attachments?(tool_result user-display artifacts), approval?(tool_result) |
| ToolApproval | `event.ToolApproval` | `toolApproval` | source(user/model), status(approved/denied/cancelled), review?(model, decision, durationMs, inputTokens?, outputTokens?, cost?) |
| Message | `store.Message` | `message` | id, sessionID, turnID, role, kind?, text, parts[], turnIndex?, clientMessageID?, interrupted?, createdAt |
| QueuedInput | `store.QueuedInput` | `queuedInput` | sessionID, clientMessageID, text, status, provider?, model?, mode?, modelConfig?, turnID?, createdAt, updatedAt |
| ProviderProfile(设置视图) | `api.providerProfileView` | `providerProfile` | id, displayName, protocol, baseURL, apiKey?, apiKeySet, models |

时间一律 RFC3339 字符串(Go `time.Time` 默认 JSON 编码)。

`protocol` 是**固定枚举**:`openai-compatible | openai-responses | google | anthropic`。新增 protocol 必须
同时落 `registry.SupportedProtocol`(API 校验)、`registry.build`(client 构造)、
web 契约 `providerProfile.protocol` 与设置表单下拉;不在枚举内的 protocol 返回 400。

## REST 请求/响应

| 端点 | 请求 | 响应 | 错误 |
| --- | --- | --- | --- |
| `POST /sessions` | `{title?, clientRequestID?, approvalMode?, approvalModel?, projectID?, provider, model}，创建待接入 Agent 的空会话时可用 `externalAgent: true` 代替模型参数` | 201 Session | — |
| `GET /sessions` | — | `{sessions: []}`，普通／归档列表仅返回主会话 | — |
| `GET /sessions/{id}/children` | — | `{children: [{session,status,latestTurnID?,pendingApprovals,resultCollected,summary?}]}`，包括最新重试轮次 | 404 |
| `POST /sessions/{id}/collaboration/stop` | — | 204；取消子会话运行／排队输入，保留主会话与历史 | 400 / 404 |
| `GET /sessions/{id}` | — | Session | 404 |
| `PATCH /sessions/{id}` | `{title?, provider?, model?, projectID?, approvalMode?, approvalModel?, activeMode?, modeLease?}` | Session | 404 |
| `DELETE /sessions/{id}` | — | 204 | 404 |
| `POST /sessions/{id}/submit` | `{clientMessageID, text}` | 202 `{turnID, userMessageID}`;重复 200 `{duplicate, turnID, userMessageID}` | 400 / 404 / 409 `turn_running` |
| `POST /sessions/{id}/turns/{turnID}/steer` | `{clientMessageID, text?, parts[]}` | 202 `{turnID, userMessageID}`;重复 200 `{duplicate, turnID, userMessageID}` | 400 / 404 / 409 `turn_not_active` |
| `POST /sessions/{id}/turns/{turnID}/retry` | `{clientMessageID}` | 202 `{turnID}`;重复 200 `{duplicate:true,turnID}` | 400 / 404 / 409 `turn_not_retryable` / `turn_running` |
| `GET /sessions/{id}/input-requests/{requestID}` | — | 200 `{id,sessionID,turnID,title,args,status,deadline?}`，由当前等待或 canonical messages 恢复 | 404 |
| `POST /sessions/{id}/input-requests/{requestID}` | `{action:touch\|dismiss\|answer,text?,parts?}`；answer 必须带 text 和 text/form_result parts | 200 `{request,turnID?,userMessageID?,queued?,duplicate?}`；答案统一投递 user message，tool 只返回状态；以 request.status 判断是否已回答 | 400 / 404 |
| `POST /sessions/{id}/queued-inputs/{clientMessageID}/steer` | `{turnID}` | 202 `{turnID, userMessageID}`;重复 200 `{duplicate, turnID, userMessageID}` | 400 / 404 / 409 `turn_not_active` / `queued_input_editing` |
| `GET /sessions/{id}/queued-inputs` | — | `{queuedInputs: []}`，按持久化出队顺序 | 404 |
| `PATCH /sessions/{id}/queued-inputs/{clientMessageID}` | `{text?, parts?, status?: queued/editing/cancelled}`；修改 parts 同时传 text | 更新后的队列项；不改变位置或 clientMessageID | 400 / 404 |
| `POST /sessions/{id}/queued-inputs/reorder` | `{clientMessageIDs: []}`，完整活动队列，包含 editing 项 | `{queuedInputs: []}`；原子保存顺序并发布 `input.updated` | 400 / 404 / 409 `queued_inputs_changed` |
| `POST /sessions/{id}/cancel` | — | 202 `{status}` | 404 / 409 `no_running_turn` |
| `GET /sessions/{id}/audio/bindings` | — | `{bindings: {inputOwner, inputMode, inputLevel}}` | 404 / 503 |
| `POST /sessions/{id}/audio/input` | `{enabled, mode?: "transcribe" \| "raw"}` | 200 `{ok, bindings}` | 400 / 404 / 409 / 503 |
| `GET /sessions/{id}/approvals` | — | `{approvals: []}` pending approval 快照；主会话包含所有子会话请求及 `sourceTitle?`，按创建时间／ID 排序，保留真实子 `sessionID` | 404 |
| `POST /sessions/{id}/approvals/{approvalID}/approve` | `{scope?: "turn" \| "session", projectDirs?: string[]}` | 202 `{status, session}`；目录授权不修改 `session.projectID` | 404 / 409（授权上下文已变化） |
| `POST /sessions/{id}/approvals/{approvalID}/deny` | `{reason?}` | 202 `{status}` | 404 |
| `GET /sessions/{id}/events` | SSE | event stream | 404 |
| `GET /sessions/{id}/turns` | `before?`, `limit?` | `{turns: [], hasMore}` | 404 |
| `GET /sessions/{id}/turn-outline` | — | `{turns: [{id,retryOfTurnID?,createdAt,prompt,answer,topicTitle?}]}`，按创建时间与插入顺序升序；提问与回答各最多 512 字符；topicTitle 是当前轮主题打点，省略则继承此前主题，不含工具载荷 | 404 |
| `GET /sessions/{id}/turns/{turnID}/file-changes/{changeID}` | — | TurnFileChange;按需返回旧/新正文 | 404 |
| `GET /sessions/{id}/messages` | — | `{messages: []}` | 404 |
| `GET /sessions/{id}/processes` | — | `{processes: [{processID,turnID?,callID?,status,running,cwd,argv?,script?,shell?,exitCode?,startedAt,finishedAt?,reason?,error?}]}` | 404 |
| `GET /sessions/{id}/processes/{processID}` | `offset?`, `max_bytes?`, `tail_bytes?` | `{process,output,oldestOffset,nextOffset,tailOffset,truncated,hasMore}` | 400 / 404 |
| `DELETE /sessions/{id}/processes/{processID}` | — | 204 | 404 |
| `GET /sessions/{id}/project/tree` | `rootID?`, `path?` | 无 `rootID` 时返回 `{projectID,roots}`;否则返回当前目录 `{rootID,path,entries,truncated,totalCount}` | 400 / 403 / 404 |
| `GET /sessions/{id}/project/file` | `rootID`, `path` | UTF-8 文本文件 `{rootID,path,name,content,mime,size,mtime,revision}` | 400 / 403 / 404 / 413 / 415 |
| `PUT /sessions/{id}/project/file` | `{rootID,path,content,expectedRevision}` | 原子保存后的文件快照 | 400 / 403 / 404 / 409 / 413 / 415 |
| `POST /sessions/{id}/project/entries` | `{rootID,parentPath,name,type:"file"|"dir"}` | 201 `{rootID,path,name,type}` | 400 / 403 / 404 / 409 |
| `PATCH /sessions/{id}/project/entries` | `{rootID,path,name}` | 重命名后的 `{rootID,path,name,type}` | 400 / 403 / 404 / 409 |
| `DELETE /sessions/{id}/project/entries` | `rootID`, `path` | 204;目录递归删除 | 400 / 403 / 404 |
| `GET /sessions/{id}/project/resources/{rootID}/{path}` | — | 项目内图片资源 | 400 / 403 / 404 / 413 / 415 |
| `GET /settings` | — | `{settings: {}}` | — |
| `PUT /settings` | `{k: v}` | 204 | 400 |
| `GET /providers` | — | `{providers: []}` | — |
| `POST /providers` | `{id, displayName, protocol, baseURL?, apiKey?, models?}` | 201 profile | 400 / 409 `profile_exists` |
| `GET /providers/{name}` | — | profile | 404 |
| `PATCH /providers/{name}` | `{displayName?, protocol?, baseURL?, apiKey?, models?}`,apiKey 非空才覆盖 | 200 profile | 400 / 404 |
| `DELETE /providers/{name}` | — | 204 | 404 |
| `POST /providers/models` | `{protocol, baseURL?, apiKey?, brand?}` | `{models: [{id, displayName?, contextWindow?, capabilities?, limits?}]}`，按未保存的连接信息探测候选 | 400 / 502 |
| `GET /providers/{name}/models` | — | `{models: [{id, displayName?, contextWindow?, capabilities?, limits?}]}`（代理真实端点，60s 缓存，能力缺失与 `false` 分开）。**仅配置表单的候选来源**,选择器只显示 profile.models | 404 / 502 |

鉴权:`Authorization: Bearer <token>` 或 `?token=`(EventSource 用),401 统一 `{"error":"unauthorized"}`。

`steer` 只接受 URL 中仍在运行的精确 `turnID`,不会在竞态下静默创建下一 turn 或进入
延迟队列。引导输入作为同一 turn 的 canonical user message 持久化,在当前完整输出后的
安全采样边界加入 provider context。普通 `submit` 在已有 running turn 时仍进入
`queued_inputs`,供 Composer 的“稍后发送”使用。队列消息可原子提升为当前 turn 的引导输入;
提升失败时消息继续留在队列中。

`retry` 只重试本会话最新的 failed turn，且会话没有运行 turn 或活动队列；
同一 `clientMessageID` 幂等返回原 attempt，不重新调用模型。新 attempt 使用新的 turnID，
持久化 `retryOfTurnID` 指向前次失败，旧 turn 保持终态；`turn.started` 同样携带该关联，
没有 `userMessageID` 或用户消息。每次重试写入 canonical system reminder，从既有 canonical
messages（包括工具结果、已交付的提问回答和中断输出）继续，使用会话当前模型及设置。
不会由重试机制重放已完成的工具操作；不确定是否执行成功的动作要求模型先检查状态。
取消仍走 session-scoped `/cancel`。`GET turns` 的分页边界会扩展至重试链起点，
因此返回数量可能超过 `limit`；克隆会话会重映射关联，不引用原会话 turn。

## LLM Tool 契约

| tool | capability | args | result |
| --- | --- | --- | --- |
| `builtin_request_user_input` | `chat` | `{title,type:form\|repeat,steps?,repeatSteps?,waitSeconds?}`；waitSeconds 为 0–300 整数，默认 60 | `{ok,requestID,turnID,title,status}`；答案统一由 user message 交付，等待与面板计时独立，详见 [user-input-flow.md](user-input-flow.md) |
| `builtin_plugin_load` | `chat` | `{plugin_id, skill_id?}` | `{ok, pluginID, skillID, reference, newlyLoaded, alreadyLoaded}`;显式加载插件，失败不修改 session |
| `builtin_plugin_save` | `code` | `{operation:create|update,plugin_id,version,files[]}` | 完整文本包经隔离校验后替换已安装插件；失败保留旧版本；不接受凭据 |
| `builtin_command_run` | `code` | `{scope:"project", command:string, cwd?, env?, timeout_ms?, background?, tty?}` | 前台返回 `{ok, command, shell, cwd, exitCode, stdout, stderr, ...}`;`background:true` 返回 `{ok, processID, status, running, command, tty, ...}` |
| `builtin_command_session` | `code` | `{action:"poll"|"write"|"stop", process_id, offset?, max_bytes?, tail_bytes?, wait_ms?, data?}` | poll 返回有界输出与 offset;write 返回 `bytesWritten`;stop 返回终态 |
| `builtin_browser_observe` | `browser` 插件 | `{tabID?,windowID?,frameID?,include?,query?,mainOnly?,wholeBlock?,linkFilter?,tableIndex?,textMode?,textOffset?,maxTextChars?,offset?,maxElements?,optionOffset?}` | 默认读正文和控件，可指定 `text`、`controls` 或 `table`。文字可限定主区域、附加网址或按完整内容块搜索。关键词先匹配再分页，表格按数据行续读 |
| `builtin_browser_scroll` | `browser` 插件 | `{tabID?,windowID?,frameID?,selector?,deltaX?,deltaY?,readText?,mainOnly?,linkFilter?,maxTextChars?}` | 默认返回滚动结果，开启 `readText` 后同时返回新视口的文字和分页游标 |
| `builtin_browser_screenshot` | `browser` 插件 | `{tabID?,windowID?,clip?:{x,y,width,height}}` | 默认截取当前视口，局部截图使用视口 CSS 像素，按实际 `captureBounds` 换算点击位置 |
| `builtin_browser_select` | `browser` 插件 | `{tabID?,selector,label?\|value?}`；label/value 必须且只能选一个，允许空选项值 | 原生单选下拉按精确标签/值选择，返回读回的值；歧义、禁用和不支持的控件明确报错 |
| `builtin_set_turn_topic` | `chat` | `{title}` | 当前轮主题打点；后续未设置新主题的轮次继承；当前主题上下文含 `startMessageID` 和 `startedAt` 供历史查询 |
| `builtin_git_status` | `code` | `{scope:"project", cwd?}` | `{ok, cwd, repoRoot, head, branch, upstream, detached, ahead, behind, clean, files, fileCount, stagedCount, unstagedCount, untrackedCount, conflictedCount}` |
| `builtin_git_diff` | `code` | `{scope:"project", cwd?, staged?}` | `{ok, cwd, repoRoot, staged, diff, truncated, files, fileCount, additions, deletions}` |
| `builtin_git_log` | `code` | `{scope:"project", cwd?, limit?}` | `{ok, cwd, repoRoot, commits, count}` |
| `builtin_git_stage` | `code` | `{scope:"project", cwd?, paths:string[]}` | `{ok, status:"staged", cwd, repoRoot, paths, pathCount, files, fileCount, stagedCount, unstagedCount, untrackedCount, conflictedCount}` |
| `builtin_git_unstage` | `code` | `{scope:"project", cwd?, paths:string[]}` | `{ok, status:"unstaged", cwd, repoRoot, paths, pathCount, files, fileCount, stagedCount, unstagedCount, untrackedCount, conflictedCount}` |
| `builtin_git_commit` | `code` | `{scope:"project", cwd?, message}` | `{ok, status:"committed", cwd, repoRoot, commit, files, fileCount, stagedCount, unstagedCount, untrackedCount, conflictedCount}` |
| `builtin_file_patch` | `code` | `{scope?:"project"|"temp"|"widget", files:[{path, action:"create"|"replace"|"edit"|"delete", content?, hunks?}]}` | `{ok, status:"applied", projectRoot?, scope?, files, fileCount, additions, deletions, warnings, diff?}`。每批限定一个根目录并原子应用。临时文件限定在当前会话的系统临时子目录，可用 `scope:"temp"` 加相对路径，或省略 scope 并使用该目录内的绝对路径。临时补丁直接返回 Diff，不进入项目撤销记录 |

`builtin_command_run` 接受完整 `command`,由固定平台 shell 执行,模型不能指定 shell
executable。cwd 必须位于当前 Project/turn grant 授权目录中;前台默认 timeout 为 60 秒,
最大 10 分钟;stdout/stderr 各保留最多 64 KiB 头尾内容。后台命令没有运行时上限,
通过 `builtin_command_session` 读取、输入或停止;`tty:true` 仅用于需要终端的交互命令。

识别出的验证命令位于管道上游或接 `|| true`、`|| :`、`|| exit 0` 时，
返回 `verificationWarning`（`pipeline_exit_status` / `masked_exit_status`），不改写
真实 shell 退出码，也不将退出码 0 推断为验证成功。

浏览器截图/观察返回 `observationID`，坐标以 viewport CSS pixels 为准；坐标点击必须
携带该 ID，检测到滚动、视口或文档变化后拒绝旧坐标。优先使用观察得到的元素 ref。
`builtin_browser_type` 的 `commit:true` 触发 change/blur，空文本配合 `clear:true`
可清空输入。输入和下拉选择均读回确认；`delivered:true,effect:"unverified"` 只说明
操作交付，不代表业务成功。完整浏览器契约见 [contracts/README.md](../contracts/README.md)。
会话的 `ask | auto | full` 决定命令审批方式。`auto` 先执行原有静态规则和已有授权检查。
AI 审批默认关闭。在 `auto` 模式下，桌面端可传 `approvalModel: {enabled: true}` 让本轮模型审核仍待确认的[工具调用](code-cli-sandbox-design.md#5-审批规则)，也可同时指定 `provider` 和 `model`。PATCH 省略该对象时保留原设置。目录和 Computer Use 的 App 授权仍需人工确认。
转交人工时，`approval.requested.payload.modelReview` 携带模型意见。最终决定记录在同一
`callID` 的 `turn.tool.approval` 与 `tool_result.approval`，不拼入给模型的工具输出。
模型返回 `ask` 或 `deny` 时，`modelReview.reason` 和最终的 `approval.review.reason` 可携带同一句简短说明。
人工决定不覆盖这条说明。旧记录和没有说明的审核省略该字段。
`review.cost` 仅记录服务商返回的金额，未提供时省略。审批记录不作为后续授权依据。

macOS desktop daemon 启动时通过用户交互式登录 shell 捕获一次开发环境快照,仅保留
`PATH`、工具链目录、证书和 SSH Agent socket 等受控白名单变量;捕获失败或超时则
回退到 daemon 进程环境。Agent 命令仍由固定的 `/bin/sh -c` 执行,不会为每条命令
重复加载用户 shell 配置。`PATH` 还会补充 Homebrew 与常见用户工具链目录;
direct/sandbox runner 均必须按这份合并后的环境解析可执行文件,不能依赖 Electron
进程启动时的精简环境。

`ask` 和 `auto` 下,低风险前台与后台 CLI 默认在当前 Project 或会话工作区
沙箱中运行;风险命令经用户批准后,仅该次原始调用绕过 CLI 沙箱。`full` 不套 CLI
沙箱。沙箱拒绝是普通命令结果,通过
`sandboxDenied=true` 展示,不得静默用 `full` 重跑。当前 macOS 实现允许 Project
读写、受控缓存读写、工具链只读、外部出站网络以及本地开发服务器;用户其他目录仍
拒绝,服务监听仅允许 loopback。显式通配监听在 `auto` 下需要审批。
非 macOS 平台在 `ask` / `auto` 下明确返回不支持,不会静默退回直接执行;`full`
保持完整访问语义。

Code 不要求预先绑定 Project。没有 Project 或 turn grant 时,engine 为 session
懒创建 `<home>/temp/code/<sessionID>` 作为唯一项目作用域;它不创建 Project 记录,
并在删除 session 时清理。

后台进程归属 session,每 session 最多 4 个、全局最多 32 个。普通进程支持串行 stdin,
交互进程可显式分配 PTY;单次输入最多 64 KiB。stdout/stderr 共用 1 MiB 有界 ring
buffer,通过 offset 增量读取。运行中的进程不因
无 poll 过期;结束结果保留 30 分钟。显式 stop、session 删除与 daemon shutdown
会终止整个子进程组。后台进程保留启动时的 Project roots 和沙箱模式快照;后续
能力、审批模式或 Project 变更不限制或终止已启动进程。

Git 只读工具固定禁用 pager、external diff、textconv 与可选索引写入。工具先解析
仓库根，并确认仓库根仍在当前 Project 授权目录内。`builtin_git_diff` 的 patch
最多保留 128 KiB 头尾内容，`files` 与增删统计不随 patch 截断。

Git 写工具只接受固定结构参数和显式 literal file paths,不开放任意 Git 参数。
写入前必须额外确认 git dir/common dir/index 位于 Project 授权目录。stage 不执行
仓库 clean filters;commit 不执行 hooks 或签名,且审批 payload 必须包含 staged
status/diff 摘要。commit 执行前重新校验审批时记录的 HEAD + index 指纹。第一版
不提供 push/reset/clean/amend。

transcript 对 command、Git、file tool result 使用结构化 renderer。折叠标题必须使用
i18n 显示名和结构化摘要,不得把内部 snake_case tool name 作为主显示。原始 args /
result 只在“原始数据”二级 disclosure 展开后渲染。

`builtin_file_patch` 每个 file 必须显式提供 `action`:`create`/`replace` 使用完整
`content`,`edit` 使用 `hunks`,`delete` 不接受内容。单个 hunk 使用基于修改前文件的
`start_line` 定位,并以 `old_lines` 精确校验原文、`new_lines` 表示替换结果;数组元素均为
不含换行符的整行。空 `old_lines` 表示在 `start_line` 前插入,原文件行数加一表示追加;
空 `new_lines` 表示删除,两者不能同时为空。hunk 不得重叠,同一文件最多 64 个。工具只
支持同一 Project root 内的 UTF-8 regular file,单次最多 16 个文件。审批前根据本次 tool call 生成完整
unified diff 和源文件 hash 快照,审批通过后消费同一快照;模型无需提交额外 revision
或 patch id。任一文件漂移则整包拒绝。apply 先准备同目录临时文件,再通过
backup + rename 提交,失败时逆序回滚。修改完成后由 Turn 文件 Diff 记录本轮产物,
供 transcript 与项目浏览器统一审阅。

## 文件复制工具

`builtin_file_copy` 使用独立的源、目标对象，不再接受顶层 `scope/from_path/to_path`：

```json
{
  "from": {"scope": "temp", "path": "page.html"},
  "to": {"path": "/project/page.html"},
  "overwrite": false
}
```

- 两端分别解析：绝对路径可省略 `scope`，服务端按真实路径识别托管区、项目或外部文件；相对路径必须有 `scope`，多项目根必须用绝对路径。显式 `temp/skill` 仍只接受区内相对路径；托管区只读与保留目录规则不能通过绝对路径绕过。
- 当前会话已授权的 Code scratch 按工作目录处理，支持绝对路径与撤销记录；不放行其他会话或未授权的 `.code` 路径。
- 任一绝对路径超出已有范围，原调用合并展示源读取、目标写入和覆盖信息，请求一次审批（包含 Full 模式）。批准只放行这次复制，不扩展 Project/turn/session 目录权限；拒绝、取消或审批期间路径/文件身份变化均不执行复制。相对路径越界仍拒绝。
- `to.path` 是完整目标路径，不是容纳文件的目录；目录复制需 `recursive=true`，覆盖需 `overwrite=true`。
- 禁止同路径／同文件及源目标目录相互包含；递归源中的符号链接或特殊文件会在替换目标前拒绝。
- 覆盖先在目标文件系统生成完整临时副本，再备份旧目标并 rename 提交；提交失败恢复旧目标，恢复失败保留备份并报告路径，不提前删除原文件。审批与提交前均核对子目录及文件的身份、权限、大小、修改时间；发生增删改时拒绝覆盖。
- 结果包含 `fromScope/toScope`、`from/to`，项目端各自附带 `fromRoot/fromRelativePath` 或 `toRoot/toRelativePath`。
- 项目内复制适用已有 Ask/Auto 策略，托管区内复制保留原有策略。Turn 文件变更追踪仍只记录项目目标；撤销只作用于目标，不修改源。项目外目标不进入项目撤销/重做，单次复制批准不能用于之后的文件操作。
- 审批 payload 的 `fileCopy` 包含解析后的 `from/to`（`path/scope/external`）、`recursive`、`overwrite`、`replacesTarget`、`externalAccess`；临时批准仅在引擎内绑定原始参数、session/turn/call 和文件身份，不从工具输入或 JSON 授权。
- 工具定义由 Core 下发；desktop 的复制摘要和文件操作分组同步读取嵌套参数。`file_move` 参数未变。

## settings 约定键

> REST settings 仍是扁平 k=v,value 一律纯字符串;磁盘事实源是
> `<home>/config/settings.yaml`。
> **只放标量偏好**;provider profiles 走 `<home>/config/profiles.yaml` +
> 独立 REST 资源,网页搜索与抓取配置走 `<home>/config/plugin-connections.yaml` + 标准 Connections，
> `/tools/web` 保留兼容投影,都不进 settings。主对话 system instruction 由 `internal/prompt`
> 组装,用户补充提示词读取 `<home>/pudding.md`,不读取 `settings.yaml`
> 的 `system_prompt`。

| key | 用途 |
| --- | --- |
| — | 当前无主路径设置键 |

session 创建时必须显式写入 `provider` 与 `model`。能力档为
`chat < work < code`;普通会话默认 `activeMode=chat, modeLease=none`,由 Project
创建的会话默认 `activeMode=code, modeLease=session`。session scope 能力审批持久更新
activeMode,turn scope 只影响当前 turn。
draft 页可记住"上次选用模型",
但不影响既有 session。
历史上的 `model.default` 与 `provider.openai.*` 过渡键已随 registry 收口删除。

provider model entry 形状:
`{id, displayName?, contextWindow?, capabilities?, limits?, providerOptions?}`。
submit 时 engine 解析成 effective model config,随 turn 写入 `turns.model_config`,
并传入 `provider.Request.Config`;运行中的 turn 不受 profile 后续修改影响。

改 settings 即时生效,不需要重启 daemon;provider 未配置时 submit 会以
`turn.failed` 提示。events 表每 session 保留最近 1000 条 lifecycle 事件。

## 临时目录与命令授权

`GET /sessions/{id}/command-approvals` 返回 `{projectDirs, grantCount, reusedCount, approvalReasons}`。`projectDirs` 为当前会话的临时目录租约；固定命令授权计数仍为 `grantCount`。对应的撤销接口清除本会话临时目录（含当前轮）及固定命令授权，不终止已运行进程。

命令审批 payload 可含 `additionalProjectDirs` 与 `directoryScope: "call"`，表示仅该次调用的沙箱目录扩展。该范围由后端准备，审批请求不能通过传入 `projectDirs` 扩大它。

## Computer Use 应用授权

`GET /sessions/{id}/computer-app-grants` 返回 `{grants: [{appID, createdAt}]}`，时间为 RFC3339；无授权时返回空数组。`DELETE /sessions/{id}/computer-app-grants/{appID}` 幂等撤销指定应用，成功返回 204；会话不存在返回 404。两者都要求启动 token，并支持显式指定子会话。

授权仍只来自 SQLite `computer_app_grants`，不增加缓存或 schema。撤销保留会话、消息及其他应用／会话的授权，重启后仍有效；后续工具调用重新走现有审批。已经通过授权检查的在途调用可以完成，撤销不关闭应用、不终止进程、不撤回已执行动作，也不改变系统权限或会话能力模式。


## Widget 共享运行与通知（协议 18）

Go：`engine/widget_runs.go`、`store/sqlitestore/widget_notices.go`；TS：`contracts/widget.ts` 与 `contracts/events.ts`。本次不改变 SQLite schema。

所有端点要求启动 token 和 `X-Pudding-Runtime-ID`，run 仅可由创建它的桌面 runtime 管理。参与会话使用显式 sessionID 授权，不从焦点或全局选中会话推断。

| 端点 | 输入 | 输出 |
| --- | --- | --- |
| `POST /studio/items/{itemID}/runs` | `targetID,revisionHash,bindingVersion,participants[{sessionID?,roles[]}]` | WidgetRun；宿主分配 run/participant ID，验证活动源码及实际会话 |
| `GET /widget-runs/{runID}` | — | WidgetRun 快照 |
| `PATCH /widget-runs/{runID}` | `action:heartbeat\|pause\|resume\|stop` | WidgetRun；停止后不再可读 |
| `POST /widget-runs/{runID}/notifications` | `notification,stateVersion,actor?` | WidgetRun；actor 仅宿主从当前模型操作注入，页面不可提供 |
| `PUT /widget-runs/{runID}/requests` | `requests[{notificationID,participantID}]` | WidgetRun；必须是已有有效请求的子集 |
| `POST /sessions/{id}/widget-runs/{runID}/authorize` | `notificationID?` | WidgetParticipant；逐次检查参与者、页面授权及运行状态；notificationID 仅作触发上下文，不校验行动请求是否仍有效 |

WidgetRun 包括 id、itemID、title、targetID、revisionHash、bindingVersion、participants、status、reason?、receipts。参与者含 id、sessionID?、name、roles；传入 guest 时去掉 sessionID，提供 kind:session/human。Notification 为 id、audience(all/selected + participantIDs)、delivery(inform/request-action)、topic、summary?（面向用户的本地化摘要，最多 1000 字符）、message、data?。Receipt 补充 actor?、seq、stateVersion 和每位收件人的 deliveries：participantID、status、attempt、active、messageID?、turnID?、error?。

通知可能在另一轮工具执行期间落库。构建模型上下文时按 canonical turn 保持每轮内部的调用、结果、附件和 provider continuation 连续，跨轮通知放在该轮之后；保留轮内插话顺序及压缩边界，不改写原始消息或界面时间线。已有交错历史也在请求构建时按此规则重放。

同 ID 同内容返回原回执，改变通知内容拒绝。每位会话的固定 clientMessageID 由 runID、notificationID、participantID 派生；通知载荷仅写一次。行动 turn 写来源引用（metadata.widgetAction），不重写通知内容。`inform` 没有行动 turn；`request-action` 等空闲并让普通排队输入优先。业务完成由组件撤销 active 请求，不能只凭模型 turn 结束推断。

运行和待办不持久化。45 秒租约失效、源码/绑定变化、停止、退出会撤销运行；仅取消所属 turn。暂停保留待办，继续被中断请求使用新的 attempt 幂等键，复用原 notice。重启不会根据 canonical 通知恢复运行。

Core 仅从调度上下文向 Widget 工具注入私有 `_pudding_widget_request:{runID,notificationID}`；删除任何模型传入同名字段。Desktop 每次执行前向 Core 核实运行可用性及参与者身份，不以通知请求是否仍有效拦截调用；具体业务操作由组件依据当前状态判断。有效请求集合继续控制待办与后续唤醒，此字段不出现在 LLM 工具 schema 中。

## Widget Hub 源码分发

`contracts/widget.json.distribution` 是格式/限额策略；`contracts/widget.ts` 提供 registry 格式 2。Hub 打包调用 `cmd/widget-package`，与 API 共用 `widget.DecodeDistribution`；源码仍复用 Package.Validate。包必须符合最低协议 18、SDK 1，且整体/逐文件 SHA-256 相符。

`POST /studio/items/install` 接收 packageJSON、packageHash、registryURL、packageID、version、mode(install/upgrade)、clientRequestID、locale；upgrade 另带 itemID、expectedRevision。返回 StudioItem（可带 origin）。schema 34 新增 origin 和 canonical 安装唯一索引，发布过的旧 schema 指纹不变。已有安装复用原项，安装接口拒绝 copy 模式；副本由首次编辑下载原版的 draft 流程创建；upgrade 更新 head、origin 和发行图标，不替换 active、不清除 widget_data，发现本地源码修改返回 409。

### Widget library sources

`GET/POST /studio/widget-sources` and `DELETE /studio/widget-sources/:sourceID` manage global library configuration in `config/widget-sources.yaml`. The official source is immutable. Third-party HTTPS URLs are normalized and deduplicated; removing a source does not mutate Studio content or data. Source metadata is defined in `contracts/widget.ts`. Adding content remains `/studio/items/install`; removing it uses the existing archive/restore lifecycle and 30-day retention.

Opening `/studio/items/:id/draft` for a downloaded original requires `clientRequestID` and `copyName` and returns `widgetDraftOpened`, including the actual independent widget ID. The source snapshots, bindings and durable data are copied; self-created widgets and copies retain their ID. Originals reject direct source writes/commits; copies reject catalog upgrades. `builtin_file_patch` also enforces this boundary. Subsequent tool calls must use the ID returned by draft open.

分发包与目录条目的可选 `icon` 为 base64 SVG data URL，上限由 `distribution.maxIconBytes` 定义（16 KiB 原始 SVG）。Core 验证格式、大小与 SVG 根元素，安装／升级写入现有 StudioItem.icon，副本继承图标，无新增存储字段。客户端只使用 img 显示，禁止作为宿主内联 SVG 插入；不提供图标时使用通用组件图标。

- Widget 页面快照：协议 20 / schema 35；`POST/DELETE /studio/items/{itemID}/pages` 显式指定打开位置 scope（会话 ID 或 library），`PUT /widget-pages/{pageID}` 带当前 targetID 与 expectedVersion。page ID 稳定，target 是可撤销执行标识。刷新/重启恢复快照和暂停的角色绑定，不重放工作；关闭清理页面，item-scoped storage 独立保留。

- Widget 页面固定版本：协议 21 / schema 36；`widget_page_pins` 是内容页面源码事实源。`pages/select` 解析/显式切换本页版本，`pages/authorize` 校验 target 与 pin。升级默认版本不撤销旧页面；明确关闭/切换撤销旧执行。storage 和插件 action 传宿主 targetID，历史预览不获写权限；长期数据格式兼容由作者负责。

- Widget 会话连接：协议 22 / schema 37。`PUT /widget-runs/:runID/participants` 支持增删连接、稳定保留成员身份及定向取消；宿主不保存业务 roles。SDK 候选默认只用于初选，组件自行选边、准备及通知。数据迁移只删除旧 interaction.roles，保留 state 和身份；旧 start API 的调用方需迁移。

## Protocol 69 · ACP automatic context handoff

- `ConversationTurn.localAgentContext.reason`: `first_use`, `directory_changed`, or `session_unavailable`.
- Persistent `turn.local_agent_context` carries the same object in `payload`; snapshots retain it after refresh.
- Remove `localAgentHandoff` submit parameter and `local_agent_handoff_required` rejection. User parts remain unchanged.

# Pudding Chat / Work / Code 模式设计

> 状态:已完成
> 决策日期:2026-07-12

## 1. 目标

Pudding 使用三档内部能力模式:

```text
chat < work < code
```

模式表达 agent 当前可使用的能力；Project 表达共享目录和会话归属。会话独立保存审批模式和目录授权。
两者不再复用同一个名称:

- `ModeChat = "chat"`
- `ModeWork = "work"`
- `ModeCode = "code"`
- `Session.projectID`、`Project.rootDirs`、`Session.approvalMode` 与工具
  `scope:"project"` 保持不变。

## 2. 产品语义

| 模式 | 定位 | 能力 |
| --- | --- | --- |
| Chat | 查询与观察 | 对话、历史、附件、Skills、Web Search/Fetch、Weather、Image Capture、UI 工具 |
| Work | 操作外部系统 | Chat + 完整 Browser、插件/MCP、REST/GraphQL |
| Code | 操作本地项目 | Work + Project、File、Command、Git、LSP、Patch、Skill 创作与校验 |

Browser 是不可拆分的能力包。以下工具必须全部属于 Work:

- status / open / observe / screenshot
- back / forward / reload / close
- click / type / scroll

`DesktopScreenshot` 与 `CameraCapture` 跟随 Image Capture 插件属于 Chat;
`BrowserScreenshot` 跟随 Browser 整组属于 Work。

## 3. 工具归属

### 3.1 Chat

- `builtin_request_capability`
- `builtin_time_get_current`
- `builtin_history_search`
- `builtin_history_get_message`
- `builtin_plugin_load`
- `builtin_skill_read`
- `builtin_media_read`
- `builtin_weather_get`
- 加载 Web Search & Fetch（`web-search-fetch`）插件后的 `builtin_web_search` 与 `builtin_web_fetch`
- 加载 Image Capture 插件后的 `builtin_desktop_screenshot` 与 `builtin_camera_capture`
- 当前 Runtime 提供且已通过 `builtin_plugin_load` 加载的 UI 插件工具

### 3.2 Work

- `builtin_rest_request`
- `builtin_graphql_request`
- `builtin_graphql_introspect`
- `builtin_graphql_search`
- 全部 `builtin_browser_*`
- 已安装插件的 MCP 工具

### 3.3 Code

- `builtin_project_*`
- `builtin_code_*`
- `builtin_file_*`（附件读取除外）
- `builtin_command_run`
- `builtin_git_*`
- `builtin_patch_*`
- `builtin_skill_validate`
- `builtin_plugin_save`

工具可见性按最低模式累积。Code 因此继承 Work 与 Chat;工具名称收敛是后续独立工作。

## 4. 能力提升

`builtin_request_capability.targetMode` 只接受:

```text
work | code
```

- Chat 可请求 Work 或 Code。
- Work 可请求 Code。
- 模型不能请求降级。
- Code 可再次请求 Code，用于追加会话或本轮目录授权。
- Work 不接受 `projectDirs`。
- Code 不强制绑定 Project。没有项目目录、会话目录或当前 turn grant 时，项目工具使用
  当前会话独立的工作区。访问已有本地目录时才需要追加授权。
- turn scope 只影响当前 turn；session scope 原子更新 `Session.activeMode` 和会话目录授权。
  会话目录重启后仍有效，直到显式撤销或删除会话；切换项目或降低模式不会删除目录配置。

普通新会话默认 Chat。由 Project 创建的会话默认 Code。Project 绑定不因切换到
Chat 或 Work 而删除。会话工作区不创建 Project，也不出现在侧边栏。
没有项目目录时，本地 Agent 的默认工作目录和 Code 的默认工作区统一为
`<PUDDING_HOME>/workspaces/<会话 ID>`。切换 Agent、正常退出和归档时保留文件，
永久删除会话时清理。单独预览聊天图片不会授予项目文件访问权限。

新加坡时间 2027 年 2 月 18 日零点前首次升级时，Core 合并旧目录
`local-agents/workspaces/<会话 ID>` 和 `temp/.code/<会话 ID>`。先迁移 Agent 文件及隐藏配置，
若存在同名条目，后迁入的一整份目录存入独立的 `Recovered Code` 等子目录，保留文件间的相对关系。
会话对旧工作区子目录的授权跟随原目录迁移，外部授权范围不变。
没有对应会话的目录只清理空目录。迁移完成写入 `data/.session-workspaces-migrated`，
失败时下次启动重试，截止后不再执行。旧绝对路径按会话解析，不修改原始消息。

### 权限申请工具旧名退役

工具目录只列出 `builtin_request_capability`。兼容期内，旧客户端仍可用缓存的 `request_capability` 发起申请，沿用同一套审批流程。

| 首次包含新名的 Desktop 正式版 | 正式发布日期 | 旧调用到期日 |
| --- | --- | --- |
| 0.21.1 | 2026-12-04 | 2027-06-04 |

首次正式发布时填入版本、发布日期和到期日。到期当天或之后的首个维护版本移除旧名调用入口。历史消息保留原名，Desktop 继续展示审批结果，Core 在续聊时将旧调用和结果一起映射到新名。

## 5. Composer

Composer 只显示当前 session 持久模式的弱提示图标,不提供点击操作:

- Chat:`MessageCircle`
- Work:`Briefcase`
- Code:`Code2`

图标尺寸 12-14px,无按钮容器、背景、边框、hover、tooltip 或 focus,使用低对比度
颜色并禁用 pointer events。turn scope 临时能力不写入 session,因此不改变该提示。

## 6. Prompt

- 增加 `mode_work.md`。
- Code prompt 固定使用 `mode_code.md`,不保留其他名称分支。
- Chat prompt 说明查询、观察能力。
- Work prompt 增加 Browser 与外部系统操作规则。
- Code prompt 增加 Project 本地开发规则。
- Installed 插件索引只在 Work / Code prompt 中出现;Chat 不暴露不可调用的插件工具。

## 7. 数据升级边界

正式版本不接受旧 mode 名称作为运行时兼容别名。SQLite 结构升级统一走版本化迁移；
正式 schema v1 之前的以下名称转换仅保留为历史记录:

```text
旧 chat      -> work
旧 project   -> code
旧 workspace -> code
```

上述 pre-v1 离线处理曾覆盖 `sessions.active_mode`、`turns.mode`、
`queued_inputs.mode` 与历史 `request_capability` 消息，并清除了开发库中的旧字段和
废弃表。这些一次性处理不进入正式迁移链；Normalize、API schema、prompt 和工具协议
均不接受 `workspace` 或 `project` mode。

新数据库继续以 `chat` 为默认值。v1 之后的结构变化统一进入正式 SQLite 迁移链；
FTS 初始化只管理派生索引，不承担 canonical schema 升级。

## 8. 验收标准

- Store、API 与前端只接受 `chat | work | code`。
- Chat 中没有 Browser、Work 级插件/MCP 或 REST/GraphQL；可以按需加载 Chat 级 Image Capture 插件；小组件创作需要 Code。
- Work 中完整 Browser 工具组可用。
- Code 中所有 Project 工具可用,且必须显式携带 Project scope/sessionID。
- Project 创建会话默认 Code,普通会话默认 Chat。
- Work/Code capability approval 的 turn/session scope 正确。
- Composer 图标不可点击且不产生 hover/focus 现象。
- 本机数据迁移完成,代码中不存在旧 mode migration 或兼容分支。
- 全量 Go 测试和 Web build 通过。

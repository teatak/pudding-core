# Code CLI 沙箱设计

> macOS 项目沙箱已启用。Windows x64 和 ARM64 默认探测 MXC 进程隔离。不可用时保留逐次审批的 PowerShell 宿主机命令。其他平台仍拒绝项目沙箱模式。
> 范围:仅覆盖 LLM 调用的 `builtin_command_run` 及其前台/后台子进程。

## 1. 目标

Pudding 的 Auto 审批应允许大多数项目内 CLI 工作流,同时用操作系统边界阻止
命令静默访问项目之外的用户数据。CLI 沙箱与审批是两层机制:

- 审批决定一条命令是否可以启动。
- 沙箱决定已启动命令实际可以访问哪些资源。

本次不沙箱化用户手动打开的交互终端、LSP、Browser、小组件、插件 MCP 或整个
Electron/daemon 进程。

## 2. 模式语义

下表按 macOS 的项目沙箱和命令授权复用规则说明。Windows 差异见本节末。

| Project 审批模式 | 启动前 | CLI 执行边界 |
| --- | --- | --- |
| `ask` | 项目低风险只读操作免审批;写入和命令执行仍审批 | 命令默认仍在项目沙箱内运行;仅明确需要 host access 的调用绕过 |
| `auto` | 规则和已有授权未放行时默认询问用户。开启 AI 审批后先由模型审核可代批的请求，未通过时询问用户 | 原请求只能按本次批准的执行边界运行，沙箱命令不会自动升级为 host |
| `full` | 不弹普通审批 | CLI 不套项目沙箱 |

默认的 host 访问是工具调用级授权:命令、参数、cwd 与 env 不得在批准后变更。需要确认但
不需要 host access 的删除等命令,批准后仍受项目沙箱保护。后台命令
也只在启动时使用该授权,不会把绕过权留给后续模型调用。

用户也可明确选择复用符合条件的固定沙箱命令：授权绑定完整调用、cwd、环境、程序身份、项目与资源范围，不是命令前缀白名单。后台／TTY 和不符合用途规则的命令不提供该授权；沙箱授权不授予 host access。实现见 [command_grant.go](../internal/tool/command_grant.go)。

`builtin_request_capability` 的目录授权按用户选择生效：本轮授权保存在 Engine 内存，轮次结束即失效；本会话授权写入会话目录表，重启、切换项目和降低模式不删除，直到用户撤销或删除会话。授权不会创建项目或修改共享 Project roots，也不授予 host 命令执行能力。已授权目录及其子目录直接复用。工具、文件树、搜索和 Git 使用同一份有效目录集合：Project roots + 会话目录 + 当前轮次目录，去重并保留来源。每次模型请求及压缩预算从同一授权状态投影当前目录上下文，空列表也覆盖历史审批结果。会话菜单的“管理目录”维护长期目录，“临时授权”撤销本轮目录及原有固定命令授权；目录编辑会使旧待处理审批失效，旧审批不能恢复已撤销的授权。

对于具有有效 cwd、可静态识别明确外部路径的沙箱命令，后端将所需目录和命令风险合并为一次审批。符合固定命令复用条件时，可选择“仅本次”或“本对话允许此命令”；额外目录只在该命令执行时加入沙箱，不产生通用目录租约。复用绑定命令、cwd、环境、程序身份、项目、目录范围及额外目录的文件系统身份，目录内容可以修改，目录本身被替换则重新审批。cwd 固定为审批前的解析结果，确认及复用时复核目录身份，执行前复核权限上下文，继续在沙箱内执行。仅本次、拒绝、撤销、切换项目或重启都不会留下可用的会话授权。不符合复用条件的命令仍逐次确认。属于运行时或其他会话的内部目录不会自动转成项目目录授权。无法明确解析的路径仍由既有边界检查拒绝，不扩大范围或自动转为 host。

macOS 的 Auto 可直接查询单个宿主机进程的基本信息。仅支持前台 `ps -p PID -o 字段列表`，
字段限 `pid`、`ppid`、`lstart`、`etime`、`stat`、`ucomm`，可用 `=` 隐藏列标题。
执行时重新校验参数，在固定环境中直接调用 `/bin/ps`，不经过 Shell，也不产生可复用授权。
完整启动参数、环境变量、重定向和组合命令仍需确认。Ask 对这些查询仍逐次确认。

host 的会话授权仅限用户明确选择的受限截图操作。前台 headless Chrome 命令须显式使用项目内
独立配置目录，或 `--user-data-dir="$TMPDIR/子目录"`，以及项目内页面与 PNG 输出。
只额外接受 `2>/dev/null` 和末尾 `; echo done` 这两种截图模板包装，解析后保留其执行语义；
TMPDIR 从实际执行环境固定展开，profile 必须是其真实子路径，不能是临时根目录或通过符号链接越界。
审批卡可选择“本会话允许同类截图”;固定会话、
项目、roots、Chrome 路径及版本元数据、cwd、环境、页面、配置路径、输出目录及其余参数,
仅截图文件名和 `--window-size` 数值可变。新用途、其他页面/目录/参数、外部 URL、默认
浏览器资料、扩展加载、调试端口、其他复合 shell 均不能复用。普通 host 命令不提供此选项。
授权仅保存在当前 Engine 生命周期内,不落库;重启或释放会话资源后失效,UI 明示此边界。
一次性批准、拒绝与其他会话都不能产生该授权。命令请求不支持的会话审批范围返回 `approval_scope_unsupported`，保持审批待处理，不再静默降级为单次允许。

可执行文件预检复用沙箱的可读路径事实源,不再维护第二套系统安装目录名单。
因此 `/Applications/.../Chrome` 的执行本身不会要求额外项目目录授权;写入 App 安装目录
仍被拒绝。能读取/执行 App 不代表它的全部 macOS 服务都在沙箱中可用。

进程权限在启动时固定。切换模式、撤销 Code 能力或修改 Project roots 不改变已经
运行的进程,也不主动终止进程。

### Windows 默认行为

- Windows 必须已安装 PowerShell 7（x64 或 ARM64）。daemon 先在自身的 `PATH` 中查找 `pwsh.exe`，找不到再查注册表里的系统和用户 `PATH`：MSI 会把安装目录写进持久化的 PATH，但运行中的进程仍保留启动时的值；winget 自 PowerShell 7.6 起默认安装的 MSIX 包则在 `WindowsApps` 里放置 `pwsh.exe` 应用执行别名，查找时与 `exec.LookPath` 一样接受这种非普通文件。两种方式在 Pudding 运行期间装好后都不用重启即可使用。PowerShell 的 MSIX 包按微软文档不受文件和注册表虚拟化影响，可用于执行命令。`GET /tools/command-shell` 返回同一查找结果，桌面端据此引导用户用 winget 安装。Pudding 不打包 PowerShell，也不使用 `powershell.exe` 5.1、Git Bash 或 WSL 作为 fallback。构建工具链使用 Git Bash / GNU make 与模型命令执行是两回事。
- MXC 不可用或已关闭时，`execution="sandbox"` 在 Ask / Auto 的审批前返回 `host_access_required`，提示显式提供 `execution="host"` 和 `host_access_reason`。无需切换 Full Access。
- Ask / Auto 对每条 host 调用重新审批，包含原始命令、cwd 和环境；不提供固定命令或截图授权复用。`full` 保持用户主动选择的无沙箱语义。合法 cwd 只是启动目录约束，不能限制 host 命令读取项目外文件。
- 每个内置工具执行器按需启动一个无窗口 PowerShell 预检进程，串行处理各会话的请求。每次都重新核对运行时路径、版本和架构，用原生 `Parser.ParseInput` 检查语法和后台操作符。预检只解析文本，不加载 profile、不执行用户输入、不使用模型提供的 cwd 或 env。审批结果和执行进程均不复用。
- 请求按 UTF-8 编码后以单行 Base64 传输，支持多行命令。等待和预检共用 10 秒预算。正在解析的请求取消或超时会丢弃进程，排队取消不影响其他调用。复用时管道中断仅重新解析一次。预检进程在空闲 5 分钟或执行器关闭时回收。
- 命令以编码参数传入，保留 stdin 给受管后台进程。设置 UTF-8 输入输出，不启用交互 profile；cmdlet 错误按终止错误处理，保留显式退出码和最后一条失败原生命令的退出码。过长命令应写入项目脚本后按路径调用；复杂脚本仍需单独验收。
- 前后台使用相同执行路径。只支持 `background=true` 管理后台进程，拒绝 PowerShell 的后台操作符与 TTY；超时从真正启动命令时计起，预检受调用取消信号和独立 10 秒上限控制。
- Windows 返回实际 stdout / stderr / exitCode，不用 POSIX 解析推断 `verificationKind`；调用方应检查真实结果，不能将缺少自动识别的测试标签视为未执行。

### Windows x64 和 ARM64 的 MXC 沙箱

在支持的 Windows 上默认启用。要关闭，在启动 Core 前设置 `PUDDING_WINDOWS_COMMAND_SANDBOX=0`。移除变量并重启即可恢复自动探测。只影响 Pudding 内置命令，Codex 和 AGY 自行执行的命令保持原样。

采用 [Microsoft MXC 进程隔离](https://github.com/microsoft/mxc/blob/main/docs/backends/process-container/os-version-support.md)。Windows 11 24H2 至少需要 26100.9278，25H2 至少需要 26200.9278。Core 只从自身可执行文件旁加载 `mxc_ffi.dll`，探测到 BaseContainer 且无需修改目录权限时才启用。未开启、平台不支持、库缺失或探测失败时，继续要求显式的宿主机请求和原有审批。命令参数和命令的环境变量无法启用沙箱。

- Ask / Auto 下默认请求项目沙箱。Ask 逐次确认，Auto 仅对下述已验证的只读命令免审。显式请求宿主机仍须说明原因并单独审批。Full 沿用完整访问。准备失败、工具不可访问或进程启动失败均直接报错，不自动改用宿主机。
- Auto 免审仅限单条前台 PowerShell 内置命令。可用 `Get-Location`、`Get-ChildItem -Name` 查询目录，或对已存在的普通项目源码和目录使用 `Get-Item`、`Test-Path`。读取源码可用 `Get-Content -LiteralPath 'src/main.go' -TotalCount 50`。只接受限定参数和当前工作目录下的明确相对路径。动态表达式、管道、重定向、自定义环境、目录联接、隐藏路径、疑似凭据文件以及外部程序均不免审。文件筛选依据路径和类型，无法识别普通源码中写死的密钥。
- 在宿主机做语法预检前，先排除项目目录下的 `pwsh.exe`。通过 PowerShell 原生语法树验证整条命令，再核对工作目录和目标。指向目录联接、隐藏文件或多重硬链接的读取不免审。免审执行时只调用已核对的内置命令与字面量参数，仍在 MXC 内运行。每次单独判断，未匹配的有效请求继续走原有审批流程。
- 前后台共用同一条启动路径。Core 先把辅助进程纳入 Windows Job Object，再传入本次的 MXC 请求。每条命令独立创建容器，继承命令标准流，按原机制处理超时、取消、退出码和后代进程。
- MXC 按本次授权的项目和额外目录、会话临时目录、独立的命令状态目录及项目编译缓存限制写入。Windows 系统目录、Program Files 和 PowerShell 安装目录按只读提供。只传必要的系统环境及本次指定的变量，不继承登录配置。网络策略禁止入站、出站和宿主机回环访问。
- 不写项目 ACL，不保存长期目录权限。项目保留原工作路径。命令使用一个临时盘符指向会话临时目录，使 Go 可以解析路径而无需列出其父目录。PowerShell 启动时将 `TEMP`、`TMP` 设回共享目录，与 `scope=temp` 文件工具互通。结束后移除盘符和本次命令状态。
- 已登记项目在 `runtime/windows-mxc/<项目标识哈希>/` 保存独立的 `GOCACHE`。跨会话和重启复用前，验证登记根目录和缓存目录的文件标识。会话或单次授权不参与缓存身份。模块下载目录、npm 缓存和用户配置逐次隔离。修改项目根、合并或删除项目会清理受影响的缓存。旧进程使用中的缓存等最后一条命令退出后清理。

#### Windows 验证

在普通用户桌面用 `go test -c` 分别编译 `./internal/tool`、`./internal/engine` 和 `./internal/prompt`，含数据库的引擎测试需要 CGO 和 `-tags sqlite_fts5`。用 Desktop 的 `node scripts/prepare-windows-mxc.cjs <测试程序目录> <x64或arm64>` 给目标架构准备与打包相同的运行库。设置 `PUDDING_TEST_WINDOWS_MXC=1`，分别运行 `TestWindowsMXC`、`TestWindowsPowerShellReadBoundary`、`TestWindowsMXCApprovalBoundary`、`TestWindowsSandboxRejectionPrecedesApprovalAndDispatch` 和 `TestCodeCommandPromptMatchesPlatform`。未设置测试开关且没有运行库时，核对原有宿主机审批提示。

额外设置 `PUDDING_TEST_WINDOWS_TOOLCHAIN=1` 可验证 Git、npm 和 Go。该组测试还会在本地盘根下创建并清理一个临时项目。设置 `PUDDING_TEST_WINDOWS_HTTPS` 为允许测试的域名可额外对照外网 TCP 443 连接。

## 3. 执行架构

```text
engine approval policy
  -> tool.Call(ProjectDirs + command execution policy)
  -> CommandRunner.Prepare
       -> direct runner(full / explicitly approved host)
       -> macOS sandbox runner(ask / auto)
       -> Windows x64 / ARM64 MXC runner (ask / auto, when available)
       -> unsupported-platform rejection(ask / auto)
  -> exec.Cmd.Start (Windows MXC helper joins a Job Object before launch)
  -> stdout / stderr / timeout / process-group cancellation
```

`command_run` 的前后台路径共用 `CommandRunner`。平台实现负责准备和启动进程，工具层负责输入输出、超时、取消、后台保留和会话归属。

macOS desktop daemon 会在继承的 `PATH` 后补充 Homebrew 和常见用户工具链目录。沙箱与
direct runner 都按该合并值解析可执行文件,因此从 Finder 启动 Electron 时也能找到
`brew`、Node、Go、Rust 等常用工具。

## 4. macOS 第一版策略

第一版使用独立的 Darwin runner 生成逐次执行的 Seatbelt profile:

- Project roots:可读写。
- 没有项目、会话或本轮授权目录时，独立的会话工作区作为唯一
  Project root,可读写。
- Pudding 管理的命令临时目录和构建缓存:可读写。
- `TMPDIR` / `TMP` / `TEMP` 指向 Pudding 管理的私有临时目录;不开放共享 `/tmp`。
- Python user base 和字节码缓存写入 Pudding 管理的隔离状态,不污染用户目录。
- Python/pip/Requests/curl 默认使用可读的系统 CA bundle,禁止用 `--trusted-host`
  绕过 TLS 校验。
- Go 等使用 macOS 原生证书验证的客户端可连接 `com.apple.trustd.agent` 做系统信任评估;
  不因此开放 `securityd` 或用户私人钥匙串文件。`GOCACHE` / `GOMODCACHE` 仍是稳定的
  沙箱私有可写缓存。默认通过本地 file proxy 优先读取宿主 `~/go/pkg/mod/cache/download`
  中的模块下载包,缺失时使用标准 Go proxy。显式 `GOPROXY` 和 `GOENV` 配置优先。
  已完整安装的宿主 Go 工具链以版本名加入私有 PATH 末尾,供 Go 自动版本选择复用。
  版本由 Go 和项目配置选择,模块校验仍由 Go 执行。
- npm global prefix、pnpm home、Yarn global、Corepack cache 和 Node REPL history
  写入 Pudding 管理的隔离状态;不读取用户 npm 配置。
- 系统运行库、已解析的工具链目录:只读。
- 为离线构建兼容性,常见语言包缓存只读;不开放用户级配置、凭证或偏好设置。
- 用户其他目录:禁止读写。
- 子进程继承相同限制。
- 不允许静默退回无沙箱执行。

网络由审批风险规则控制,不由文件沙箱二次否决。通过审批策略的命令允许外部出站
网络;本地服务只允许 loopback 监听。常规依赖下载及 Git `clone/fetch/pull` 可在
`auto` 下运行,Git `push`、发布、上传、登录和凭证操作仍需审批。

macOS Seatbelt 将 `0.0.0.0` bind 也归入 `localhost` 规则,无法在保留开发服务器的
同时强制监听地址。Auto 风险规则会拦截常见的显式通配监听参数和环境变量,但项目
代码内部自行绑定通配地址仍是第一版残余限制;开发服务应默认监听 `127.0.0.1`。

`sandbox-exec` 已被 macOS 标记为 deprecated,因此调用必须封装在
`CommandRunner` 后面,不能渗透到 engine、审批或 transcript 协议。未来可以替换
为其他系统 runner,而不改变 LLM 工具契约。

Windows 的启用条件见第 2 节。沙箱不可用时拒绝请求，不自动降级到宿主机。

### 临时产物与审批诊断

无项目时的默认工作目录和会话文件保存在 [会话工作区](agent-modes-design.md)，与下述临时目录分开管理。

首次使用命令或临时文件时，Core 在系统临时目录下创建 `pudding-<随机后缀>/<会话 ID>`。
前后台命令的 `TMPDIR`、`TMP`、`TEMP` 指向该目录，文件工具通过 `scope="temp"` 和相对路径访问。
macOS 沙箱只增加本会话目录的读写权限，不添加系统临时根目录，不改变项目 cwd、构建缓存或项目 diff。
会话资源释放和正常关闭时，先停止命令再清理目录。异常退出时由系统管理遗留临时文件。
最终图片先保存为附件，交付文件先复制到项目。导出附件和长命令输出仍使用原会话产物目录。
Chrome 截图授权也接受后端解析的当前会话临时目录和产物路径。

升级后 macOS Core 首次成功启动时，在后台清理当前数据目录下旧版 `runtime/command-sandbox/<哈希>/tmp`。
仅删除真实目录，保留编译缓存、依赖和配置。全部成功后写入 `data/.command-sandbox-tmp-cleaned`，
后续启动跳过清理。失败时记录日志，在截止前的下次启动重试。
自新加坡时间 2027 年 2 月 13 日 00:00 起，即使从未清理过，也不再执行这项迁移。

Auto 允许绝对路径、实际存在且解析后完全位于项目授权范围内的 `PYTHONPATH` 和 `VIRTUAL_ENV`。
空路径项、相对路径、符号链接越界、其他敏感环境变量继续审批；Ask 的命令确认语义保持不变。

审批诊断由设置 `developer_approval_diagnostics` 控制，入口为「设置 → 高级 → 开发者 → 审批诊断」。
开发版和 release 均默认关闭，显式开启后立即生效；开关保存至当前数据目录的 settings.yaml，重启沿用。
关闭时不计算诊断指纹、不采集原因和复用次数、不发送诊断载荷、不写诊断日志；正常审批、授权数量及撤销功能不受影响。
开启后，命令审批载荷增加 `sessionGrantMissReason`，临时授权状态显示原因和计数。
区分没有匹配授权、不支持复用、参数/环境/范围/程序/目录变化和显式撤销；计数仅在内存中保存，不建立统计数据库。
本机 daemon 的 `approval decision` 日志记录会话 ID、审批来源（Pudding、agy、Codex）、
类型、触发原因代码、结果和等待毫秒数。通过 Pudding 执行的命令归入 Pudding，原生授权请求归入对应 Agent。
`command approval diagnostic` 单独记录命令授权未复用的原因，统计审批次数时不要重复计入。
诊断日志不记录命令正文、路径、环境变量值和用户填写的理由，沿用日志脱敏和 10 天保留策略。
关闭开关或恢复默认设置立即清空内存诊断，停止新增诊断日志，保留已有授权；已写入的日志按原保留策略清理。
新进程没有历史授权时只报告没有匹配授权，不猜测用户曾批准过什么。

## 5. 审批规则

本节对 CLI 自动放行和静态风险提取的说明适用于 macOS 项目沙箱；Windows host 命令始终遵循第 2 节的逐次审批规则。结构化文件/Git 工具继续使用各自已有策略。

Ask 不再询问明确标记为低风险的只读工具,包括结构化 Git status/diff/log 与代码
导航/诊断。`LowRisk` 写入、符号重命名、任意命令执行及未明确分类为低风险的读取仍需
审批,不把 Ask 变成 Auto。Computer Use 的首次 app 授权及项目访问边界不受此豁免影响。

在沙箱内，Auto 允许 `git show-ref` 的只读列举选项，以及对单个明确目录执行的
`find ... -exec ... {} +` 批量读取。后者仅接受受限的 `cat`、`head`、`tail`、`grep`
和 `sed -n` 打印参数。仍检查整条命令中的路径、重定向、环境和其他操作。

Auto 模式先检查执行边界、静态规则和已有授权。AI 审批默认关闭，仍需审批的操作由用户确认。
开启后默认由本轮会话模型审核，接力模式下由规划模型审核。桌面端可为单个会话指定 API、Codex 或 Antigravity 模型，
从下一次调用起生效。关闭开关后保留已选模型。子会话继承父会话的审批设置。
Codex 的 `commandExecution` 和 Antigravity 的 `run_command` 向 Pudding 请求确认时，也走同一套 AI 审批。
模型只能选择 Agent 提供的「允许一次」。缺少命令、无法确认工作目录或没有明确的单次选项时，保留原来的人工确认。
Agent 自行放行的命令不会额外送审。接力模式仍只允许经宿主工具执行。
运行中切到 Full 后，Codex 和 Antigravity 如仍提交普通命令审批，Core 按当前会话模式选择「允许一次」。这不会赋予后续命令长期权限，也不会改变当前进程的沙箱。
目录和项目外路径授权、Computer Use 的 App 授权、能力升级、网络授权、强制人工确认和本地 Agent
的其他权限请求沿用原流程。已被执行边界拦截的请求不会交给模型放行。

审核单独发起，提供本轮用户任务、待执行参数、目录和风险信息。命令的结构化环境变量只提供键名。
命令申请理由应说明任务、沙箱限制、写入范围和重跑差异。为帮助核对重跑，普通会话可附本轮同一工具、同一工作目录下最近一次用户手动批准并执行的命令及退出码（previousRun）。命令遮蔽常见凭证，超出 2 KiB 或使审核输入超限时省略。不附执行输出。申请理由和之前的批准都不能授权本次操作。
模型明确返回 `ALLOW` 时按原始参数执行一次，包括明确请求的 host 命令。模型不能创建会话授权，
也不能把沙箱命令改成 host。拒绝、不确定、返回无效、出错或超时均回到原请求的人工审批。
只有整条回复为 `ALLOW` 才自动放行。`ASK`、`DENY` 可在第二行给出一句原因，小盾牌在等待人工审批和查看历史时均可展示。
原因只用作展示，保存前遮蔽常见凭证并限制在 200 个字符内。
审核限时 12 秒。本机 Antigravity 和 Codex 的进程启动、会话创建及模型配置单独限时 10 秒，
准备就绪后才开始计算审核耗时。取消原任务会同时取消准备或审核。
审批模型不可用、缺少本轮任务或审核输入超过 24 KiB 时，直接询问用户，不改用其他模型。

AI 审批和 Git 提交信息生成独立使用 Low 推理强度，不改变聊天或接力模式的设置。Codex 在
每次请求时指定 Low，API 沿用各模型的档位映射。Antigravity 在选定模型后检查可用档位，
没有 Low 时保留模型默认档。

选用本机 Antigravity 时，审批和 Git 提交信息生成可复用专用的沙箱进程。每次请求都使用新的
ACP 会话和临时工作目录，不挂载聊天的 Pudding MCP。仅在确认会话关闭后保留一个空闲进程，
10 分钟无请求即回收。并发请求另起进程，不等待其他请求结束。

外部 MCP 客户端通过 `pudding_turn_begin` 发起的工具调用同样遵循上述规则。开启 AI 审批且未指定审批模型时，使用绑定会话在本轮开始时选定的模型。
客户端提交的任务摘要只供判断常规低风险操作。审核模型会单独收到用户在 Pudding 中追加的指令，
并按这些指令判断用户是否明确授权了发布、上传等敏感操作。客户端无法指定审核模型或替用户授权。

静态规则检查能识别的命令段和参数，无法判断任意脚本内部的行为。识别出以下风险时需要审批。
对于删除、发布、上传、读取凭证等敏感操作，审核提示要求模型核对用户是否明确指定了操作、目标和范围。

- 明确的删除、磁盘、提权、系统配置和进程控制操作。
- 已识别的敏感环境覆盖、下载后执行等风险组合。
- 明确访问 Project roots 之外的路径。
- Git `push`、发布、上传、凭证和其他外部写入副作用。
- 显式通配监听或请求放宽文件系统边界。

在项目沙箱里，Auto 允许把已有的只读工具链二进制目录放到 `PATH` 前面。支持结构化 `env.PATH`、静态赋值和简单命令链里的 `PATH="<绝对目录>:$PATH"`。每个目录都检查真实路径和项目可写范围。审批卡会指出触发确认的命令或变量名。

固定命令的会话授权也识别静态内联赋值。`LANG=C cmd` 与通过 `env` 传入同一语言设置共享授权。需要在 shell 启动后生效的变量保留原有执行顺序，并单独匹配授权。

未知的直接 `argv` 不再仅因命令名未知而审批。沙箱不能保护 Project 自身免受恶意
写入,因此 destructive 规则与 patch/Git 准备校验仍然保留。

Auto 的授权单位是现有项目沙箱的执行范围，不是某种已证明只读的语法。
循环（包括动态列表/嵌套循环）、条件、函数、变量、命令替换、动态重定向、Shell 和
Python/Node 脚本不再仅因无法静态分析而审批；删除旧的只读循环展开和特殊语法豁免路径。
AST 仅提取可识别的命令、路径、环境和重定向，保留未知参数的位置，继续检查后续明确风险。
字面量 Shell/eval 内容有界检查；不求值变量、不运行探测命令、不拆分执行。
已识别的危险操作、越界路径或 host 请求仍按整条调用处理。

无法预判的文件访问由 OS 沙箱在实际访问时限制，子进程继承同一限制；不会自动扩展
项目目录、切换 Full 或使用 host 重跑。动态失败前可能已有部分副作用，禁止自动整段重试。
Ask/Full 语义、原始执行文本、严格的运行验证与会话授权复用条件不变。
`LowRisk` 对 command 类表示可以在 Auto 的既有沙箱内启动，不表示只读或完整安全证明。

风险接受范围：项目内可写，代码可能破坏项目；当前文件快照有大小/覆盖限制，不保证全量
恢复。网络仍允许出站，不能保证任意脚本不会外发项目数据；本次没有引入受控网络、凭据
代理或隔离工作副本。不以命令黑名单代替这些系统级隔离能力。

Git `ls-tree` 纳入低风险查询；AWK 首个 action（`{...}`）之前的 `>`/`>=` 筛选比较
不再误判为输出重定向。action 内的 `>` 仍保守确认，AWK 的 `@include`/`@load`、
`system` 和管道仍需确认。

结构化的 `builtin_git_stage`、`builtin_git_unstage`、`builtin_git_commit` 属于受限的
本地项目写入,在 `auto` 下不再额外弹窗,`ask` 仍逐次审批。它们始终验证项目/仓库边界、
显式文件路径,提交仍准备 staged diff 并校验 HEAD/index 没有漂移;不执行仓库 hooks 或
clean filters。免弹窗不意味着任务授权:模型只应在用户要求提交时创建提交,不能把无关
修改一并暂存。任意 Git CLI 写入不继承这项豁免,`push`、强推、`reset --hard`、`clean`
等仍受原有风险规则保护。审批由本地规则判定，无需额外调用模型。

## 6. 失败与展示

命令结果增加不破坏旧解析的可选字段:

```jsonc
{
  "sandboxed": true,
  "sandboxKind": "macos-seatbelt",
  "sandboxDenied": false
}
```

疑似由系统策略拒绝时返回 `sandboxDenied=true`,并在终端卡片中显示受限执行原因。
不得自动使用 full access 重跑。需要更高权限时,由 LLM 发起新的显式审批;批准后
只重试审批卡中展示的同一条调用。

## 7. 验收标准

以下为 macOS 项目沙箱验收；Windows 不宣称具备这些隔离能力。

- 未知直接 CLI 在 Auto 下无需仅因命令名未知而审批。
- 命令可以正常读写授权 Project。
- 命令不能通过绝对路径、`..` 或符号链接读写 Project 外文件。
- `go test`、前端 build/test、Git 只读和 Python test 可运行。
- Git `clone/fetch/pull` 与依赖下载可在 Auto 沙箱中访问外部网络。
- 结构化 Git 暂存、取消暂存和普通提交在 Auto 下不产生审批事件,Ask 下仍需审批;
  两种模式均不能绕过路径、空提交和提交漂移校验。
- 本地开发服务器可启动、轮询并停止。
- timeout/cancel 能终止整个沙箱进程组。
- 已运行后台进程不受后续权限变化影响。
- 只有明确需要项目外路径、系统工具或用户凭证的命令在批准后绕过沙箱。
- 仅需确认的风险命令批准后仍在沙箱内运行。
- 没有其他授权目录的 Code 会话使用独立工作区，永久删除会话时清理。
- `full` 保持无沙箱执行语义。
- 沙箱不可用或策略生成失败时明确失败,不静默降级。

## 8. Go TLS 回归(2026-09-12)

已复现:同一自签名测试证书在 host 返回正常的不受信任错误,沙箱返回
`x509: OSStatus -26276`;真实冷缓存 `go mod download` 在访问公共模块元数据时出现同一错误。
逐项对照发现仅增加 `com.apple.trustd` 无效,增加 `com.apple.trustd.agent` 后恢复系统信任评估。
最终只加入后者,不关闭 TLS 或模块校验,不引入 host 重试或缓存共享路径。

- `TestMacOSCommandSandboxSystemTrust`:不联网、不安装 CA,验证 host 与 sandbox 都正常拒绝
  未受信任的自签名证书,避免把证书校验失败误判为信任服务不可达。
- `TestMacOSCommandSandboxGoModuleTLS`:显式启用的联网验收,在临时项目中下载 `yaml.v3`,验证
  模块校验、冷缓存测试、跨 runner 的缓存路径稳定性,以及 `GOPROXY=off` 时的热缓存测试。
  临时模块缓存用 Go 自带的清理命令移除,不触及真实项目或用户缓存。

该联网用例默认跳过;联网验收单独启用:

```sh
PUDDING_SANDBOX_NETWORK_TEST=1 go test -tags 'sqlite_fts5 webrtcaec' ./internal/tool -run '^TestMacOSCommandSandboxGoModuleTLS$' -count=1 -v
```

本次环境的 `sum.golang.org` 在 host 上也有独立的 TLS 连接失败;联网验收显式设置
`GOSUMDB=sum.golang.google.cn`,使用 Go 支持的官方别名和同一签名校验身份后通过。
该设置只用于测试,不改变产品默认网络配置,也不是失败后的自动切换。

### 编程工具回归入口

在项目沙箱内可运行 `make test-code-unit`，覆盖命令参数、日志预览、尾部读取和缓存路径逻辑。
它是快速回归子集，运行原生进程、PTY 和 Seatbelt 的集成用例使用宿主环境中的
`make test-code-host`。两者可通过 `TESTARGS='-count=1 -v'` 追加测试参数。
全仓验证使用 `make test`。

在 Pudding 沙箱内再运行依赖 `sandbox-exec` 或分配 PTY 的测试，会受到外层权限限制。
这类失败应在宿主入口复测，并保留测试断言。

package tool

import (
	"runtime"

	"github.com/teatak/pudding-core/internal/winsandbox"
)

func commandRunDescription() string {
	const result = " For host access, briefly state the task, observed blocker, write targets and any changes since the last run in host_access_reason. Omit secrets and raw logs. Check exitCode, signal, timedOut and cancelled; ok alone does not verify success. Run tests directly: pipelines, negation or masked exits can hide failures (verificationWarning). For large output read outputFiles via file_slice/file_search; result_ref contains the bounded result. Poll yielded foreground work via builtin_command_session until done before ending the turn. If the tool connection times out without a process ID, use builtin_command_session(action=list) to check this session's managed processes. Use background=true for work that must survive the turn."
	if runtime.GOOS == "windows" {
		if winsandbox.Enabled() {
			return "Run PowerShell 7 in the Windows project sandbox by default. Ask requires approval. Auto can run a single verified read-only project query without approval. Use $env:TEMP for scope=temp files. Request execution=host with host_access_reason only when host access is necessary. No profiles, tty or shell background operators." + result
		}
		return "Run one PowerShell 7 command with execution=host and a concrete host_access_reason. Ask/Auto require approval per call. Use $env:TEMP for session files shared with scope=temp file tools. Use $env:NAME and & for quoted executables. No shell nesting, profiles, tty or shell background operators. Save long commands as project scripts; never switch shells to evade a refusal." + result
	}
	return "Run one POSIX /bin/sh command in the project sandbox. Start tests and builds here. Reuse authorized directories and request only missing ones. For public JSON metadata, run curl -q -fsSL -- 'URL' on its own and read fields from the response. Use host only for an invocation needing host services or credentials, with a concrete reason. For macOS process identity, use ps -p PID -o pid=,ppid=,lstart=,etime=,stat=,ucomm= with one numeric PID. Full command lines can expose secrets. Use $TMPDIR for session files shared across commands and scope=temp file tools. Avoid shared /tmp. Use python3 -m pip install --user for sandbox dependencies. Homebrew and common toolchain directories are already on PATH. Try the executable directly before overriding PATH. Keep TLS verification enabled." + result
}

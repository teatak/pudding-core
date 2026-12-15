package tool

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/teatak/pudding-core/internal/winsandbox"
	"mvdan.cc/sh/v3/syntax"
)

type RiskClass string

const (
	RiskClassRead        RiskClass = "read"
	RiskClassWrite       RiskClass = "write"
	RiskClassDestructive RiskClass = "destructive"
	RiskClassCommand     RiskClass = "command"
)

type ToolRisk struct {
	Class                RiskClass           `json:"class"`
	Operation            string              `json:"operation"`
	Scope                string              `json:"scope"`
	Paths                []string            `json:"paths,omitempty"`
	Summary              string              `json:"summary"`
	LowRisk              bool                `json:"lowRisk,omitempty"`
	ApprovalReasons      []string            `json:"approvalReasons,omitempty"`
	ApprovalTriggers     map[string][]string `json:"-"`
	AutoHostQuery        bool                `json:"-"`
	hostAccessRequired   bool
	requiredProjectPaths []string
}

func ClassifyToolCall(name string, raw json.RawMessage) (ToolRisk, bool) {
	return classifyToolCall(name, raw, nil)
}

// ClassifyToolCallForProject uses the authorized roots to distinguish an
// in-project absolute path from a real project escape.
func ClassifyToolCallForProject(name string, raw json.RawMessage, projectDirs []string, managedDirs ...string) (ToolRisk, bool) {
	return classifyToolCall(name, raw, projectDirs, managedDirs...)
}

func classifyToolCall(name string, raw json.RawMessage, projectDirs []string, managedDirs ...string) (ToolRisk, bool) {
	if name == ComputerUseApp {
		args, err := decodeComputerUseAppArgs(raw)
		if err != nil {
			return ToolRisk{}, false
		}
		return ToolRisk{
			Class: RiskClassWrite, Operation: "computer_use_app", Scope: "computer",
			Paths: compactRiskPaths(args.AppID), Summary: "Start or access one local macOS application.",
		}, true
	}
	if name == ComputerQuitApp {
		args, err := decodeComputerQuitAppArgs(raw)
		if err != nil {
			return ToolRisk{}, false
		}
		return ToolRisk{
			Class: RiskClassWrite, Operation: "computer_quit_app", Scope: "computer",
			Paths: compactRiskPaths(args.LaunchID), Summary: "Normally quit one session-owned macOS application.",
		}, true
	}
	if name == ComputerObserve {
		args, err := decodeComputerObserveArgs(raw)
		if err != nil {
			return ToolRisk{}, false
		}
		return ToolRisk{
			Class: RiskClassRead, Operation: "computer_observe", Scope: "computer",
			Paths:   compactRiskPaths(args.AppID, fmt.Sprintf("window:%d", args.WindowID)),
			Summary: "Read one local macOS application window.",
		}, true
	}
	if name == ComputerAct {
		args, err := decodeComputerActArgs(raw)
		if err != nil {
			return ToolRisk{}, false
		}
		paths := []string{args.AppID, fmt.Sprintf("window:%d", args.WindowID)}
		for _, action := range args.Actions {
			paths = append(paths, action.ElementID)
		}
		operation := "computer_" + args.Actions[0].Type
		summary := "Perform one action in a local macOS application."
		if len(args.Actions) > 1 {
			operation = "computer_actions"
			summary = "Perform ordered actions in a local macOS application."
		}
		return ToolRisk{
			Class: RiskClassWrite, Operation: operation, Scope: "computer",
			Paths: compactRiskPaths(paths...), Summary: summary,
		}, true
	}
	if name == PluginSave {
		request, err := decodePluginSaveRequest(raw)
		if err != nil {
			return ToolRisk{}, false
		}
		summary := "Create an installed plugin package."
		if request.Operation == "update" {
			summary = "Replace an installed plugin package."
		}
		return ToolRisk{
			Class:     RiskClassWrite,
			Operation: "plugin_save",
			Scope:     "plugin",
			Paths:     compactRiskPaths(request.PluginID),
			Summary:   summary,
		}, true
	}
	if name == CodeSymbols || name == CodeDefinition || name == CodeReferences || name == CodeDiagnostics || name == CodeRename {
		return classifyCodeReadCall(name, raw)
	}
	if name == CommandRun {
		return classifyCommandCall(raw, projectDirs, managedDirs...)
	}
	if name == FileCopy {
		args, err := decodeFileCopyArgs(raw)
		if err != nil {
			return ToolRisk{}, false
		}
		summary := "Copy a file or directory into the project."
		if args.Overwrite {
			summary = "Copy a file or directory into the project and replace the destination."
		}
		return ToolRisk{Class: RiskClassWrite, Operation: "copy", Scope: args.To.Scope,
			Paths: compactRiskPaths(args.To.Path), Summary: summary, LowRisk: true}, true
	}
	if name == GitStatus || name == GitDiff || name == GitLog {
		return classifyGitReadCall(name, raw)
	}
	if name == GitStage || name == GitUnstage || name == GitCommit {
		return classifyGitWriteCall(name, raw)
	}
	if name == FilePatch {
		baseRisk := ToolRisk{
			Class:     RiskClassWrite,
			Operation: "file_patch",
			Scope:     managedScopeProject,
			Summary:   "Apply a multi-file patch to project files.",
			LowRisk:   true,
		}
		args, argumentErr := decodeFilePatchArgs(raw)
		if argumentErr != nil || len(args.Files) == 0 || len(args.Files) > patchMaxFiles {
			return baseRisk, true
		}
		switch args.Scope {
		case managedScopeProject:
		case managedScopeWidget:
			baseRisk.Summary = "Edit one widget draft source file."
		case managedScopeTemp:
			baseRisk.Summary = "Patch files in this session's scratch directory."
		default:
			return baseRisk, true
		}
		baseRisk.Scope = args.Scope
		paths := make([]string, 0, len(args.Files))
		destructive := false
		for _, file := range args.Files {
			path := file.Path
			if strings.TrimSpace(path) == "" {
				return baseRisk, true
			}
			paths = append(paths, path)
			destructive = destructive || strings.TrimSpace(file.Action) == "delete"
		}
		if destructive {
			summary := "Apply a multi-file patch that deletes project files."
			if args.Scope == managedScopeWidget {
				summary = "Delete one widget draft source file."
			} else if args.Scope == managedScopeTemp {
				summary = "Delete files in this session's scratch directory."
			}
			return ToolRisk{
				Class:     RiskClassDestructive,
				Operation: "file_patch",
				Scope:     args.Scope,
				Paths:     compactRiskPaths(paths...),
				Summary:   summary,
			}, true
		}
		baseRisk.Paths = compactRiskPaths(paths...)
		return baseRisk, true
	}
	var args struct {
		Scope         string `json:"scope"`
		Path          string `json:"path"`
		AttachmentKey string `json:"attachmentKey"`
		FromPath      string `json:"from_path"`
		ToPath        string `json:"to_path"`
		Recursive     bool   `json:"recursive"`
		Overwrite     bool   `json:"overwrite"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil {
		return ToolRisk{}, false
	}
	args.Scope = strings.TrimSpace(args.Scope)
	if !isProjectFileScope(args.Scope) {
		return ToolRisk{}, false
	}
	args.Scope = managedScopeProject
	switch name {
	case AttachmentExport:
		path := args.Path
		if strings.TrimSpace(path) == "" || strings.TrimSpace(args.AttachmentKey) == "" {
			return ToolRisk{}, false
		}
		summary := "Export a session attachment to a project file."
		if args.Overwrite {
			summary = "Export a session attachment and overwrite the destination project file."
		}
		return ToolRisk{Class: RiskClassWrite, Operation: "attachment_export", Scope: args.Scope, Paths: compactRiskPaths(path), Summary: summary, LowRisk: true}, true
	case FileWrite:
		path := args.Path
		return ToolRisk{Class: RiskClassWrite, Operation: "write", Scope: args.Scope, Paths: compactRiskPaths(path), Summary: "Overwrite a project file.", LowRisk: true}, true
	case FileDelete:
		path := args.Path
		summary := "Delete a project file."
		if args.Recursive {
			summary = "Delete a project path recursively."
		}
		return ToolRisk{Class: RiskClassDestructive, Operation: "delete", Scope: args.Scope, Paths: compactRiskPaths(path), Summary: summary}, true
	case FileMove:
		summary := "Move or rename a project path."
		if args.Overwrite {
			summary = "Move a project path and overwrite the destination."
		}
		return ToolRisk{Class: RiskClassWrite, Operation: "move", Scope: args.Scope, Paths: compactRiskPaths(args.FromPath, args.ToPath), Summary: summary, LowRisk: true}, true
	default:
		return ToolRisk{}, false
	}
}

func classifyCodeReadCall(name string, raw json.RawMessage) (ToolRisk, bool) {
	var args struct {
		Scope string   `json:"scope"`
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Scope) != managedScopeProject {
		return ToolRisk{}, false
	}
	paths := args.Paths
	if path := args.Path; strings.TrimSpace(path) != "" {
		paths = append(paths, path)
	}
	if name == CodeRename {
		return ToolRisk{
			Class:     RiskClassWrite,
			Operation: "code_rename",
			Scope:     managedScopeProject,
			Paths:     compactRiskPaths(paths...),
			Summary:   "Rename a project symbol and update its references.",
			LowRisk:   true,
		}, true
	}
	return ToolRisk{
		Class:     RiskClassRead,
		Operation: strings.TrimPrefix(name, "builtin_"),
		Scope:     managedScopeProject,
		Paths:     compactRiskPaths(paths...),
		Summary:   "Read semantic code information from the project language server.",
		LowRisk:   true,
	}, true
}

func classifyGitWriteCall(name string, raw json.RawMessage) (ToolRisk, bool) {
	operation := "git_commit"
	summary := "Create a Git commit from the reviewed staged changes."
	paths := []string(nil)
	if name == GitStage || name == GitUnstage {
		action := "stage"
		operation = "git_stage"
		summary = "Stage explicit project files in Git."
		if name == GitUnstage {
			action = "unstage"
			operation = "git_unstage"
			summary = "Unstage explicit project files without changing the worktree."
		}
		args, err := decodeGitPathsArgs(raw, action)
		if err != nil {
			return ToolRisk{}, false
		}
		paths = compactRiskPaths(args.Paths...)
	} else if _, err := decodeGitCommitArgs(raw); err != nil {
		return ToolRisk{}, false
	}
	return ToolRisk{
		Class:     RiskClassWrite,
		Operation: operation,
		Scope:     managedScopeProject,
		Paths:     paths,
		Summary:   summary,
		// Structured Git writes validate literal paths and repository bounds;
		// commits retain their prepared-index check even without a human prompt.
		LowRisk: true,
	}, true
}

func classifyGitReadCall(name string, raw json.RawMessage) (ToolRisk, bool) {
	var args gitBaseArgs
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Scope) != managedScopeProject {
		return ToolRisk{}, false
	}
	operation := strings.TrimPrefix(name, "builtin_")
	summary := "Read Git repository data."
	switch name {
	case GitStatus:
		summary = "Read Git worktree status."
	case GitDiff:
		summary = "Read Git changes."
	case GitLog:
		summary = "Read Git commit history."
	}
	return ToolRisk{
		Class:     RiskClassRead,
		Operation: operation,
		Scope:     managedScopeProject,
		Paths:     compactRiskPaths(args.CWD),
		Summary:   summary,
		LowRisk:   true,
	}, true
}

func classifyCommandCall(raw json.RawMessage, projectDirs []string, managedDirs ...string) (ToolRisk, bool) {
	args, err := decodeCommandRunArgs(raw)
	if err != nil {
		return ToolRisk{}, false
	}
	if runtime.GOOS == "windows" {
		return windowsCommandRisk(args, projectDirs), true
	}
	analysis, err := analyzeCommandPolicy(args.Command, 0)
	if err != nil {
		return ToolRisk{}, false
	}
	operation := "shell"
	if len(analysis.Commands) == 1 && len(analysis.Commands[0].Argv) > 0 && analysis.Commands[0].Argv[0] != unknownPolicyWord {
		operation = commandOperation(analysis.Commands[0].Argv[0])
	}
	risk := ToolRisk{
		Class:     RiskClassCommand,
		Operation: operation,
		Scope:     managedScopeProject,
		Paths:     compactRiskPaths(args.CWD),
		Summary:   "Run project command: " + compactShellCommand(args.Command),
		// Eligible for Auto within the sandbox, not a proof of read-only code.
		// Ask still confirms command execution.
		LowRisk: true,
	}
	if len(normalizeProjectDirs(projectDirs)) > 0 {
		cwd, err := resolveCommandCWD(projectDirs, args.CWD)
		if err != nil {
			// ApprovalDetails reports the same path error as execution. An
			// ambiguous cwd must not become a request for more project access.
			return risk, true
		}
		args.CWD = cwd
		risk.Paths = compactRiskPaths(cwd)
	}
	// Session artifacts are approved command operands, not project roots:
	// they never select cwd or authorize launching an executable.
	operandDirs := normalizeProjectDirs(append(append([]string(nil), projectDirs...), managedDirs...))
	commandArgvs := policyCommandArgvs(analysis.Commands)
	subjects := make(map[*syntax.CallExpr]string)
	for index, cmd := range append(analysis.Commands, analysis.wrappers...) {
		argv := unwrapCommand(cmd.Argv)
		if len(argv) == 0 || argv[0] == unknownPolicyWord {
			continue
		}
		if argv[0] == "env_print" || argv[0] == "command_query" {
			continue
		}
		effectiveCWD := resolvePolicyCWD(args.CWD, cmd.CWD)
		commandOperation := commandOperation(argv[0])
		executableAllowed := commandExecutableAllowedForAuto(argv[0], effectiveCWD, projectDirs)
		pathDirs := operandDirs
		if commandOperation == "cd" || commandOperation == "pushd" {
			// Directory changes select a working directory, not a data operand.
			pathDirs = projectDirs
		}
		outsidePaths := commandPathArgsOutsideProject(argv, effectiveCWD, pathDirs)
		if (commandOperation == "cd" || commandOperation == "pushd") && len(normalizeProjectDirs(projectDirs)) > 0 {
			roots := normalizeProjectDirs(projectDirs)
			cdBase := effectiveCWD
			if _, resolved, _, err := resolveProjectPath(roots, effectiveCWD, true, true); err == nil {
				cdBase = resolved
			}
			for _, path := range commandPathArgs(argv) {
				if path != unknownPolicyWord && !sandboxManagedPath(path) && !commandPathInsideProject(path, cdBase, roots) {
					outsidePaths = append(outsidePaths, resolveOutsideProjectPath(path, cdBase))
				}
			}
		}
		if !executableAllowed && !isBareCommand(argv[0]) {
			outsidePaths = append(outsidePaths, commandPathsOutsideProject([]string{argv[0]}, effectiveCWD, projectDirs)...)
		}
		sensitive := !executableAllowed || commandRequiresApproval(argv, cmd.call) || commandNeedsHostAccess(argv) || strings.Contains(argv[0], "$")
		commandLowRisk := !sensitive && len(outsidePaths) == 0
		risk.LowRisk = risk.LowRisk && commandLowRisk
		subject := commandOperation
		if len(analysis.Commands) > 1 && index < len(analysis.Commands) {
			subject = fmt.Sprintf("#%d %s", index+1, commandOperation)
		}
		subjects[cmd.call] = subject
		if !commandLowRisk {
			risk.ApprovalReasons = append(risk.ApprovalReasons, "sensitive_command")
			if isDestructiveCommand(commandOperation) {
				risk.addCommandTrigger("destructive_command", subject)
			} else if sensitive {
				risk.addCommandTrigger("sensitive_command", subject)
			}
			if len(outsidePaths) > 0 {
				risk.addCommandTrigger("outside_project", subject)
			}
		}
		// A download exemption never approves a compound download-and-execute
		// workflow. Review the complete command rather than only its HTTP segment.
		if (commandOperation == "curl" || commandOperation == "wget") && !downloadCompanionsAreNonExecuting(commandArgvs) {
			risk.LowRisk = false
			risk.ApprovalReasons = append(risk.ApprovalReasons, "download_and_execute")
			risk.addCommandTrigger("download_and_execute", subject)
		}
		risk.requiredProjectPaths = append(risk.requiredProjectPaths, outsidePaths...)
		risk.hostAccessRequired = risk.hostAccessRequired || commandNeedsHostAccess(argv)
		if isDestructiveCommand(commandOperation) {
			risk.Class = RiskClassDestructive
			risk.LowRisk = false
		}
		// Literal read operands also catch relative symlink escapes. Unknown
		// operands remain subject to the OS sandbox when actually accessed.
		if commandReadsSandboxSystemPaths(commandOperation) || commandOperation == "test" || commandOperation == "[" {
			for _, path := range commandPathArgs(argv) {
				if path != unknownPolicyWord && !sandboxManagedPath(path) {
					analysis.Redirections = append(analysis.Redirections, shellPolicyRedirection{
						Redirection: shellRedirection{Path: path},
						CWD:         cmd.CWD,
						call:        cmd.call,
					})
				}
			}
		}
	}
	for _, redir := range analysis.Redirections {
		effectiveCWD := resolvePolicyCWD(args.CWD, redir.CWD)
		if outsidePaths := commandRedirectionsOutsideProject([]shellRedirection{redir.Redirection}, effectiveCWD, operandDirs); len(outsidePaths) > 0 {
			risk.LowRisk = false
			risk.requiredProjectPaths = append(risk.requiredProjectPaths, outsidePaths...)
			subject := subjects[redir.call]
			if subject == "" {
				// A redirect on a block or by itself has no single command.
				subject = redir.operator
			}
			risk.addCommandTrigger("outside_project", subject)
		}
	}
	checkEnvironment := func(env map[string]string, pathPrefix string) {
		for _, key := range slices.Sorted(maps.Keys(env)) {
			value := env[key]
			if key == "PATH" && args.Execution == CommandExecutionSandbox {
				if pathPrefix != "" {
					value = pathPrefix
				}
				if readOnlyToolchainPATH(value, operandDirs) {
					continue
				}
			}
			if commandEnvKeyRequiresApproval(key, value, projectDirs) {
				risk.LowRisk = false
				risk.ApprovalReasons = append(risk.ApprovalReasons, "custom_environment")
				if validCommandEnvKey(key) {
					risk.addCommandTrigger("custom_environment", key)
				}
			}
		}
	}
	for _, environment := range analysis.Environments {
		checkEnvironment(environment.Env, environment.pathPrefix)
		effectiveCWD := resolvePolicyCWD(args.CWD, environment.CWD)
		if paths := commandEnvironmentOutsideProjectPaths(environment.Env, effectiveCWD, operandDirs); len(paths) > 0 {
			risk.LowRisk = false
			risk.requiredProjectPaths = append(risk.requiredProjectPaths, paths...)
		}
	}
	if len(args.Env) > 0 {
		risk.Summary = "Run project command with custom environment: " + compactShellCommand(args.Command)
		checkEnvironment(args.Env, "")
		if outsidePaths := commandEnvironmentOutsideProjectPaths(args.Env, args.CWD, operandDirs); len(outsidePaths) > 0 {
			risk.requiredProjectPaths = append(risk.requiredProjectPaths, outsidePaths...)
		}
	}
	if args.Background {
		risk.Operation = "process_start"
		risk.Summary = "Start background project command: " + compactShellCommand(args.Command)
		if args.TTY {
			risk.Summary = "Start interactive project command: " + compactShellCommand(args.Command)
		}
	}
	if risk.Class == RiskClassDestructive {
		risk.ApprovalReasons = append(risk.ApprovalReasons, "destructive_command")
		risk.Summary = "Run destructive project command: " + compactShellCommand(args.Command)
	}
	if args.Execution == CommandExecutionHost {
		// Only host execution itself may require consent. Keep general host
		// calls high-risk, including this query under Ask.
		risk.AutoHostQuery = risk.LowRisk && len(risk.requiredProjectPaths) == 0 && risk.Operation == "ps" && hostProcessQuery(args) != nil
		risk.ApprovalReasons = append(risk.ApprovalReasons, "host_execution")
		risk.LowRisk = false
		risk.Paths = compactRiskPaths(append(risk.Paths, risk.requiredProjectPaths...)...)
		risk.Summary = "Run one command outside the project sandbox: " + compactShellCommand(args.Command)
	}
	risk.requiredProjectPaths = compactRiskPaths(risk.requiredProjectPaths...)
	if len(risk.requiredProjectPaths) > 0 {
		risk.ApprovalReasons = append(risk.ApprovalReasons, "outside_project")
	}
	risk.ApprovalReasons = compactRiskPaths(risk.ApprovalReasons...)
	return risk, true
}

// NeedsDirectoryAccess includes explicit host requests with an operand outside
// the allowed roots, even when no sandbox access plan was prepared.
func (risk ToolRisk) NeedsDirectoryAccess() bool {
	return len(risk.requiredProjectPaths) > 0
}

// Only the program name, variable name or redirection operator is sent to the card.
func (risk *ToolRisk) addCommandTrigger(reason, name string) {
	if risk.ApprovalTriggers == nil {
		risk.ApprovalTriggers = make(map[string][]string)
	}
	if !slices.Contains(risk.ApprovalTriggers[reason], name) {
		risk.ApprovalTriggers[reason] = append(risk.ApprovalTriggers[reason], name)
	}
}

// Start with review required. Only a successful PowerShell AST preflight
// can qualify a sandbox read for Auto. Never apply the POSIX classifier.
func windowsCommandRisk(args commandRunArgs, projectDirs []string) ToolRisk {
	operation := "shell"
	if args.Background {
		operation = "process_start"
	}
	cwd := args.CWD
	if resolved, err := resolveCommandCWD(projectDirs, cwd); err == nil {
		cwd = resolved
	}
	if args.Execution == CommandExecutionSandbox && winsandbox.Enabled() {
		return ToolRisk{
			Class: RiskClassCommand, Operation: operation, Scope: managedScopeProject,
			Paths: compactRiskPaths(cwd), LowRisk: false,
			Summary:         "Run PowerShell 7 in the Windows project sandbox: " + compactShellCommand(args.Command),
			ApprovalReasons: []string{"powershell_execution"},
		}
	}
	return ToolRisk{
		Class: RiskClassCommand, Operation: operation, Scope: managedScopeProject,
		Paths: compactRiskPaths(cwd), LowRisk: false,
		Summary:         "Run PowerShell 7 (x64 or ARM64) on the host without a project sandbox: " + compactShellCommand(args.Command),
		ApprovalReasons: []string{"host_execution"}, hostAccessRequired: true,
	}
}

func compactShellCommand(command string) string {
	return compactCommand([]string{strings.Join(strings.Fields(command), " ")})
}

func resolvePolicyCWDBoundary(roots []string, cwd string) (resolvedCWD string, cwdOutside bool, outsideBase string) {
	if len(roots) == 0 {
		return "", false, ""
	}
	_, resolved, _, err := resolveProjectPath(roots, cwd, true, true)
	if err == nil {
		return resolved, false, ""
	}
	if filepath.IsAbs(cwd) {
		if evaluated, evalErr := filepath.EvalSymlinks(cwd); evalErr == nil {
			return "", true, evaluated
		}
		return "", true, filepath.Clean(cwd)
	}
	return "", true, ""
}

func commandRedirectionsOutsideProject(redirections []shellRedirection, cwd string, projectDirs []string) []string {
	roots := normalizeProjectDirs(projectDirs)
	resolvedCWD, cwdOutside, outsideBase := resolvePolicyCWDBoundary(roots, cwd)
	var outside []string
	for _, redirection := range redirections {
		path := strings.TrimSpace(redirection.Path)
		if isSafeDeviceRedirection(path) {
			continue
		}
		if path == "" {
			outside = append(outside, "<empty redirection>")
			continue
		}
		if len(roots) == 0 {
			cleaned := filepath.Clean(path)
			if (filepath.IsAbs(path) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator))) &&
				(redirection.Writes || !commandPathReadableInSandbox(path)) {
				outside = append(outside, path)
			}
			continue
		}
		if cwdOutside {
			target := resolveOutsideProjectPath(path, outsideBase)
			isInside := filepath.IsAbs(target) && commandPathInsideProject(target, "", roots)
			if !isInside && (redirection.Writes || !commandPathReadableInSandbox(target)) {
				outside = append(outside, target)
			}
			continue
		}
		if !commandPathInsideProject(path, resolvedCWD, roots) &&
			(redirection.Writes || !commandPathReadableInSandbox(path)) {
			outside = append(outside, resolveOutsideProjectPath(path, resolvedCWD))
		}
	}
	return compactRiskPaths(outside...)
}

func isSafeDeviceRedirection(path string) bool {
	switch filepath.Clean(strings.TrimSpace(path)) {
	case "/dev/null", "/dev/stdin", "/dev/stdout", "/dev/stderr":
		return true
	default:
		return false
	}
}

func commandPathArgsOutsideProject(argv []string, cwd string, projectDirs []string) []string {
	if len(argv) == 0 {
		return nil
	}
	if operation := commandOperation(argv[0]); operation == "curl" || operation == "wget" {
		var outputs []shellRedirection
		for _, path := range parseCommandDownload(argv).outputs {
			outputs = append(outputs, shellRedirection{Path: path, Writes: true})
		}
		// Download destinations are writes, including relative symlink paths.
		// Reuse the redirection boundary rather than a read-path exemption.
		return commandRedirectionsOutsideProject(outputs, cwd, projectDirs)
	}
	paths := commandPathArgs(argv)
	outside := commandPathsOutsideProject(paths, cwd, projectDirs)
	// Check even relative traversal roots, including a symlink under cwd.
	if len(projectDirs) > 0 && len(outside) == 0 && commandOperation(argv[0]) == "find" && slices.Contains(argv, "-exec") {
		for _, path := range paths {
			if path != unknownPolicyWord && !commandPathInsideProject(path, cwd, projectDirs) {
				outside = append(outside, resolveOutsideProjectPath(path, cwd))
			}
		}
	}
	if !commandReadsSandboxSystemPaths(commandOperation(argv[0])) {
		return outside
	}
	filtered := outside[:0]
	for _, path := range outside {
		if !commandPathReadableInSandbox(path) {
			filtered = append(filtered, path)
		}
	}
	return filtered
}

func commandPathsOutsideProject(paths []string, cwd string, projectDirs []string) []string {
	roots := normalizeProjectDirs(projectDirs)
	resolvedCWD, cwdOutside, outsideBase := resolvePolicyCWDBoundary(roots, cwd)
	var outside []string
	for _, path := range paths {
		candidate := strings.TrimSpace(path)
		if index := strings.IndexByte(candidate, '='); index >= 0 {
			candidate = candidate[index+1:]
		}
		candidate = strings.Trim(candidate, "\"'")
		if candidate == "" || strings.Contains(candidate, unknownPolicyWord) {
			continue
		}
		if sandboxManagedPath(candidate) {
			continue
		}
		if cwdOutside {
			target := resolveOutsideProjectPath(candidate, outsideBase)
			if !filepath.IsAbs(target) || !commandPathInsideProject(target, "", roots) {
				outside = append(outside, target)
			}
			continue
		}
		cleaned := filepath.Clean(candidate)
		if filepath.IsAbs(candidate) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			if resolvedCWD == "" || !commandPathInsideProject(candidate, resolvedCWD, roots) {
				outside = append(outside, resolveOutsideProjectPath(candidate, resolvedCWD))
			}
		}
	}
	return compactRiskPaths(outside...)
}

func resolvePolicyCWD(baseCWD, logicalCWD string) string {
	if logicalCWD == "" {
		return baseCWD
	}
	if filepath.IsAbs(logicalCWD) {
		return filepath.Clean(logicalCWD)
	}
	if baseCWD == "" {
		return filepath.Clean(logicalCWD)
	}
	return filepath.Clean(filepath.Join(baseCWD, logicalCWD))
}

func resolveOutsideProjectPath(rawPath, baseCWD string) string {
	candidate := strings.TrimSpace(rawPath)
	if candidate == "" {
		return ""
	}
	if filepath.IsAbs(candidate) {
		return filepath.Clean(candidate)
	}
	if baseCWD != "" && filepath.IsAbs(baseCWD) {
		return filepath.Clean(filepath.Join(baseCWD, candidate))
	}
	return candidate
}

func policyCommandArgvs(cmds []shellPolicyCommand) [][]string {
	argvs := make([][]string, len(cmds))
	for i, cmd := range cmds {
		argvs[i] = cmd.Argv
	}
	return argvs
}

func commandReadsSandboxSystemPaths(operation string) bool {
	switch operation {
	case "cat", "ls", "stat", "wc", "du", "file", "readlink", "realpath", "head", "tail", "cut", "diff":
		return true
	default:
		return false
	}
}

func commandPathArgs(argv []string) []string {
	if len(argv) < 2 {
		return nil
	}
	operation := commandOperation(argv[0])
	args := argv[1:]
	switch operation {
	case "mkdir", "touch", "cp", "mv", "rm", "rmdir", "unlink", "shred", "truncate",
		"cat", "ls", "stat", "wc", "du", "file", "readlink", "realpath", "head", "tail", "cut", "diff":
		return commandNonOptionArgs(args, 0)
	case "test", "[":
		if path, ok := commandTestPath(argv); ok {
			return []string{path}
		}
		return nil
	case "chmod", "chown", "chgrp":
		return commandNonOptionArgs(args, 1)
	case "cd", "pushd":
		return commandNonOptionArgs(args, 0)
	case "dd":
		var paths []string
		for _, arg := range args {
			if strings.HasPrefix(arg, "if=") || strings.HasPrefix(arg, "of=") {
				paths = append(paths, arg)
			}
		}
		return paths
	case "find":
		var paths []string
		// find's traversal flags precede its roots, not its predicates.
		for len(args) > 0 && containsAnyArg([]string{args[0]}, "-H", "-L", "-P", "-E", "-X", "-s") {
			args = args[1:]
		}
		for _, arg := range args {
			arg = strings.TrimSpace(arg)
			if arg == "" {
				continue
			}
			if strings.HasPrefix(arg, "-") || arg == "!" || arg == "(" {
				break
			}
			paths = append(paths, arg)
		}
		return paths
	case "python", "python3", "py":
		return commandScriptPath(args, "-c", "-m")
	case "node":
		return commandScriptPath(args, "-e", "--eval", "-p", "--print")
	case "deno":
		if commandSubcommand(args) == "eval" {
			return nil
		}
		return commandScriptPath(args, "-e", "--eval")
	case "ruby", "perl", "php", "lua", "luajit", "julia", "elixir", "swift", "r", "rscript":
		return commandScriptPath(args, "-e", "-r", "--eval")
	case "sh", "bash", "zsh", "dash", "ksh", "fish":
		return commandScriptPath(args, "-c", "-lc")
	case "git":
		var paths []string
		for index := 0; index < len(args); index++ {
			arg := strings.TrimSpace(args[index])
			switch {
			case arg == "-C" && index+1 < len(args):
				index++
				paths = append(paths, args[index])
			case strings.HasPrefix(arg, "--git-dir="), strings.HasPrefix(arg, "--work-tree="):
				paths = append(paths, arg)
			}
		}
		return paths
	case "go":
		subcommand := commandSubcommand(args)
		switch subcommand {
		case "build", "clean", "generate", "install", "list", "run", "test", "vet":
			for index, arg := range args {
				if strings.EqualFold(strings.TrimSpace(arg), subcommand) {
					return commandGoPathArgs(args[index+1:])
				}
			}
		}
		return nil
	default:
		return nil
	}
}

func commandTestPath(argv []string) (string, bool) {
	if len(argv) > 0 && commandOperation(argv[0]) == "[" {
		if argv[len(argv)-1] != "]" {
			return "", false
		}
		argv = argv[:len(argv)-1]
	}
	if len(argv) == 3 && containsAnyArg(argv[1:2], "-e", "-f", "-d", "-L", "-r", "-w", "-x", "-s") {
		return argv[2], true
	}
	return "", false
}

func commandNonOptionArgs(args []string, skip int) []string {
	paths := make([]string, 0, len(args))
	optionsEnded := false
	for _, arg := range args {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		if !optionsEnded && arg == "--" {
			optionsEnded = true
			continue
		}
		if !optionsEnded && strings.HasPrefix(arg, "-") {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		paths = append(paths, arg)
	}
	return paths
}

func commandGoPathArgs(args []string) []string {
	var paths []string
	for index := 0; index < len(args); index++ {
		arg := strings.TrimSpace(args[index])
		if arg == "" {
			continue
		}
		if arg == "--" {
			return append(paths, args[index+1:]...)
		}
		if strings.HasPrefix(arg, "-") {
			if !strings.Contains(arg, "=") && !containsAnyArg([]string{arg},
				"-a", "-asan", "-cover", "-failfast", "-json", "-msan", "-n",
				"-race", "-short", "-v", "-work", "-x") {
				index++
			}
			continue
		}
		paths = append(paths, arg)
	}
	return paths
}

func commandScriptPath(args []string, inlineOptions ...string) []string {
	for index := 0; index < len(args); index++ {
		arg := strings.TrimSpace(args[index])
		if arg == "" {
			continue
		}
		if containsAnyArg([]string{arg}, inlineOptions...) || containsAttachedShortOption([]string{arg}, inlineOptions...) {
			return nil
		}
		if arg == "--" {
			if index+1 < len(args) {
				return []string{args[index+1]}
			}
			return nil
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return []string{arg}
	}
	return nil
}

func commandPathInsideProject(rawPath, resolvedCWD string, projectDirs []string) bool {
	target := rawPath
	if !filepath.IsAbs(target) {
		target = filepath.Join(resolvedCWD, target)
	}
	_, _, _, err := resolveProjectPath(projectDirs, target, true, true)
	return err == nil
}

func commandOperation(executable string) string {
	name := strings.ToLower(filepath.Base(strings.TrimSpace(executable)))
	return strings.TrimSuffix(name, ".exe")
}

func isDestructiveCommand(operation string) bool {
	switch operation {
	case "rm", "rmdir", "unlink", "shred", "truncate", "dd", "mkfs", "diskutil", "format", "del", "erase", "shutdown", "reboot", "kill", "pkill", "taskkill":
		return true
	default:
		return false
	}
}

func commandRequiresApproval(argv []string, call *syntax.CallExpr) bool {
	if len(argv) == 0 {
		return true
	}
	operation := commandOperation(argv[0])
	args := argv[1:]
	if isDestructiveCommand(operation) || isAlwaysRiskyCommand(operation) || commandRequestsWildcardBind(args) {
		return true
	}
	switch operation {
	case "git":
		if len(args) > 0 && args[0] == "show-ref" && (argv[0] == "git" || argv[0] == "/usr/bin/git") {
			for _, flag := range args[1:] {
				switch flag {
				case "--tags", "--heads", "--branches", "--head", "--hash", "--dereference":
				default:
					return true
				}
			}
			return false
		}
		return !isLowRiskGitCommand(args)
	case "xcrun":
		// Other forms can launch a developer tool.
		return runtime.GOOS != "darwin" || (argv[0] != "xcrun" && argv[0] != "/usr/bin/xcrun") || !slices.Equal(args, []string{"--show-sdk-path"})
	case "find":
		if slices.Contains(args, "-exec") {
			return !isReadOnlyFindExec(argv, call)
		}
		return !isReadOnlyFind(args)
	case "fd", "fdfind":
		return containsAnyArg(args, "-x", "-X") || containsArgPrefix(args, "--exec", "--exec-batch")
	case "rg":
		return containsArgPrefix(args, "--pre", "--hostname-bin")
	case "go":
		return commandSubcommand(args) == "env" && containsAnyArg(args, "-w", "-u")
	case "npm", "pnpm", "yarn", "bun", "cargo":
		return commandHasPublishingArgument(args)
	case "gem":
		return commandSubcommand(args) == "push"
	case "twine":
		return commandSubcommand(args) == "upload"
	case "curl", "wget":
		return !parseCommandDownload(argv).plain
	case "sh", "bash", "zsh", "dash", "ksh", "fish", "powershell", "pwsh", "cmd":
		// Shell code has the same sandbox authority as Python/Node code.
		// Literal bodies are independently inspected for explicit hazards.
		return false
	case "awk", "gawk", "mawk", "nawk":
		return awkRequiresApproval(args)
	default:
		return false
	}
}

func commandNeedsHostAccess(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	operation := commandOperation(argv[0])
	args := argv[1:]
	switch operation {
	case "sudo", "doas", "su", "launchctl", "systemsetup", "networksetup", "scutil", "csrutil", "nvram",
		"mount", "umount", "hdiutil", "diskutil", "mkfs", "security", "ssh-add", "gpg", "pass",
		"open", "osascript", "pbpaste", "ssh", "scp", "sftp", "ftp",
		"gh", "glab", "docker", "podman", "kubectl", "helm", "terraform", "tofu", "ansible", "ansible-playbook",
		"brew", "port":
		return true
	case "git":
		switch commandSubcommand(args) {
		case "push", "credential", "credential-cache", "credential-store":
			return true
		}
	case "npm", "pnpm", "yarn", "bun", "cargo":
		return commandHasPublishingArgument(args)
	case "gem":
		return commandSubcommand(args) == "push"
	case "twine":
		return commandSubcommand(args) == "upload"
	}
	return false
}

func commandExecutableAllowedForAuto(executable, cwd string, projectDirs []string) bool {
	if isBareCommand(executable) {
		return true
	}
	roots := normalizeProjectDirs(projectDirs)
	if len(roots) > 0 {
		_, resolvedCWD, _, err := resolveProjectPath(roots, cwd, true, true)
		if err == nil && commandPathInsideProject(executable, resolvedCWD, roots) {
			return true
		}
	}
	// Launching a sandbox-readable executable is not a request to write to its
	// installation directory. Use the runner's read policy, not a second list.
	return commandPathReadableInSandbox(executable)
}

func isAlwaysRiskyCommand(operation string) bool {
	switch operation {
	case "sudo", "doas", "su", "launchctl", "systemsetup", "networksetup", "scutil", "csrutil", "nvram",
		"mount", "umount", "hdiutil", "chmod", "chown", "chgrp", "security", "ssh-add", "gpg", "pass",
		"open", "osascript", "pbpaste", "ssh", "scp", "sftp", "ftp", "nc", "ncat", "socat", "rsync",
		"gh", "glab", "docker", "podman", "kubectl", "helm", "terraform", "tofu", "ansible", "ansible-playbook",
		"brew", "port", "xargs", "parallel", "env",
		"script", "setsid", "daemon", "chronic", "chpst",
		"ionice", "taskset", "watch", "busybox", "toybox":
		return true
	default:
		return false
	}
}

func unwrapCommand(argv []string) []string {
	current := argv
	for len(current) > 0 {
		op := commandOperation(current[0])
		args := current[1:]
		switch op {
		case "time":
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				args = args[1:]
			}
			if len(args) == 0 {
				return nil
			}
			current = args
		case "timeout", "gtimeout":
			idx := 0
			for idx < len(args) && strings.HasPrefix(args[idx], "-") {
				if args[idx] == "-k" || args[idx] == "--kill-after" || args[idx] == "-s" || args[idx] == "--signal" {
					idx += 2
				} else {
					idx++
				}
			}
			if idx < len(args) {
				idx++
			}
			if idx >= len(args) {
				return nil
			}
			current = args[idx:]
		case "nice":
			idx := 0
			for idx < len(args) && strings.HasPrefix(args[idx], "-") {
				if args[idx] == "-n" {
					idx += 2
				} else {
					idx++
				}
			}
			if idx >= len(args) {
				return nil
			}
			current = args[idx:]
		case "nohup":
			if len(args) == 0 {
				return nil
			}
			current = args
		case "caffeinate":
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				if args[0] == "-t" || args[0] == "-w" {
					if len(args) > 1 {
						args = args[2:]
					} else {
						args = nil
					}
				} else {
					args = args[1:]
				}
			}
			if len(args) == 0 {
				return nil
			}
			current = args
		case "arch":
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				args = args[1:]
			}
			if len(args) == 0 {
				return nil
			}
			current = args
		case "stdbuf", "unbuffer":
			idx := 0
			for idx < len(args) && strings.HasPrefix(args[idx], "-") {
				if args[idx] == "-i" || args[idx] == "-o" || args[idx] == "-e" {
					idx += 2
				} else {
					idx++
				}
			}
			if idx >= len(args) {
				return nil
			}
			current = args[idx:]
		case "command":
			idx := 0
			isQuery := false
			for idx < len(args) && strings.HasPrefix(args[idx], "-") {
				if args[idx] == "-v" || args[idx] == "-V" {
					isQuery = true
				}
				idx++
			}
			if isQuery {
				return []string{"command_query"}
			}
			if idx >= len(args) {
				return nil
			}
			current = args[idx:]
		case "env":
			idx := 0
			envMap := make(map[string]string)
			hasComplexFlag := false
			for idx < len(args) && strings.HasPrefix(args[idx], "-") {
				arg := args[idx]
				if arg == "-u" || arg == "--unset" {
					idx += 2
					continue
				}
				if strings.HasPrefix(arg, "-u") || strings.HasPrefix(arg, "--unset=") {
					idx++
					continue
				}
				if arg == "-i" || arg == "--ignore-environment" || arg == "-" || arg == "-0" || arg == "--null" || arg == "-v" {
					idx++
					continue
				}
				// 任何带值选项如 -S, --split-string, -C, --chdir, -P 等无法可靠安全解析的选项，保守拒绝解包要求审批
				hasComplexFlag = true
				break
			}
			if hasComplexFlag {
				return current
			}
			for idx < len(args) && strings.Contains(args[idx], "=") && !strings.HasPrefix(args[idx], "-") {
				parts := strings.SplitN(args[idx], "=", 2)
				envMap[parts[0]] = parts[1]
				idx++
			}
			if commandEnvironmentRequiresApproval(envMap) {
				return current
			}
			if idx >= len(args) {
				return []string{"env_print"}
			}
			subCmd := args[idx:]
			if len(subCmd) == 0 || !isBareExecutableName(subCmd[0]) {
				return current
			}
			current = subCmd
		default:
			return current
		}
	}
	return current
}

func isBareExecutableName(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && !strings.ContainsAny(name, "/\\ \t\r\n")
}

func awkRequiresApproval(args []string) bool {
	if containsAnyArg(args, "-f", "--file") || containsArgPrefix(args, "--file") {
		return false
	}
	script := extractAwkInlineScript(args)
	if script == "" {
		return true
	}
	return isRiskyAwkScript(script)
}

func extractAwkInlineScript(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		if arg == "" {
			continue
		}
		if arg == "-F" || arg == "-v" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-F") || strings.HasPrefix(arg, "-v") {
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return arg
	}
	return ""
}

func isRiskyAwkScript(script string) bool {
	lower := strings.ToLower(script)
	for _, pattern := range []string{"system", "getline", "close", "environ", "extension", "@", "fflush"} {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	// Before the first action, > is a pattern comparison, not print redirection.
	// Keep actions conservative; distinguishing their expressions from output
	// redirection would require an AWK parser, not a shell/substring heuristic.
	_, action, hasAction := strings.Cut(script, "{")
	if (hasAction && strings.Contains(action, ">")) || strings.Contains(script, "|") {
		return true
	}
	return false
}

func commandEnvironmentRequiresApproval(env map[string]string) bool {
	for key, value := range env {
		key = strings.ToUpper(strings.TrimSpace(key))
		trimmedVal := strings.TrimSpace(value)
		if strings.HasPrefix(trimmedVal, "-") && !isFlagCapableEnvKey(key) {
			return true
		}
		if commandBindEnvironmentKey(key) && isWildcardBindAddress(value) {
			return true
		}
		switch key {
		case "PATH", "HOME", "SHELL", "BASH_ENV", "ENV", "ZDOTDIR", "PYTHONPATH", "NODE_OPTIONS", "RUBYOPT", "PERL5OPT", "SSH_AUTH_SOCK":
			return true
		case "CC", "CXX", "CPP", "LD", "AR", "RANLIB", "STRIP", "OBJCOPY", "OBJDUMP", "NM", "PKG_CONFIG",
			"RUSTC", "RUSTDOC", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER", "CARGO_BUILD_RUSTC_WRAPPER",
			"RUSTFLAGS", "RUSTDOCFLAGS", "CARGO_ENCODED_RUSTFLAGS", "CARGO_HOME", "RUSTUP_HOME",
			"GOENV", "GOROOT", "JAVA_HOME", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS", "CLASSPATH",
			"MAKEFLAGS", "MFLAGS", "MAKEFILES", "CMAKE_TOOLCHAIN_FILE", "CMAKE_PROJECT_INCLUDE", "CMAKE_PROJECT_INCLUDE_BEFORE", "CMAKE_MAKE_PROGRAM",
			"NPM_CONFIG_SCRIPT_SHELL", "NPM_CONFIG_USERCONFIG", "YARN_RC_FILENAME", "PNPM_HOME", "BUN_INSTALL",
			"PYTHONSTARTUP", "PYTHONHOME", "PIP_CONFIG_FILE", "VIRTUAL_ENV",
			"RUBYLIB", "GEM_HOME", "GEM_PATH", "BUNDLE_GEMFILE", "PERL5LIB", "LUA_PATH", "LUA_CPATH", "PHPRC", "PHP_INI_SCAN_DIR":
			return true
		}
		if strings.HasPrefix(key, "CARGO_TARGET_") &&
			(strings.HasSuffix(key, "_LINKER") || strings.HasSuffix(key, "_RUNNER") || strings.HasSuffix(key, "_RUSTFLAGS")) {
			return true
		}
		if strings.HasPrefix(key, "DYLD_") || strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "GIT_") {
			return true
		}
		if key == "GOFLAGS" && strings.Contains(strings.ToLower(value), "-toolexec") {
			return true
		}
		switch key {
		case "PAGER", "MANPAGER", "LESSOPEN", "EDITOR", "VISUAL":
			return true
		}
	}
	return false
}

func isFlagCapableEnvKey(key string) bool {
	switch key {
	case "GOFLAGS", "RUSTFLAGS", "CARGO_ENCODED_RUSTFLAGS", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS":
		return true
	default:
		return false
	}
}

func commandEnvironmentOutsideProjectPaths(env map[string]string, cwd string, projectDirs []string) []string {
	var outside []string
	for key, value := range env {
		key = strings.ToUpper(strings.TrimSpace(key))
		var candidates []string
		switch key {
		case "PATH":
			candidates = filepath.SplitList(value)
		case "HOME", "SSH_AUTH_SOCK", "BASH_ENV", "ENV", "ZDOTDIR", "PYTHONPATH",
			"PYTHONSTARTUP", "PYTHONHOME", "PIP_CONFIG_FILE", "VIRTUAL_ENV",
			"GOENV", "GOROOT", "JAVA_HOME", "CLASSPATH", "CARGO_HOME", "RUSTUP_HOME",
			"CC", "CXX", "CPP", "LD", "AR", "RANLIB", "STRIP", "OBJCOPY", "OBJDUMP",
			"NM", "PKG_CONFIG", "RUSTC", "RUSTDOC", "RUSTC_WRAPPER",
			"RUSTC_WORKSPACE_WRAPPER", "CARGO_BUILD_RUSTC_WRAPPER",
			"CMAKE_TOOLCHAIN_FILE", "CMAKE_PROJECT_INCLUDE", "CMAKE_PROJECT_INCLUDE_BEFORE",
			"NPM_CONFIG_SCRIPT_SHELL", "NPM_CONFIG_USERCONFIG", "YARN_RC_FILENAME",
			"NODE_OPTIONS", "RUBYOPT", "PERL5OPT",
			"RUBYLIB", "GEM_HOME", "GEM_PATH", "BUNDLE_GEMFILE", "PERL5LIB",
			"LUA_PATH", "LUA_CPATH", "PHPRC", "PHP_INI_SCAN_DIR":
			candidates = filepath.SplitList(value)
		default:
			if strings.HasPrefix(key, "DYLD_") || strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "GIT_") {
				candidates = filepath.SplitList(value)
			}
		}
		for _, path := range commandPathsOutsideProject(candidates, cwd, projectDirs) {
			if !commandPathReadableInSandbox(path) {
				outside = append(outside, path)
			}
		}
	}
	return compactRiskPaths(outside...)
}

func commandRequestsWildcardBind(args []string) bool {
	for index, arg := range args {
		arg = strings.TrimSpace(arg)
		lower := strings.ToLower(arg)
		switch lower {
		case "--host", "--hostname", "--bind", "--listen", "--listen-address":
			if index+1 < len(args) && isWildcardBindAddress(args[index+1]) {
				return true
			}
		}
		for _, prefix := range []string{"--host=", "--hostname=", "--bind=", "--listen=", "--listen-address="} {
			if strings.HasPrefix(lower, prefix) && isWildcardBindAddress(arg[len(prefix):]) {
				return true
			}
		}
		if isWildcardBindEndpoint(arg) {
			return true
		}
	}
	return false
}

func commandBindEnvironmentKey(key string) bool {
	switch key {
	case "HOST", "HOSTNAME", "BIND", "BIND_ADDRESS", "LISTEN", "LISTEN_ADDRESS":
		return true
	default:
		return strings.HasSuffix(key, "_HOST") || strings.HasSuffix(key, "_BIND_ADDRESS") || strings.HasSuffix(key, "_LISTEN_ADDRESS")
	}
}

func isWildcardBindAddress(value string) bool {
	value = strings.ToLower(strings.Trim(strings.TrimSpace(value), "\"'"))
	switch value {
	case "*", "0.0.0.0", "::", "[::]":
		return true
	}
	return strings.HasPrefix(value, "*:") || strings.HasPrefix(value, "0.0.0.0:") || strings.HasPrefix(value, "[::]:")
}

func isWildcardBindEndpoint(value string) bool {
	value = strings.ToLower(strings.Trim(strings.TrimSpace(value), "\"'"))
	return strings.HasPrefix(value, "*:") || strings.HasPrefix(value, "0.0.0.0:") || strings.HasPrefix(value, "[::]:")
}

func commandSubcommand(args []string) string {
	for _, arg := range args {
		arg = strings.ToLower(strings.TrimSpace(arg))
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		return arg
	}
	return ""
}

func commandHasPublishingArgument(args []string) bool {
	for _, arg := range args {
		switch strings.ToLower(strings.TrimSpace(arg)) {
		case "publish", "unpublish", "login", "logout", "owner", "token", "yank":
			return true
		}
	}
	return false
}

func sandboxManagedPath(path string) bool {
	path = strings.Trim(strings.TrimSpace(path), "\"'")
	for _, variable := range []string{
		"$TMPDIR",
		"$TMP",
		"$TEMP",
		"$XDG_CACHE_HOME",
		"$GOCACHE",
		"$GOMODCACHE",
		"$GOPATH",
		"$NPM_CONFIG_CACHE",
		"$NPM_CONFIG_PREFIX",
		"$NPM_CONFIG_USERCONFIG",
		"$NPM_CONFIG_GLOBALCONFIG",
		"$PNPM_HOME",
		"$COREPACK_HOME",
		"$NODE_REPL_HISTORY",
		"$NODE_PATH",
		"$YARN_CACHE_FOLDER",
		"$YARN_GLOBAL_FOLDER",
		"$PIP_CACHE_DIR",
		"$UV_CACHE_DIR",
		"$PYTHONUSERBASE",
		"$PYTHONPYCACHEPREFIX",
	} {
		if path == variable || strings.HasPrefix(path, variable+"/") {
			return true
		}
	}
	return false
}

func containsAttachedShortOption(args []string, options ...string) bool {
	for _, arg := range args {
		arg = strings.ToLower(strings.TrimSpace(arg))
		for _, option := range options {
			option = strings.ToLower(option)
			if len(arg) > len(option) && strings.HasPrefix(arg, option) {
				return true
			}
		}
	}
	return false
}

func isBareCommand(executable string) bool {
	executable = strings.TrimSpace(executable)
	return executable != "" && executable == filepath.Base(executable) && !strings.ContainsAny(executable, "/\\ \t\r\n$")
}

func isLowRiskGitCommand(args []string) bool {
	if len(args) == 1 && (args[0] == "--version" || args[0] == "version") {
		return true
	}
	for len(args) > 0 {
		rawArg := strings.TrimSpace(args[0])
		arg := strings.ToLower(rawArg)
		switch {
		case rawArg == "-C" || arg == "--git-dir" || arg == "--work-tree" || arg == "--namespace":
			if len(args) < 2 {
				return false
			}
			args = args[2:]
		case rawArg == "-c":
			return false
		case strings.HasPrefix(arg, "--git-dir=") || strings.HasPrefix(arg, "--work-tree=") || strings.HasPrefix(arg, "--namespace="):
			args = args[1:]
		case arg == "--no-pager" || arg == "--paginate" || arg == "--literal-pathspecs" || arg == "--no-literal-pathspecs" || arg == "--no-optional-locks":
			args = args[1:]
		case strings.HasPrefix(arg, "-"):
			return false
		default:
			switch arg {
			case unknownPolicyWord:
				// Unknown code is still confined to the authorized sandbox.
				return true
			case "status", "diff", "log", "show", "rev-parse", "ls-files", "ls-tree", "grep", "blame", "describe", "shortlog", "ls-remote", "rev-list", "name-rev", "merge-base", "check-ignore", "check-ref-format":
				return true
			case "branch":
				return isLowRiskGitBranch(args[1:])
			case "tag":
				return isLowRiskGitTag(args[1:])
			case "remote":
				return isLowRiskGitRemote(args[1:])
			case "config":
				return isLowRiskGitConfig(args[1:])
			case "stash":
				return isLowRiskGitStash(args[1:])
			case "clone", "fetch":
				return !gitArgsRequireApproval(arg, args[1:])
			case "pull":
				return !gitArgsRequireApproval(arg, args[1:])
			case "checkout", "switch", "restore":
				return false
			default:
				return false
			}
		}
	}
	return false
}

func isLowRiskGitBranch(args []string) bool {
	return isLowRiskGitRefQuery(args, true)
}

func isLowRiskGitTag(args []string) bool {
	return isLowRiskGitRefQuery(args, false)
}

func isLowRiskGitRefQuery(args []string, branch bool) bool {
	hasListQuery := false
	hasShowCurrent := false
	hasPositional := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			hasPositional = true
			continue
		}
		if !strings.HasPrefix(arg, "--") {
			if len(arg) == 1 {
				return false
			}
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'l':
					hasListQuery = true
				case 'a', 'r', 'v':
					if !branch {
						return false
					}
				case 'n':
					// tag -n enables listing and only accepts an attached count.
					// Keep counts and unknown short-option combinations conservative.
					if branch || j != len(arg)-1 {
						return false
					}
					hasListQuery = true
				default:
					return false
				}
			}
			continue
		}

		// Match exact option names without changing case or whitespace. An
		// attached value changes argument consumption, not the option's mode.
		name, value, attached := strings.Cut(arg, "=")
		switch name {
		case "--list":
			if attached {
				return false
			}
			hasListQuery = true
		case "--show-current":
			if !branch || attached {
				return false
			}
			hasShowCurrent = true
		case "--contains", "--no-contains", "--merged", "--no-merged", "--points-at":
			if !attached {
				if i+1 < len(args) {
					i++
					value = args[i]
				} else if branch && name == "--points-at" {
					return false
				} else {
					// Git defaults these filters to HEAD only at the end of argv.
					value = "HEAD"
				}
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return false
			}
			hasListQuery = true
		case "--sort", "--format":
			// Required values consume the next argument even when it looks like
			// an option. Display options never enable listing on their own.
			if !attached {
				if i+1 == len(args) {
					return false
				}
				i++
			}
		case "--color", "--column":
			// Optional values must be attached; the next argument is a ref/pattern.
		case "--abbrev":
			if !branch {
				return false
			}
		case "--ignore-case", "--no-color", "--no-column":
			if attached {
				return false
			}
		case "--all", "--remotes", "--verbose", "--no-abbrev":
			if !branch || attached {
				return false
			}
		default:
			// This also rejects writes, abbreviated options and query cancellation.
			return false
		}
	}

	if hasShowCurrent && hasPositional {
		return false
	}
	// Without positional arguments both commands default to listing refs.
	return !hasPositional || hasListQuery
}

func isLowRiskGitRemote(args []string) bool {
	for _, raw := range args {
		arg := strings.ToLower(strings.TrimSpace(raw))
		switch arg {
		case "add", "rename", "remove", "rm", "set-head", "set-branches", "set-url", "prune", "update":
			return false
		}
	}
	return true
}

func isRiskyGitConfigArg(raw string) bool {
	arg := strings.TrimSpace(raw)
	lower := strings.ToLower(arg)
	for _, long := range []string{
		"--add", "--replace-all", "--unset", "--unset-all",
		"--remove-section", "--rename-section", "--edit",
	} {
		if lower == long || strings.HasPrefix(lower, long+"=") {
			return true
		}
	}
	if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
		for i := 1; i < len(arg); i++ {
			if arg[i] == 'e' {
				return true
			}
		}
	}
	return false
}

func isLowRiskGitConfig(args []string) bool {
	readAction := ""
	var positional []string

	for i := 0; i < len(args); i++ {
		raw := args[i] // 严禁跳过空值参数
		trimmed := strings.TrimSpace(raw)
		lower := strings.ToLower(trimmed)

		// 写操作选项（立即拒绝）
		if isRiskyGitConfigArg(trimmed) {
			return false
		}

		// 消费带参数的配置选项（如 --file <path>, -f <path>, --blob <id>, --default <val>, --type <type>）
		if lower == "--file" || trimmed == "-f" || lower == "--blob" || lower == "--default" || lower == "--type" {
			if i+1 < len(args) {
				i++ // 消费配置目标参数，不计入业务位置参数
				continue
			}
			return false
		}
		if strings.HasPrefix(lower, "--file=") || strings.HasPrefix(trimmed, "-f") ||
			strings.HasPrefix(lower, "--blob=") || strings.HasPrefix(lower, "--default=") ||
			strings.HasPrefix(lower, "--type=") {
			continue
		}

		// 识别只读动作选项
		if lower == "-l" || lower == "--list" {
			readAction = "list"
			continue
		}
		if lower == "--get" || strings.HasPrefix(lower, "--get=") {
			readAction = "get"
			continue
		}
		if lower == "--get-all" || strings.HasPrefix(lower, "--get-all=") {
			readAction = "get-all"
			continue
		}
		if lower == "--get-regexp" || strings.HasPrefix(lower, "--get-regexp=") {
			readAction = "get-regexp"
			continue
		}
		if lower == "--get-urlmatch" || strings.HasPrefix(lower, "--get-urlmatch=") {
			readAction = "get-urlmatch"
			continue
		}
		if lower == "--get-color" || strings.HasPrefix(lower, "--get-color=") {
			readAction = "get-color"
			continue
		}
		if lower == "--get-colorbool" || strings.HasPrefix(lower, "--get-colorbool=") {
			readAction = "get-colorbool"
			continue
		}

		// 其他只读修饰标志
		if strings.HasPrefix(trimmed, "-") {
			switch lower {
			case "--global", "--system", "--local", "--worktree",
				"--show-origin", "--show-scope", "--null", "-z",
				"--name-only", "--includes", "--no-includes",
				"--bool", "--int", "--bool-or-int", "--path", "--expiry-date":
				continue
			default:
				return false
			}
		}

		// 识别现代 Git config 子命令语法
		if readAction == "" && len(positional) == 0 {
			switch lower {
			case "edit", "set", "set-all", "unset", "unset-all", "rename-section", "remove-section":
				// 新式写/编辑子命令，直接要求审批
				return false
			case "get":
				readAction = "get"
				continue
			case "get-all":
				readAction = "get-all"
				continue
			case "get-regexp":
				readAction = "get-regexp"
				continue
			case "get-urlmatch":
				readAction = "get-urlmatch"
				continue
			case "get-color":
				readAction = "get-color"
				continue
			case "get-colorbool":
				readAction = "get-colorbool"
				continue
			case "list":
				readAction = "list"
				continue
			}
		}

		positional = append(positional, raw)
	}

	switch readAction {
	case "get-urlmatch":
		// 例如：git config --get-urlmatch http https://example.invalid
		return len(positional) == 2
	case "get", "get-all", "get-regexp", "get-color", "get-colorbool":
		// 例如：git config --file .git/config --get http.sslVerify
		return len(positional) >= 1 && len(positional) <= 2
	case "list":
		return len(positional) == 0
	case "":
		// 无显式动作：git config <name> 是读取，必须恰好有 1 个参数且不为空字符串
		if len(positional) == 1 && strings.TrimSpace(positional[0]) != "" {
			return true
		}
		return false
	default:
		return false
	}
}

func isLowRiskGitStash(args []string) bool {
	for _, raw := range args {
		arg := strings.ToLower(strings.TrimSpace(raw))
		if strings.HasPrefix(arg, "-") {
			continue
		}
		switch arg {
		case "list", "show":
			return true
		default:
			return false
		}
	}
	return false
}

func gitArgsRequireApproval(command string, args []string) bool {
	for _, rawArg := range args {
		rawArg = strings.TrimSpace(rawArg)
		arg := strings.ToLower(rawArg)
		switch command {
		case "clone", "fetch":
			if arg == "-u" || strings.HasPrefix(arg, "-u") || arg == "--upload-pack" || strings.HasPrefix(arg, "--upload-pack=") ||
				arg == "-c" || strings.HasPrefix(arg, "-c") || arg == "--config" || strings.HasPrefix(arg, "--config=") {
				return true
			}
		case "pull":
			if rawArg == "-x" || strings.HasPrefix(rawArg, "-x") || arg == "--exec" || strings.HasPrefix(arg, "--exec=") ||
				arg == "--upload-pack" || strings.HasPrefix(arg, "--upload-pack=") {
				return true
			}
		}
	}
	return false
}

func containsArgPrefix(args []string, prefixes ...string) bool {
	for _, arg := range args {
		arg = strings.ToLower(strings.TrimSpace(arg))
		for _, prefix := range prefixes {
			if arg == strings.ToLower(prefix) || strings.HasPrefix(arg, strings.ToLower(prefix)+"=") {
				return true
			}
		}
	}
	return false
}

var (
	findLineCount  = regexp.MustCompile(`^[0-9]+$`)
	findPrintLines = regexp.MustCompile(`^[0-9]+(,[0-9]+)?p$`)
)

// Accept one literal root, optional filename and regular-file filters, and
// exactly one batched read. find supplies every file operand from that root.
func isReadOnlyFindExec(argv []string, call *syntax.CallExpr) bool {
	if call == nil || len(call.Args) != len(argv) || len(argv) < 6 || (argv[0] != "find" && argv[0] != "/usr/bin/find") {
		return false
	}
	for i, word := range call.Args {
		if !isStaticCommandWord(word) || strings.Contains(argv[i], "$") {
			return false
		}
		// A quoted -name glob is one find operand. An unquoted glob can
		// expand into extra options or even another action before find runs.
		for _, part := range word.Parts {
			if lit, ok := part.(*syntax.Lit); ok && lit.Value != "{}" && strings.ContainsAny(lit.Value, "*?[]{}~\\") {
				return false
			}
		}
	}
	root := argv[1]
	if root == "" || root != strings.TrimSpace(root) || strings.HasPrefix(root, "-") || root == "!" || root == "(" ||
		!slices.Equal(argv[len(argv)-2:], []string{"{}", "+"}) {
		return false
	}
	args := argv[2 : len(argv)-2]
	for len(args) >= 2 && args[0] != "-exec" {
		switch args[0] {
		case "-name", "-iname":
		case "-type":
			if args[1] != "f" {
				return false
			}
		default:
			return false
		}
		args = args[2:]
	}
	if len(args) < 2 || args[0] != "-exec" {
		return false
	}
	opts := args[2:]
	switch args[1] {
	case "cat":
		return len(opts) == 0
	case "head", "tail":
		return len(opts) == 0 || len(opts) == 2 && opts[0] == "-n" && findLineCount.MatchString(opts[1])
	case "sed":
		return len(opts) == 2 && opts[0] == "-n" && findPrintLines.MatchString(opts[1])
	case "grep":
		for len(opts) > 1 {
			switch opts[0] {
			case "-n", "-i", "-F", "-E":
				opts = opts[1:]
			case "-A", "-B", "-C":
				if !findLineCount.MatchString(opts[1]) {
					return false
				}
				opts = opts[2:]
			default:
				return false
			}
		}
		return len(opts) == 1 && opts[0] != "" && !strings.HasPrefix(opts[0], "-") && !strings.Contains(opts[0], "{}") && opts[0] != ";"
	}
	return false
}

func isReadOnlyFind(args []string) bool {
	for _, arg := range args {
		arg = strings.ToLower(strings.TrimSpace(arg))
		if strings.Contains(arg, "$") {
			return false
		}
		switch arg {
		case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fls":
			return false
		}
		if strings.HasPrefix(arg, "-fprint") {
			return false
		}
	}
	return true
}

func containsAnyArg(args []string, values ...string) bool {
	for _, arg := range args {
		for _, value := range values {
			if strings.EqualFold(strings.TrimSpace(arg), value) {
				return true
			}
		}
	}
	return false
}

func compactCommand(argv []string) string {
	const maxRunes = 240
	text := []rune(strings.Join(argv, " "))
	if len(text) <= maxRunes {
		return string(text)
	}
	return string(text[:maxRunes]) + "..."
}

func compactRiskPaths(paths ...string) []string {
	out := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if strings.TrimSpace(path) == "" || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, path)
	}
	return out
}

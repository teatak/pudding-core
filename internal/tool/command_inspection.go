package tool

import (
	"runtime"
	"strings"
)

// IsCommandInspection is for handoff routing only. It grants no permissions.
// Auto can allow builds and writes, so approval risk cannot answer this question.
func IsCommandInspection(call Call) bool {
	switch call.Name {
	case CommandSession:
		args, err := decodeCommandSessionArgs(call.Args)
		return err == nil && (args.Action == "poll" || args.Action == "list")
	case CommandRun:
		args, err := decodeCommandRunArgs(call.Args)
		if err != nil || args.Background || args.TTY || len(args.MutationPaths) != 0 || len(args.Env) != 0 {
			return false
		}
		if runtime.GOOS == "windows" {
			return powerShellInspection(args.Command)
		}
		return shellInspection(args.Command)
	}
	return false
}

func shellInspection(command string) bool {
	analysis, err := analyzeShellCommand(command)
	if err != nil || analysis.Dynamic {
		return false
	}
	for _, r := range analysis.Redirections {
		if r.Writes && r.Path != "/dev/null" {
			return false
		}
	}
	for _, argv := range analysis.Commands {
		if !inspectionArgv(argv) {
			return false
		}
	}
	return true
}

// Only literal PowerShell invocations. Never parse PowerShell as POSIX shell.
func powerShellInspection(command string) bool {
	argv := powerShellLiteralArgv(command)
	if len(argv) == 0 {
		return false
	}
	argv[0] = strings.TrimSuffix(strings.ToLower(argv[0]), ".exe")
	switch argv[0] {
	case "get-location", "get-childitem", "get-item", "get-content", "test-path", "select-string", "select-object", "gc", "gci", "dir", "type":
		return true
	}
	return inspectionArgv(argv)
}

func inspectionArgv(argv []string) bool {
	name, args := argv[0], argv[1:]
	// A repository script named ./git or ./cat can perform arbitrary edits.
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		switch name[:i] {
		case "/bin", "/usr/bin", "/usr/local/bin", "/opt/homebrew/bin":
			name = name[i+1:]
		default:
			return false
		}
	}
	switch name {
	case "cat", "head", "tail", "ls", "pwd", "cd", "wc", "nl", "stat", "readlink", "realpath", "du", "df",
		"grep", "egrep", "fgrep", "cut", "tr", "test", "[", "echo", "printf":
		return true
	case "sed":
		if len(args) < 2 || args[0] != "-n" || !findPrintLines.MatchString(args[1]) {
			return false
		}
		for _, path := range args[2:] {
			if strings.HasPrefix(path, "-") {
				return false
			}
		}
		return true
	case "sort":
		for _, arg := range args {
			if strings.HasPrefix(arg, "--output") || strings.HasPrefix(arg, "--compress-program") ||
				strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "o") {
				return false
			}
		}
		return true
	case "rg":
		return !containsArgPrefix(args, "--pre", "--hostname-bin")
	case "find":
		return isReadOnlyFind(args)
	case "git":
		return gitInspection(args)
	}
	return false
}

func gitInspection(args []string) bool {
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch arg {
		case "-C", "--git-dir", "--work-tree":
			if len(args) == 0 {
				return false
			}
			args = args[1:]
		case "--no-pager", "--no-optional-locks", "--literal-pathspecs":
		case "branch", "tag":
			return isLowRiskGitRefQuery(args, arg == "branch")
		case "config":
			return isLowRiskGitConfig(args)
		case "remote":
			return isLowRiskGitRemote(args)
		case "stash":
			if len(args) == 0 || (args[0] != "list" && args[0] != "show") {
				return false
			}
			fallthrough
		case "status", "diff", "diff-tree", "diff-index", "diff-files", "log", "show", "rev-parse",
			"ls-files", "ls-tree", "grep", "blame", "describe", "shortlog", "rev-list", "name-rev",
			"merge-base", "check-ignore", "check-ref-format", "show-ref", "for-each-ref", "version", "--version":
			// Some inspection commands can also write files or launch programs.
			for _, opt := range args {
				if opt == "--" {
					break
				}
				if strings.HasPrefix(opt, "--out") || strings.HasPrefix(opt, "--ext-diff") || opt == "--textconv" ||
					strings.HasPrefix(opt, "--open-files-in-pager") || strings.HasPrefix(opt, "--write") ||
					arg == "grep" && strings.HasPrefix(opt, "-O") {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
	return false
}

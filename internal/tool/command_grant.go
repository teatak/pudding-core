package tool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// CommandSessionGrant describes a deliberately narrow, user-selected lease.
// It is not an executable-prefix allowlist. Dynamic or ineligible commands
// remain single-call approvals. Key is private to the approval engine.
type CommandSessionGrant struct {
	Key             string               `json:"-"`
	Kind            string               `json:"kind"`
	Execution       CommandExecutionMode `json:"execution"`
	Executable      string               `json:"executable"`
	CWD             string               `json:"cwd"`
	InputPath       string               `json:"inputPath"`
	OutputDirectory string               `json:"outputDirectory"`
	ProfilePath     string               `json:"profilePath"`
	argv            []string
	env             []string
	callArgs        json.RawMessage
	identity        CommandGrantIdentity
	shellPrefix     string
	shellSuffix     string
}

// Grants bind a literal invocation, not a program prefix. Sandbox grants never
// grant host access. The one host exception remains the bounded Chrome preview.
func CommandSessionGrantForCall(call Call) *CommandSessionGrant {
	if call.Name != CommandRun || runtime.GOOS == "windows" {
		return nil
	}
	args, err := decodeCommandRunArgs(call.Args)
	if err != nil || args.Background || args.TTY {
		return nil
	}
	var argv []string
	var prefix string
	if args.Execution != CommandExecutionHost {
		var assignments []string
		argv, assignments = literalGrantCommand(args.Command)
		if len(argv) == 0 {
			return nil
		}
		// The original call is also classified before a grant is issued.
		for key, value := range args.Env {
			if commandEnvKeyRequiresApproval(key, value, call.ProjectDirs) {
				return nil
			}
		}
		var shellAssignments strings.Builder
		for _, assignment := range assignments {
			name, value, _ := strings.Cut(assignment, "=")
			if commandEnvKeyRequiresApproval(name, value, call.ProjectDirs) {
				return nil
			}
			if portableGrantEnvKey(name) {
				for key := range args.Env {
					if key != name && strings.EqualFold(strings.TrimSpace(key), name) {
						return nil
					}
				}
				if args.Env == nil {
					args.Env = make(map[string]string)
				}
				args.Env[name] = value
			} else {
				// Other variables take effect after the sandbox and shell have
				// prepared their environment. Bind that timing to this lease.
				shellAssignments.WriteString(name + "=" + quoteShellArg(value) + " ")
			}
		}
		prefix = shellAssignments.String()
	}
	env, err := commandEnvironment(args.Env)
	if err != nil {
		return nil
	}
	env = withCommandTempDir(env, call.CommandScratchDir)
	var suffix string
	var grant *CommandSessionGrant
	if args.Execution == CommandExecutionHost {
		var tempProfile bool
		argv, suffix, tempProfile = chromeGrantCommand(args.Command, env)
		if len(argv) == 0 {
			return nil
		}
		grant = chromeSessionGrantForCall(call, args, argv, env, tempProfile)
	} else {
		grant = sandboxSessionGrantForCall(call, args, argv, env)
	}
	if grant == nil {
		return nil
	}
	grant.shellSuffix = suffix
	grant.shellPrefix = prefix
	grant.Execution = args.Execution
	launchPath, err := resolveExecutableFromEnv(argv[0], grant.CWD, env)
	if err != nil {
		return nil
	}
	if !filepath.IsAbs(launchPath) {
		launchPath = filepath.Join(grant.CWD, launchPath)
	}
	grant.argv = append([]string{launchPath}, argv[1:]...)
	grant.env = env
	grant.callArgs = append(json.RawMessage(nil), call.Args...)
	// Chrome's key permits only its documented filename/viewport variations.
	roots := make([]string, 0, len(call.ProjectDirs))
	for _, root := range normalizeProjectDirs(call.ProjectDirs) {
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil
		}
		roots = append(roots, resolved)
	}
	data, _ := json.Marshal([]any{grant.Key, launchPath, args.Execution, call.CommandStateKey, roots, call.CommandArtifactDir, env, prefix, suffix})
	hash := sha256.Sum256(data)
	grant.Key = hex.EncodeToString(hash[:])
	info, err := os.Stat(grant.Executable)
	if err != nil {
		return nil
	}
	if call.CommandDiagnostics {
		grant.identity = CommandGrantIdentity{
			Program:     commandIdentityHash(grant.Kind, grant.Executable),
			Environment: commandIdentityHash(env, prefix),
			Context:     commandIdentityHash(grant.CWD, roots, call.CommandArtifactDir, args.Execution, call.CommandStateKey),
			Executable:  commandIdentityHash(info.Size(), info.ModTime().UnixNano(), info.Mode()),
			Arguments:   commandIdentityHash(argv[1:], suffix),
		}
	}
	return grant
}

func literalGrantCommand(command string) ([]string, []string) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(command), "command")
	if err != nil || len(file.Stmts) != 1 {
		return nil, nil
	}
	stmt := file.Stmts[0]
	if stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown || len(stmt.Redirs) != 0 {
		return nil, nil
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return nil, nil
	}
	var env []string
	for _, assign := range call.Assigns {
		if assign.Name == nil || assign.Append || assign.Index != nil || assign.Array != nil {
			return nil, nil
		}
		value := ""
		if assign.Value != nil {
			words := literalGrantWords([]*syntax.Word{assign.Value})
			if len(words) != 1 {
				return nil, nil
			}
			value = words[0]
		}
		env = append(env, assign.Name.Value+"="+value)
	}
	return literalGrantWords(call.Args), env
}

// These process settings survive both shell startup and sandbox preparation.
// Other inline variables can influence the shell itself, tool lookup, or
// override sandbox-managed defaults after startup; keep their shell semantics.
func portableGrantEnvKey(key string) bool {
	switch key {
	case "LANG", "LANGUAGE", "TZ", "CI", "NO_COLOR", "FORCE_COLOR", "TERM", "COLORTERM",
		"GOOS", "GOARCH", "CGO_ENABLED", "NODE_ENV", "RUST_BACKTRACE", "PYTHONUNBUFFERED":
		return true
	}
	return strings.HasPrefix(key, "LC_")
}

func literalGrantWords(words []*syntax.Word) []string {
	argv := make([]string, 0, len(words))
	for _, word := range words {
		if !isStaticCommandWord(word) {
			return nil
		}
		for _, part := range word.Parts {
			if lit, ok := part.(*syntax.Lit); ok && (strings.ContainsAny(lit.Value, "\\*?[]") || strings.HasPrefix(lit.Value, "~") || strings.Contains(lit.Value, ":~")) {
				return nil
			}
			if quoted, ok := part.(*syntax.DblQuoted); ok {
				for _, inner := range quoted.Parts {
					if strings.Contains(inner.(*syntax.Lit).Value, "\\") {
						return nil
					}
				}
			}
		}
		value, ok := staticShellWord(word)
		if !ok {
			return nil
		}
		argv = append(argv, value)
	}
	return argv
}

func sandboxSessionGrantForCall(call Call, args commandRunArgs, argv, env []string) *CommandSessionGrant {
	if call.CommandSandbox != CommandSandboxEnforce {
		return nil
	}
	_, cwd, _, err := resolveProjectPath(call.ProjectDirs, args.CWD, true, false)
	if err != nil {
		return nil
	}
	risk, ok := classifyCommandCall(call.Args, call.ProjectDirs, call.CommandArtifactDir, call.CommandScratchDir)
	if !ok || !risk.LowRisk || risk.Class != RiskClassCommand {
		return nil
	}
	// Limit reuse to ordinary development programs, not shell builtins,
	// wrappers or arbitrary application launchers. Arguments remain exact.
	switch commandOperation(argv[0]) {
	case "python", "python3", "node", "go", "npm", "pnpm", "yarn", "bun", "cargo", "rustc", "gcc", "g++", "clang", "clang++", "make", "cmake", "ctest", "pytest", "uv", "pip", "pip3", "git", "cat", "head", "tail", "wc", "rg":
	default:
		return nil
	}
	executable, err := resolveExecutableFromEnv(argv[0], cwd, env)
	if err != nil {
		return nil
	}
	if !filepath.IsAbs(executable) {
		executable = filepath.Join(cwd, executable)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil || commandPathInsideProject(executable, cwd, normalizeProjectDirs(call.ProjectDirs)) {
		return nil
	}
	resolvedArgv := append([]string{executable}, argv[1:]...)
	if commandRequiresApproval(resolvedArgv, nil) || commandNeedsHostAccess(resolvedArgv) {
		return nil
	}
	info, err := os.Stat(executable)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return nil
	}
	data, _ := json.Marshal([]any{executable, argv[1:], cwd, normalizeProjectDirs(call.ProjectDirs), env, info.Size(), info.ModTime().UnixNano(), info.Mode()})
	hash := sha256.Sum256(data)
	return &CommandSessionGrant{Key: hex.EncodeToString(hash[:]), Kind: "sandbox_command", Executable: executable, CWD: cwd}
}

// Validate again immediately before execution. An absolute, quoted invocation
// pins PATH lookup while preserving aliases such as .venv/bin/python. The fixed
// shell is still needed: the platform runner canonicalizes its own executable.
func (g *CommandSessionGrant) invocation(call Call) (string, []string, []string, error) {
	checkCall := call
	if g.Execution == CommandExecutionHost {
		checkCall.CommandSandbox = CommandSandboxEnforce
	}
	fresh := CommandSessionGrantForCall(checkCall)
	if !bytes.Equal(g.callArgs, call.Args) || fresh == nil || fresh.Key != g.Key {
		return "", nil, nil, errors.New("command approval context changed; request approval again")
	}
	command := g.shellPrefix + "exec " + joinShellCommand(g.argv)
	if g.shellSuffix != "" {
		command = joinShellCommand(g.argv) + g.shellSuffix
	}
	return "/bin/sh", []string{"-c", command}, append([]string(nil), g.env...), nil
}

func chromeSessionGrantForCall(call Call, args commandRunArgs, literalArgv, env []string, tempProfile bool) *CommandSessionGrant {
	if len(args.Env) != 0 {
		return nil
	}
	resourceRoots := append([]string(nil), call.ProjectDirs...)
	if call.CommandArtifactDir != "" {
		resourceRoots = append(resourceRoots, call.CommandArtifactDir)
	}
	if call.CommandScratchDir != "" {
		resourceRoots = append(resourceRoots, call.CommandScratchDir)
	}
	argv := append([]string(nil), literalArgv...)
	for _, arg := range argv {
		// The grant must bind literal paths, not shell-expanded host paths.
		if strings.ContainsAny(arg, "$`") || strings.HasPrefix(arg, "~") {
			return nil
		}
	}
	if !filepath.IsAbs(argv[0]) || !strings.HasSuffix(filepath.ToSlash(argv[0]), "/Google Chrome.app/Contents/MacOS/Google Chrome") {
		return nil
	}
	executable, err := filepath.EvalSymlinks(argv[0])
	if err != nil {
		return nil
	}
	info, err := os.Stat(executable)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return nil
	}
	_, cwd, _, err := resolveProjectPath(call.ProjectDirs, args.CWD, true, false)
	if err != nil {
		return nil
	}
	// Never lease a program the agent can rewrite through its project access.
	// This also excludes a project-local script merely named Google Chrome.
	if commandPathInsideProject(executable, cwd, normalizeProjectDirs(resourceRoots)) {
		return nil
	}
	grant := &CommandSessionGrant{Kind: "chrome_headless_screenshot", Executable: executable, CWD: cwd}
	argv[0] = executable
	seen := make(map[string]bool)
	headless := false
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		name, value, hasValue := strings.Cut(arg, "=")
		if seen[name] {
			return nil
		}
		seen[name] = true
		switch name {
		case "--headless":
			if hasValue && value != "new" {
				return nil
			}
			headless = true
		case "--disable-gpu", "--hide-scrollbars", "--no-sandbox", "--no-first-run", "--no-default-browser-check":
			if hasValue {
				return nil
			}
		case "--window-size":
			width, height, ok := strings.Cut(value, ",")
			w, wErr := strconv.Atoi(width)
			h, hErr := strconv.Atoi(height)
			if !ok || wErr != nil || hErr != nil || w < 1 || h < 1 || w > 8192 || h > 8192 {
				return nil
			}
			argv[i] = name + "=<viewport>"
		case "--screenshot", "--user-data-dir":
			if !hasValue || value == "" {
				return nil
			}
			target := commandGrantProjectPath(resourceRoots, cwd, value, false)
			if name == "--user-data-dir" && tempProfile {
				tempRoot := executableEnvValue(env, "TMPDIR")
				if !filepath.IsAbs(tempRoot) {
					return nil
				}
				target = commandGrantProjectPath([]string{tempRoot}, cwd, value, false)
				canonicalRoot, err := filepath.EvalSymlinks(tempRoot)
				if err != nil || target == canonicalRoot {
					return nil
				}
			}
			if target == "" {
				return nil
			}
			if name == "--screenshot" {
				if strings.ToLower(filepath.Ext(target)) != ".png" {
					return nil
				}
				grant.OutputDirectory = filepath.Dir(target)
				argv[i] = name + "=" + filepath.Join(grant.OutputDirectory, "<screenshot.png>")
			} else {
				for _, root := range normalizeProjectDirs(resourceRoots) {
					resolved, err := filepath.EvalSymlinks(root)
					if err != nil || target == resolved {
						return nil
					}
				}
				grant.ProfilePath = target
				argv[i] = name + "=" + target
			}
		default:
			if strings.HasPrefix(arg, "-") || grant.InputPath != "" {
				return nil
			}
			if strings.HasPrefix(arg, "file:") {
				u, err := url.Parse(arg)
				if err != nil || u.Host != "" || u.RawQuery != "" || u.Fragment != "" {
					return nil
				}
				arg = u.Path
			} else if strings.Contains(arg, "://") {
				return nil
			}
			grant.InputPath = commandGrantProjectPath(resourceRoots, cwd, arg, true)
			if grant.InputPath == "" {
				return nil
			}
			argv[i] = grant.InputPath
		}
	}
	if !headless || grant.InputPath == "" || grant.OutputDirectory == "" || grant.ProfilePath == "" {
		return nil
	}
	// Environment and executable updates invalidate the lease. Project identity
	// is added by the engine; roots also bind temporary directory grants.
	data, _ := json.Marshal([]any{grant.Kind, argv, cwd, normalizeProjectDirs(resourceRoots), env, info.Size(), info.ModTime().UnixNano(), info.Mode()})
	hash := sha256.Sum256(data)
	grant.Key = hex.EncodeToString(hash[:])
	return grant
}

func commandGrantProjectPath(roots []string, cwd, path string, requireFile bool) string {
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	_, target, _, err := resolveProjectPath(roots, path, false, !requireFile)
	if err != nil {
		return ""
	}
	info, err := os.Lstat(target)
	if err == nil && (info.Mode()&os.ModeSymlink != 0 || (requireFile && !info.Mode().IsRegular())) {
		return ""
	}
	if requireFile && err != nil || err != nil && !os.IsNotExist(err) {
		return ""
	}
	return target
}

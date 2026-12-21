package tool

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

type shellCommandAnalysis struct {
	file         *syntax.File
	Commands     [][]string
	Redirections []shellRedirection
	Dynamic      bool
	Background   bool
}

type shellRedirection struct {
	Path   string
	Writes bool
}

func analyzeShellCommand(command string) (shellCommandAnalysis, error) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(command), "command")
	if err != nil {
		return shellCommandAnalysis{}, fmt.Errorf("invalid shell command: %w", err)
	}
	if len(file.Stmts) == 0 {
		return shellCommandAnalysis{}, errors.New("command is required")
	}

	analysis := shellCommandAnalysis{file: file}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.Stmt:
			if node.Background || node.Coprocess || node.Disown {
				analysis.Dynamic = true
				analysis.Background = true
			}
		case *syntax.CallExpr:
			argv, static := staticCallArgv(node)
			if len(argv) > 0 {
				analysis.Commands = append(analysis.Commands, argv)
			}
			inlineEnv := make(map[string]string)
			hasDynamicAssign := false
			for _, assign := range node.Assigns {
				if assign.Name == nil {
					hasDynamicAssign = true
					break
				}
				val := ""
				if assign.Value != nil {
					staticVal, ok := staticShellWord(assign.Value)
					if !ok {
						hasDynamicAssign = true
						break
					}
					val = staticVal
				}
				inlineEnv[assign.Name.Value] = val
			}
			if !static || hasDynamicAssign || commandEnvironmentRequiresApproval(inlineEnv) {
				analysis.Dynamic = true
			}
		case *syntax.Redirect:
			redirect, static := staticShellRedirection(node)
			if !static {
				analysis.Dynamic = true
			} else if redirect.Path != "" {
				analysis.Redirections = append(analysis.Redirections, redirect)
			}
		case *syntax.ParamExp:
			if _, ok := staticSandboxParameter(node); !ok {
				analysis.Dynamic = true
			}
		case *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst,
			*syntax.ExtGlob, *syntax.IfClause, *syntax.WhileClause,
			*syntax.ForClause, *syntax.CaseClause,
			*syntax.FuncDecl, *syntax.ArithmCmd, *syntax.TestClause, *syntax.DeclClause,
			*syntax.LetClause, *syntax.TimeClause, *syntax.CoprocClause, *syntax.TestDecl:
			analysis.Dynamic = true
		}
		return true
	})
	if len(analysis.Commands) == 0 {
		analysis.Dynamic = true
	}
	return analysis, nil
}

func staticCallArgv(call *syntax.CallExpr) ([]string, bool) {
	argv := make([]string, 0, len(call.Args))
	static := true
	for _, word := range call.Args {
		value, ok := staticShellWord(word)
		if !ok {
			return argv, false
		}
		argv = append(argv, value)
		for _, part := range word.Parts {
			if _, unquotedParameter := part.(*syntax.ParamExp); unquotedParameter {
				// Unquoted expansion can split or remove arguments, even for
				// sandbox-managed paths. Keep the words for boundary analysis,
				// but do not use their apparent count to approve execution.
				static = false
			}
		}
	}
	if len(argv) == 0 {
		return argv, false
	}
	// 无论是否经过包装命令（如 command, time, arch, env 等），最终解包出的有效可执行程序名在 AST 中必须为纯静态字面量
	unwrapped := unwrapCommand(argv)
	if len(unwrapped) > 0 && unwrapped[0] != "env_print" && unwrapped[0] != "command_query" {
		targetCmd := unwrapped[0]
		foundTarget := false
		for _, word := range call.Args {
			val, _ := staticShellWord(word)
			if val == targetCmd {
				if !isStaticCommandWord(word) {
					return argv, false
				}
				foundTarget = true
				break
			}
		}
		if !foundTarget {
			return argv, false
		}
	} else if len(unwrapped) == 0 {
		return argv, false
	}
	return argv, static
}

func isStaticCommandWord(word *syntax.Word) bool {
	if word == nil || len(word.Parts) == 0 {
		return false
	}
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			// 纯静态字面量
		case *syntax.SglQuoted:
			if part.Dollar {
				return false
			}
		case *syntax.DblQuoted:
			if part.Dollar {
				return false
			}
			for _, qp := range part.Parts {
				if _, ok := qp.(*syntax.Lit); !ok {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func staticShellWord(word *syntax.Word) (string, bool) {
	if word == nil {
		return "", false
	}
	var value strings.Builder
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			value.WriteString(part.Value)
		case *syntax.SglQuoted:
			if part.Dollar {
				return "", false
			}
			value.WriteString(part.Value)
		case *syntax.DblQuoted:
			if part.Dollar {
				return "", false
			}
			for _, quotedPart := range part.Parts {
				switch quotedPart := quotedPart.(type) {
				case *syntax.Lit:
					value.WriteString(quotedPart.Value)
				case *syntax.ParamExp:
					parameter, ok := staticSandboxParameter(quotedPart)
					if !ok {
						return "", false
					}
					value.WriteString(parameter)
				default:
					return "", false
				}
			}
		case *syntax.ParamExp:
			parameter, ok := staticSandboxParameter(part)
			if !ok {
				return "", false
			}
			value.WriteString(parameter)
		case *syntax.BraceExp:
			var elemVals []string
			for _, elem := range part.Elems {
				elemVal, ok := staticShellWord(elem)
				if !ok {
					return "", false
				}
				elemVals = append(elemVals, elemVal)
			}
			value.WriteString("{" + strings.Join(elemVals, ",") + "}")
		default:
			return "", false
		}
	}
	return value.String(), true
}

func isSafeBuiltinParameter(name string) bool {
	switch name {
	case "PWD", "HOME":
		// OLDPWD is caller-controlled and is not a sandbox-managed path.
		return true
	default:
		return false
	}
}

func plainParameterName(parameter *syntax.ParamExp) string {
	if parameter == nil || parameter.Param == nil ||
		parameter.Flags != nil || parameter.Excl || parameter.Length || parameter.Width || parameter.IsSet ||
		parameter.NestedParam != nil || parameter.Index != nil || len(parameter.Modifiers) > 0 ||
		parameter.Slice != nil || parameter.Repl != nil || parameter.Names != 0 || parameter.Exp != nil {
		return ""
	}
	return parameter.Param.Value
}

func staticSandboxParameter(parameter *syntax.ParamExp) (string, bool) {
	name := plainParameterName(parameter)
	if isSafeBuiltinParameter(name) || sandboxManagedPath("$"+name) {
		return "$" + name, true
	}
	return "", false
}

func staticShellRedirection(redirect *syntax.Redirect) (shellRedirection, bool) {
	if redirect == nil {
		return shellRedirection{}, false
	}
	switch redirect.Op {
	case syntax.Hdoc, syntax.DashHdoc:
		return shellRedirection{}, true
	case syntax.DplIn, syntax.DplOut:
		target, ok := staticShellWord(redirect.Word)
		if !ok || (target != "-" && !isShellFileDescriptor(target)) {
			return shellRedirection{}, false
		}
		return shellRedirection{}, true
	case syntax.RdrIn:
		path, ok := staticShellWord(redirect.Word)
		return shellRedirection{Path: path}, ok
	case syntax.RdrOut, syntax.AppOut, syntax.RdrInOut, syntax.RdrClob,
		syntax.AppClob, syntax.RdrAll, syntax.RdrAllClob, syntax.AppAll,
		syntax.AppAllClob:
		path, ok := staticShellWord(redirect.Word)
		return shellRedirection{Path: path, Writes: true}, ok
	default:
		return shellRedirection{}, false
	}
}

func isShellFileDescriptor(value string) bool {
	if value == "" {
		return false
	}
	_, err := strconv.ParseUint(value, 10, 31)
	return err == nil
}

func commandVerificationArgv(command string) []string {
	argv, _ := commandVerificationInvocation(command)
	return argv
}

// Literal PowerShell parsing for diagnostics and handoff routing. It never
// authorizes execution or proves verification succeeded. Accept one
// literal invocation, optionally with &, and whole quoted arguments. Expansion,
// operators, redirection, comments and partial quoting remain unclassified.
func powerShellLiteralArgv(command string) []string {
	command = strings.TrimSpace(command)
	if command == "" || strings.ContainsAny(command, "\r\n\x00‘’“”") {
		return nil
	}
	invoked := false
	if command[0] == '&' {
		if len(command) < 2 || !strings.ContainsRune(" \t", rune(command[1])) {
			return nil
		}
		invoked = true
		command = strings.TrimLeft(command[1:], " \t")
	}
	var argv []string
	for command != "" {
		var value strings.Builder
		quoted := command[0] == '\'' || command[0] == '"'
		if quoted {
			if len(argv) == 0 && !invoked {
				return nil // A quoted expression alone is not a command invocation.
			}
			quote, at, closed := command[0], 1, false
			for at < len(command) {
				ch := command[at]
				if ch == quote {
					if quote == '\'' && at+1 < len(command) && command[at+1] == quote {
						value.WriteByte(quote)
						at += 2
						continue
					}
					at++
					closed = true
					break
				}
				if quote == '"' && (ch == '$' || ch == '`') {
					return nil
				}
				value.WriteByte(ch)
				at++
			}
			if !closed || at < len(command) && !strings.ContainsRune(" \t", rune(command[at])) {
				return nil
			}
			command = command[at:]
		} else {
			at := strings.IndexAny(command, " \t")
			if at < 0 {
				at = len(command)
			}
			word := command[:at]
			if word == "--%" || strings.ContainsAny(word, "'\"`$@(){}[];,|&<>#") {
				return nil
			}
			value.WriteString(word)
			command = command[at:]
		}
		argv = append(argv, value.String())
		command = strings.TrimLeft(command, " \t")
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil
	}
	return argv
}

func powerShellDiagnosticArgv(command string) []string {
	argv := powerShellLiteralArgv(command)
	if len(argv) == 0 {
		return nil
	}
	// Normalize only the analysis copy, including when this parser is tested on
	// another OS. The original PowerShell source and executed arguments stay intact.
	name := strings.ReplaceAll(argv[0], "\\", "/")
	argv[0] = name[strings.LastIndex(name, "/")+1:]
	return argv
}

// Recognize a direct check or one literal cd followed by a check. This only
// describes execution; it does not rewrite the command or change approvals.
func commandVerificationInvocation(command string) ([]string, string) {
	if runtime.GOOS == "windows" {
		// POSIX parsing cannot establish PowerShell verification semantics.
		return nil, ""
	}
	analysis, err := analyzeShellCommand(command)
	if err != nil || analysis.Dynamic || len(analysis.file.Stmts) != 1 {
		return nil, ""
	}
	stmt := analysis.file.Stmts[0]
	if stmt.Negated {
		return nil, ""
	}
	if _, ok := stmt.Cmd.(*syntax.CallExpr); ok && len(analysis.Commands) == 1 {
		return analysis.Commands[0], ""
	}
	chain, ok := stmt.Cmd.(*syntax.BinaryCmd)
	if !ok || chain.Op != syntax.AndStmt || len(analysis.Commands) != 2 || chain.X.Negated || chain.Y.Negated {
		return nil, ""
	}
	cd, leftCall := chain.X.Cmd.(*syntax.CallExpr)
	_, rightCall := chain.Y.Cmd.(*syntax.CallExpr)
	if !leftCall || !rightCall || len(cd.Assigns) != 0 || len(chain.X.Redirs) != 0 {
		return nil, ""
	}
	before := analysis.Commands[0]
	if len(before) < 2 || before[0] != "cd" || (len(before) != 2 && (len(before) != 3 || before[1] != "--")) {
		return nil, ""
	}
	directory := before[len(before)-1]
	word := cd.Args[len(cd.Args)-1]
	if directory == "" || directory == "-" || (len(before) == 2 && strings.HasPrefix(directory, "-")) || !isStaticCommandWord(word) {
		return nil, ""
	}
	for _, part := range word.Parts {
		if literal, ok := part.(*syntax.Lit); ok && strings.ContainsAny(literal.Value, "*?[\\~") {
			return nil, "" // expansions/escapes need shell evaluation
		}
	}
	return analysis.Commands[1], directory
}

type CommandVerificationWarning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func commandPipelineWarning(command string) *CommandVerificationWarning {
	if runtime.GOOS == "windows" {
		return nil
	}
	analysis, err := analyzeShellCommand(command)
	if err != nil {
		return nil
	}
	// An explicit `set` can enable errexit, including inside enclosing groups.
	// Keep option-changing scripts opaque instead of guessing their exit flow.
	sequenceChecks := true
	syntax.Walk(analysis.file, func(node syntax.Node) bool {
		if _, ok := node.(*syntax.FuncDecl); ok {
			return false
		}
		if call, ok := node.(*syntax.CallExpr); ok {
			argv, static := staticCallArgv(call)
			if static && len(argv) > 0 && argv[0] == "set" {
				sequenceChecks = false
			}
		}
		return sequenceChecks
	})
	code := ""
	containsVerification := func(node syntax.Node) bool {
		found := false
		syntax.Walk(node, func(node syntax.Node) bool {
			if found {
				return false
			}
			if _, ok := node.(*syntax.FuncDecl); ok {
				return false
			}
			if call, ok := node.(*syntax.CallExpr); ok {
				argv, static := staticCallArgv(call)
				found = static && commandVerificationKind(unwrapCommand(argv)) != ""
			}
			return !found
		})
		return found
	}
	syntax.Walk(analysis.file, func(node syntax.Node) bool {
		if code != "" {
			return false
		}
		// Defining a function does not execute it. Opaque scripts stay opaque.
		if _, ok := node.(*syntax.FuncDecl); ok {
			return false
		}
		if sequenceChecks {
			var statements []*syntax.Stmt
			switch node := node.(type) {
			case *syntax.File:
				statements = node.Stmts
			case *syntax.Block:
				statements = node.Stmts
			case *syntax.Subshell:
				statements = node.Stmts
			}
			for i := 1; i < len(statements); i++ {
				if verificationExitStatement(statements[i-1]) && replacesVerificationExit(statements[i]) {
					code = "masked_exit_status"
					return false
				}
			}
		}
		binary, ok := node.(*syntax.BinaryCmd)
		if !ok {
			return true
		}
		if binary.Op == syntax.Pipe && containsVerification(binary.X) {
			code = "pipeline_exit_status"
			return false
		}
		if binary.Op == syntax.OrStmt && !binary.Y.Negated && containsVerification(binary.X) {
			if call, ok := binary.Y.Cmd.(*syntax.CallExpr); ok {
				argv, static := staticCallArgv(call)
				if static && ((len(argv) == 1 && (argv[0] == "true" || argv[0] == ":")) ||
					(len(argv) == 2 && argv[0] == "exit" && argv[1] == "0")) {
					code = "masked_exit_status"
				}
			}
		}
		return code == ""
	})
	if code == "" {
		return nil
	}
	message := "This pipeline's shell exit code does not prove that upstream verification passed. Run the verification command directly, then use the result reader to inspect bounded output."
	if code == "masked_exit_status" {
		message = "A later command or success fallback can hide a failed verification. This shell exit code does not prove verification passed. Run the verification command directly and inspect its own exit code."
	}
	return &CommandVerificationWarning{Code: code, Message: message}
}

// These simple statements expose a verification failure as their own status.
// OR branches, status capture and opaque scripts need shell evaluation.
func verificationExitStatement(stmt *syntax.Stmt) bool {
	if stmt.Negated || stmt.Background {
		return false
	}
	switch command := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		argv, static := staticCallArgv(command)
		return static && commandVerificationKind(unwrapCommand(argv)) != ""
	case *syntax.BinaryCmd:
		return command.Op == syntax.AndStmt && (verificationExitStatement(command.X) || verificationExitStatement(command.Y))
	case *syntax.Block:
		return len(command.Stmts) > 0 && verificationExitStatement(command.Stmts[len(command.Stmts)-1])
	case *syntax.Subshell:
		return len(command.Stmts) > 0 && verificationExitStatement(command.Stmts[len(command.Stmts)-1])
	}
	return false
}

func replacesVerificationExit(stmt *syntax.Stmt) bool {
	if stmt.Negated || stmt.Background {
		return false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		return false
	}
	argv, static := staticCallArgv(call)
	if !static || len(argv) == 0 {
		return false
	}
	switch argv[0] {
	case "echo", "printf":
		return true
	case "true", ":":
		return len(argv) == 1
	case "exit":
		return len(argv) == 2 && argv[1] == "0"
	}
	return false
}

func joinShellCommand(argv []string) string {
	quoted := make([]string, 0, len(argv))
	for _, arg := range argv {
		quoted = append(quoted, quoteShellArg(arg))
	}
	return strings.Join(quoted, " ")
}

func quoteShellArg(arg string) string {
	if arg != "" && strings.IndexFunc(arg, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("_@%+=:,./-", r))
	}) == -1 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

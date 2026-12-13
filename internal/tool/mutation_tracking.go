package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/teatak/pudding-core/internal/store"
)

const maxCommandMutationTargets = 256

// ProjectMutationTracking describes the exact project paths a tool call owns
// for mutation tracking.
type ProjectMutationTracking struct {
	Targets []string
	// Explicit command declarations never expand into directory snapshots.
	ExactFiles []string
	Origin     store.FileChangeOrigin
}

type mutationTrackingSink func(targets []string)

type mutationTrackingSinkContextKey struct{}

// WithMutationTrackingSink lets tools report an exact mutation scope once it
// becomes known during execution, before any filesystem writes occur.
func WithMutationTrackingSink(ctx context.Context, sink func(targets []string)) context.Context {
	if sink == nil {
		return ctx
	}
	return context.WithValue(ctx, mutationTrackingSinkContextKey{}, mutationTrackingSink(sink))
}

func reportMutationTracking(ctx context.Context, targets []string) {
	sink, _ := ctx.Value(mutationTrackingSinkContextKey{}).(mutationTrackingSink)
	if sink != nil && len(targets) > 0 {
		sink(targets)
	}
}

type mutationPathArgs struct {
	Scope string `json:"scope"`
	Path  string `json:"path"`
}

type mutationMoveArgs struct {
	Scope    string `json:"scope"`
	FromPath string `json:"from_path"`
	ToPath   string `json:"to_path"`
}

// MutationTrackingForCall resolves only explicit project paths. Foreground
// commands report statically known targets and also observe already-tracked
// files. Opaque commands can declare exact files; background effects are excluded.
func MutationTrackingForCall(call Call) (ProjectMutationTracking, bool) {
	switch call.Name {
	case CommandRun:
		return commandMutationTracking(call)
	case FilePatch:
		if call.ScratchPatch {
			return ProjectMutationTracking{}, false
		}
		args, argumentErr := decodeFilePatchArgs(call.Args)
		if argumentErr != nil || strings.TrimSpace(args.Scope) != managedScopeProject || len(args.Files) == 0 {
			return ProjectMutationTracking{}, false
		}
		targets := make([]string, 0, len(args.Files))
		seen := make(map[string]bool, len(args.Files))
		for _, file := range args.Files {
			target, ok := resolveMutationEntryTarget(call.ProjectDirs, file.Path, true)
			if !ok {
				return ProjectMutationTracking{}, false
			}
			if seen[target] {
				continue
			}
			seen[target] = true
			targets = append(targets, target)
		}
		return structuredMutationTracking(targets)
	case FileWrite, AttachmentExport:
		var args mutationPathArgs
		if !decodeProjectMutationArgs(call.Args, &args) {
			return ProjectMutationTracking{}, false
		}
		target, ok := resolveMutationTarget(call.ProjectDirs, args.Path, true)
		if !ok {
			return ProjectMutationTracking{}, false
		}
		return structuredMutationTracking([]string{target})
	case FileDelete:
		var args mutationPathArgs
		if !decodeProjectMutationArgs(call.Args, &args) {
			return ProjectMutationTracking{}, false
		}
		target, ok := resolveMutationEntryTarget(call.ProjectDirs, args.Path, true)
		if !ok {
			return ProjectMutationTracking{}, false
		}
		return structuredMutationTracking([]string{target})
	case FileMove:
		var args mutationMoveArgs
		if !decodeProjectMutationArgs(call.Args, &args) {
			return ProjectMutationTracking{}, false
		}
		from, fromOK := resolveMutationEntryTarget(call.ProjectDirs, args.FromPath, false)
		to, toOK := resolveMutationEntryTarget(call.ProjectDirs, args.ToPath, true)
		if !fromOK || !toOK {
			return ProjectMutationTracking{}, false
		}
		return structuredMutationTracking([]string{from, to})
	case FileCopy:
		if plan := call.FileCopyGrant; plan != nil {
			if !plan.to.resolved.project {
				return ProjectMutationTracking{}, false
			}
			target, ok := resolveMutationTarget(call.ProjectDirs, plan.To.Path, true)
			if !ok || target != plan.To.Path {
				return ProjectMutationTracking{}, false
			}
			return structuredMutationTracking([]string{target})
		}
		args, err := decodeFileCopyArgs(call.Args)
		if err != nil || !isProjectFileScope(args.To.Scope) {
			return ProjectMutationTracking{}, false
		}
		target, ok := resolveMutationTarget(call.ProjectDirs, args.To.Path, true)
		if !ok {
			return ProjectMutationTracking{}, false
		}
		return structuredMutationTracking([]string{target})
	default:
		return ProjectMutationTracking{}, false
	}
}

func structuredMutationTracking(targets []string) (ProjectMutationTracking, bool) {
	if len(targets) == 0 {
		return ProjectMutationTracking{}, false
	}
	return ProjectMutationTracking{
		Targets: targets,
		Origin:  store.FileChangeOriginStructured,
	}, true
}

func commandMutationTracking(call Call) (ProjectMutationTracking, bool) {
	args, err := decodeCommandRunArgs(call.Args)
	if err != nil || args.Background {
		return ProjectMutationTracking{}, false
	}
	observation := ProjectMutationTracking{Origin: store.FileChangeOriginCommandObserved}
	resolvedCWD, err := resolveCommandCWD(call.ProjectDirs, args.CWD)
	if err != nil {
		return ProjectMutationTracking{}, false
	}
	observation.ExactFiles, err = resolveCommandMutationFiles(call.ProjectDirs, resolvedCWD, args.MutationPaths)
	if err != nil {
		return ProjectMutationTracking{}, false
	}
	if runtime.GOOS == "windows" {
		// command_run uses PowerShell on Windows, while the static analyzer is
		// intentionally POSIX-shell based.
		return observation, true
	}
	analysis, err := analyzeShellCommand(args.Command)
	if err != nil || analysis.Background {
		return observation, true
	}

	var targets []string
	seen := make(map[string]struct{})
	for _, file := range observation.ExactFiles {
		seen[file] = struct{}{}
	}
	overflow := false
	collect := func(target string) {
		if _, duplicate := seen[target]; duplicate || overflow {
			return
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
		overflow = len(targets) > maxCommandMutationTargets
	}
	collectShellMutationTargets(analysis.file, resolvedCWD, args.Env, func(cwd, raw string) {
		if overflow {
			return
		}
		target, ok := resolveCommandMutationTarget(call.ProjectDirs, cwd, raw)
		if !ok {
			return
		}
		collect(target)
		// An unlink changes the link, while a redirection may change its
		// referent. Observe both exact files, never a linked directory tree.
		if _, referent, _, err := resolveProjectPath(call.ProjectDirs, target, false, false); err == nil && referent != target {
			if info, err := os.Stat(referent); err == nil && info.Mode().IsRegular() {
				collect(referent)
			}
		}
	})
	if overflow || len(targets) == 0 {
		return observation, true
	}
	sort.Strings(targets)
	observation.Targets = targets
	return observation, true
}

// Declarations use the command's initial cwd, including with multiple roots.
// They are snapshot metadata, never a source of additional project authority.
func resolveCommandMutationFiles(roots []string, cwd string, paths []string) ([]string, error) {
	files := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		_, target, relative, err := resolveProjectEntryPath(roots, path, true, true)
		if err != nil {
			return nil, fmt.Errorf("mutation_paths: %w", err)
		}
		if relative == "." {
			return nil, errors.New("mutation_paths must name files, not project roots")
		}
		info, err := os.Lstat(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("mutation_paths: %w", err)
		}
		if err == nil && !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return nil, fmt.Errorf("mutation_paths must name regular files: %s", path)
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			_, referent, _, err := resolveProjectPath(roots, target, false, false)
			if err != nil {
				return nil, fmt.Errorf("mutation_paths: %w", err)
			}
			if info, err := os.Stat(referent); err != nil || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("mutation_paths must name regular files: %s", path)
			}
			if !seen[referent] {
				files = append(files, referent)
				seen[referent] = true
			}
		}
		if !seen[target] {
			files = append(files, target)
			seen[target] = true
		}
		if len(files) > maxCommandMutationTargets {
			return nil, fmt.Errorf("mutation_paths resolves to more than %d files", maxCommandMutationTargets)
		}
	}
	sort.Strings(files)
	return files, nil
}

func resolveCommandMutationTarget(roots []string, cwd, raw string) (string, bool) {
	if strings.TrimSpace(raw) == "" || strings.ContainsAny(raw, "$*?[") {
		return "", false
	}
	target := raw
	if !filepath.IsAbs(target) {
		if cwd == "" {
			return "", false
		}
		// cd uses a logical PWD, but relative file operands use the kernel's
		// physical cwd. Resolve it before joining .., which would otherwise
		// erase a symlink component and select a different project file.
		_, physicalCWD, _, err := resolveProjectPath(roots, cwd, true, true)
		if err != nil {
			return "", false
		}
		target = filepath.Join(physicalCWD, target)
	}
	_, resolved, relative, err := resolveProjectEntryPath(roots, target, true, true)
	if err != nil || relative == "." {
		return "", false
	}
	return resolved, true
}

func commandMutationPaths(argv []string) []string {
	if len(argv) < 2 {
		return nil
	}
	operation := commandOperation(argv[0])
	args := argv[1:]
	switch operation {
	case "curl", "wget":
		return parseCommandDownload(argv).outputs
	case "npx", "bunx":
		return wrappedCommandMutationPaths(args)
	case "npm", "pnpm", "yarn", "bun":
		return packageManagerExecMutationPaths(args)
	case "git":
		subcommand := commandSubcommand(args)
		for index, arg := range args {
			if strings.EqualFold(strings.TrimSpace(arg), subcommand) {
				switch subcommand {
				case "mv":
					return commandMutationPaths(append([]string{"mv"}, args[index+1:]...))
				case "rm":
					return commandMutationPaths(append([]string{"rm"}, args[index+1:]...))
				}
				break
			}
		}
	case "touch":
		return commandMutationOperands(args, map[string]bool{
			"-d": true, "--date": true, "-r": true, "--reference": true, "-t": true,
		})
	case "mkdir":
		return commandMutationOperands(args, map[string]bool{
			"-m": true, "--mode": true, "-Z": true, "--context": true,
		})
	case "rm", "rmdir", "unlink", "shred":
		return commandMutationOperands(args, nil)
	case "mv":
		if containsAnyArg(args, "-t", "--target-directory", "-b", "--backup", "-S", "--suffix") ||
			containsArgPrefix(args, "--target-directory", "--backup", "--suffix") {
			return nil
		}
		operands := commandMutationOperands(args, nil)
		if len(operands) < 2 {
			return nil
		}
		return operands
	case "cp":
		if containsAnyArg(args, "-t", "--target-directory", "--parents", "-b", "--backup", "-S", "--suffix") ||
			containsArgPrefix(args, "--target-directory", "--backup", "--suffix") {
			return nil
		}
		operands := commandMutationOperands(args, nil)
		if len(operands) < 2 {
			return nil
		}
		return operands[len(operands)-1:]
	case "tee":
		if containsAnyArg(args, "--output-error") {
			return nil
		}
		return commandMutationOperands(args, nil)
	case "dd":
		for _, arg := range args {
			if strings.HasPrefix(arg, "of=") && len(arg) > len("of=") {
				return []string{strings.TrimPrefix(arg, "of=")}
			}
		}
	case "gofmt", "goimports", "gofumpt":
		if !containsAnyArg(args, "-w") {
			return nil
		}
		return commandMutationOperands(args, map[string]bool{"-r": true})
	case "prettier":
		if !containsAnyArg(args, "--write") {
			return nil
		}
		return commandMutationOperands(args, prettierValueOptions)
	case "clang-format":
		if !containsAnyArg(args, "-i", "--in-place") {
			return nil
		}
		return commandMutationOperands(args, map[string]bool{
			"--assume-filename": true, "--fallback-style": true, "--style": true,
		})
	case "eslint":
		if !containsAnyArg(args, "--fix") {
			return nil
		}
		return commandMutationOperands(args, eslintValueOptions)
	}
	return nil
}

func wrappedCommandMutationPaths(args []string) []string {
	for index := 0; index < len(args); index++ {
		arg := strings.TrimSpace(args[index])
		switch {
		case arg == "":
			continue
		case arg == "--":
			if index+1 < len(args) {
				return commandMutationPaths(args[index+1:])
			}
			return nil
		case arg == "-y" || arg == "--yes" || arg == "--no-install" || arg == "--quiet":
			continue
		case arg == "-p" || arg == "--package":
			index++
			continue
		case strings.HasPrefix(arg, "--package="):
			continue
		case strings.HasPrefix(arg, "-"):
			return nil
		default:
			return commandMutationPaths(args[index:])
		}
	}
	return nil
}

func packageManagerExecMutationPaths(args []string) []string {
	if len(args) < 2 {
		return nil
	}
	subcommand := strings.ToLower(strings.TrimSpace(args[0]))
	if subcommand != "exec" && subcommand != "dlx" {
		return nil
	}
	command := args[1:]
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}
	return commandMutationPaths(command)
}

var prettierValueOptions = map[string]bool{
	"--config": true, "--config-precedence": true, "--cursor-offset": true,
	"--end-of-line": true, "--html-whitespace-sensitivity": true,
	"--ignore-path": true, "--insert-pragma": false, "--jsx-single-quote": false,
	"--log-level": true, "--parser": true, "--plugin": true,
	"--print-width": true, "--prose-wrap": true, "--quote-props": true,
	"--range-end": true, "--range-start": true, "--require-pragma": false,
	"--semi": false, "--single-attribute-per-line": false, "--single-quote": false,
	"--stdin-filepath": true, "--tab-width": true, "--trailing-comma": true,
	"--use-tabs": false, "--vue-indent-script-and-style": false,
}

var eslintValueOptions = map[string]bool{
	"--cache-location": true, "--config": true, "--env": true,
	"--ext": true, "--fix-type": true, "--format": true,
	"--global": true, "--ignore-pattern": true, "--max-warnings": true,
	"--output-file": true, "--parser": true, "--parser-options": true,
	"--plugin": true, "--resolve-plugins-relative-to": true, "--rule": true,
}

func commandMutationOperands(args []string, valueOptions map[string]bool) []string {
	operands := make([]string, 0, len(args))
	optionsEnded := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if strings.TrimSpace(arg) == "" {
			continue
		}
		if !optionsEnded && arg == "--" {
			optionsEnded = true
			continue
		}
		if !optionsEnded && strings.HasPrefix(arg, "-") {
			name := arg
			if equals := strings.IndexByte(name, '='); equals >= 0 {
				name = name[:equals]
			}
			if valueOptions[name] && !strings.ContainsRune(arg, '=') && index+1 < len(args) {
				index++
			}
			continue
		}
		operands = append(operands, arg)
	}
	return operands
}

func decodeProjectMutationArgs(raw json.RawMessage, dst any) bool {
	if len(raw) == 0 || json.Unmarshal(raw, dst) != nil {
		return false
	}
	scope, ok := mutationScope(dst)
	return ok && strings.TrimSpace(scope) == managedScopeProject
}

func mutationScope(value any) (string, bool) {
	switch args := value.(type) {
	case *mutationPathArgs:
		return args.Scope, true
	case *mutationMoveArgs:
		return args.Scope, true
	default:
		return "", false
	}
}

func resolveMutationTarget(roots []string, path string, allowMissing bool) (string, bool) {
	_, target, _, err := resolveProjectPath(roots, path, true, allowMissing)
	return target, err == nil
}

func resolveMutationEntryTarget(roots []string, path string, allowMissing bool) (string, bool) {
	_, target, _, err := resolveProjectEntryPath(roots, path, true, allowMissing)
	return target, err == nil
}

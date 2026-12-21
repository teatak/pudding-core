package tool

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/teatak/pudding-core/internal/projectgit"
)

const (
	gitDiffOutputLimitBytes = 128 << 10
	gitMetadataLimitBytes   = 4 << 20
	gitStderrLimitBytes     = 16 << 10
)

type gitRepository struct {
	CWD         string
	Root        string
	ProjectRoot string
}

type gitExecResult struct {
	stdout *truncatingBuffer
	stderr *truncatingBuffer
	err    error
}

type gitStatusSnapshot = projectgit.Status
type gitDiffFile = projectgit.DiffFile

type gitCommit struct {
	Hash        string   `json:"hash"`
	ShortHash   string   `json:"shortHash"`
	Parents     []string `json:"parents"`
	AuthorName  string   `json:"authorName"`
	AuthorEmail string   `json:"authorEmail"`
	AuthoredAt  string   `json:"authoredAt"`
	Subject     string   `json:"subject"`
}

type gitRepositoryError struct {
	reason string
	detail string
	path   error
}

func resolveGitRepository(ctx context.Context, call Call, scope, cwd string) (gitRepository, *gitRepositoryError) {
	scope = strings.TrimSpace(scope)
	if scope != managedScopeProject {
		return gitRepository{}, &gitRepositoryError{reason: "invalid_scope", detail: "git scope must be project"}
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = "."
	}
	_, resolvedCWD, _, err := resolveProjectPath(call.ProjectDirs, cwd, true, false)
	if err != nil {
		return gitRepository{}, &gitRepositoryError{path: err}
	}
	info, err := os.Stat(resolvedCWD)
	if err != nil {
		return gitRepository{}, &gitRepositoryError{reason: "cwd_unavailable", detail: err.Error()}
	}
	if !info.IsDir() {
		return gitRepository{}, &gitRepositoryError{reason: "cwd_not_directory", detail: "git cwd must be a directory"}
	}
	rootResult := runGit(ctx, resolvedCWD, 4096, "rev-parse", "--show-toplevel")
	if rootResult.err != nil {
		err := projectgit.DiscoveryError(ctx, rootResult.err, rootResult.stderr.String())
		return gitRepository{}, &gitRepositoryError{reason: projectgit.ErrorCode(err), detail: gitExecDetail(rootResult)}
	}
	if rootResult.stdout.Truncated() {
		return gitRepository{}, &gitRepositoryError{reason: "git_output_too_large", detail: "git repository path exceeded the safety limit"}
	}
	repoRoot := strings.TrimSpace(rootResult.stdout.String())
	resolvedRepoRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return gitRepository{}, &gitRepositoryError{reason: "repository_unavailable", detail: err.Error()}
	}
	// The root that contains cwd may be a narrower, overlapping grant. Authorize
	// the repository itself against every grant before choosing its boundary.
	authorizedRoot, _, _, err := resolveProjectPath(call.ProjectDirs, resolvedRepoRoot, true, false)
	if errors.Is(err, errProjectPathNotAllowed) {
		return gitRepository{}, &gitRepositoryError{reason: "repository_outside_project", detail: "git repository root is outside the authorized project directory"}
	}
	if err != nil {
		return gitRepository{}, &gitRepositoryError{reason: "project_root_unavailable", detail: err.Error()}
	}
	resolvedAuthorizedRoot, err := filepath.EvalSymlinks(authorizedRoot)
	if err != nil {
		return gitRepository{}, &gitRepositoryError{reason: "project_root_unavailable", detail: err.Error()}
	}
	return gitRepository{CWD: resolvedCWD, Root: resolvedRepoRoot, ProjectRoot: resolvedAuthorizedRoot}, nil
}

func runGit(ctx context.Context, dir string, stdoutLimit int, args ...string) gitExecResult {
	return runGitInput(ctx, dir, stdoutLimit, nil, args...)
}

func runGitInput(ctx context.Context, dir string, stdoutLimit int, input []byte, args ...string) gitExecResult {
	gitArgs := []string{"--no-pager", "-c", "core.fsmonitor=false", "-c", "color.ui=false"}
	gitArgs = append(gitArgs, args...)
	stdout := newTruncatingBuffer(stdoutLimit)
	stderr := newTruncatingBuffer(gitStderrLimitBytes)
	gitEnv := map[string]string{
		"GIT_ATTR_NOSYSTEM":   "1",
		"GIT_OPTIONAL_LOCKS":  "0",
		"GIT_PAGER":           "cat",
		"GIT_TERMINAL_PROMPT": "0",
		"LANG":                "C",
		"LC_ALL":              "C",
		"NO_COLOR":            "1",
		"PAGER":               "cat",
	}
	for key, value := range projectgit.ConfigEnvironment() {
		gitEnv[key] = value
	}
	env, err := commandEnvironment(gitEnv)
	if err != nil {
		return gitExecResult{stdout: stdout, stderr: stderr, err: err}
	}
	executable, err := resolveExecutableFromEnv("git", dir, env)
	if err != nil {
		return gitExecResult{stdout: stdout, stderr: stderr, err: errors.Join(err, exec.ErrNotFound)}
	}
	cmd := exec.CommandContext(ctx, executable, gitArgs...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	return gitExecResult{stdout: stdout, stderr: stderr, err: cmd.Run()}
}

func gitExecFailure(out Result, ctx context.Context, result gitExecResult, fallback string) Result {
	return toolJSONError(out, gitFailureReason(ctx, result.err, fallback), gitExecDetail(result))
}

func gitFailureReason(ctx context.Context, err error, fallback string) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timed_out"
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "git_unavailable"
	}
	return fallback
}

func gitExecDetail(result gitExecResult) string {
	if detail := strings.TrimSpace(result.stderr.String()); detail != "" {
		return detail
	}
	if result.err != nil {
		return result.err.Error()
	}
	return "git command failed"
}

func gitExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func parseGitLog(raw string) ([]gitCommit, error) {
	if raw == "" {
		return []gitCommit{}, nil
	}
	fields := strings.Split(raw, "\x00")
	if fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	const fieldsPerCommit = 7
	if len(fields)%fieldsPerCommit != 0 {
		return nil, errors.New("malformed git log output")
	}
	commits := make([]gitCommit, 0, len(fields)/fieldsPerCommit)
	for i := 0; i < len(fields); i += fieldsPerCommit {
		commits = append(commits, gitCommit{
			Hash:        fields[i],
			ShortHash:   fields[i+1],
			Parents:     strings.Fields(fields[i+2]),
			AuthorName:  fields[i+3],
			AuthorEmail: fields[i+4],
			AuthoredAt:  fields[i+5],
			Subject:     fields[i+6],
		})
	}
	return commits, nil
}

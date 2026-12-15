package tool

import "os/exec"

// commandSpec is shared by foreground and background command tools. A runner
// may wrap the executable, while the caller continues to own its lifecycle.
type commandSpec struct {
	SessionID       string
	ScratchDir      string
	Executable      string
	Args            []string
	CWD             string
	Env             []string
	CustomEnv       map[string]string
	ProjectDirs     []string
	RegisteredRoots []string
	SandboxMode     CommandSandboxMode
	StateKey        string
}

type commandExecution struct {
	Cmd         *exec.Cmd
	Sandboxed   bool
	SandboxKind string
	// The Windows MXC helper must join the job before receiving its request.
	// Start only after admission and after all streams have been connected.
	launch func(*exec.Cmd) error
}

func (e *commandExecution) start() error {
	cmd := e.Cmd
	if e.launch != nil {
		return e.launch(cmd)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := attachCommandProcess(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	return nil
}

type commandRunner interface {
	Prepare(commandSpec) (*commandExecution, error)
}

type directCommandRunner struct{}

func newDirectCommandRunner() commandRunner {
	return directCommandRunner{}
}

func (r *BuiltinRunner) setCommandRunner(commands commandRunner) {
	if commands == nil {
		commands = newDirectCommandRunner()
	}
	r.commands = commands
	r.processes.commands = commands
}

func (r *BuiltinRunner) RevokeCommandProject(projectID string) error {
	if cleaner, ok := r.commands.(ProjectResourceCleaner); ok {
		return cleaner.RevokeCommandProject(projectID)
	}
	return nil
}

func (directCommandRunner) Prepare(spec commandSpec) (*commandExecution, error) {
	executable, err := resolveExecutableFromEnv(spec.Executable, spec.CWD, spec.Env)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(executable, spec.Args...)
	cmd.Dir = spec.CWD
	cmd.Env = withCommandTempDir(append([]string(nil), spec.Env...), spec.ScratchDir)
	configureCommandProcess(cmd)
	return &commandExecution{Cmd: cmd}, nil
}

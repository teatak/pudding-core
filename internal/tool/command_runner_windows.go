package tool

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/teatak/pudding-core/internal/winsandbox"
	"golang.org/x/sys/windows"
)

type windowsCommandRunner struct {
	winsandbox.Projects
	home string
}

func newPlatformCommandRunner(home string) commandRunner { return &windowsCommandRunner{home: home} }

func (r *windowsCommandRunner) RevokeCommandProject(projectID string) error {
	if r.home == "" {
		return nil
	}
	return r.RemoveProject(r.home, "project:"+projectID)
}

func (r *windowsCommandRunner) Prepare(spec commandSpec) (*commandExecution, error) {
	if spec.SandboxMode == CommandSandboxBypass {
		return directCommandRunner{}.Prepare(spec)
	}
	if !winsandbox.Enabled() || spec.SandboxMode != CommandSandboxEnforce {
		return nil, errors.New("Windows MXC command sandbox is unavailable")
	}
	if !filepath.IsAbs(r.home) || !filepath.IsAbs(spec.Executable) || !strings.EqualFold(filepath.Base(spec.Executable), "pwsh.exe") {
		return nil, errors.New("Windows MXC requires Pudding home and PowerShell 7")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe)
	cmd.Dir = filepath.Dir(exe)
	// Model-supplied environment and arguments belong exclusively to the
	// sandboxed child. The host helper receives the request via a private pipe.
	configureCommandProcess(cmd)
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	return &commandExecution{Cmd: cmd, Sandboxed: true, SandboxKind: "windows-mxc", launch: func(cmd *exec.Cmd) error {
		return r.startMXC(cmd, spec)
	}}, nil
}

func (r *windowsCommandRunner) startMXC(cmd *exec.Cmd, spec commandSpec) (err error) {
	box, err := r.Open(r.home, spec.StateKey, spec.ProjectDirs, spec.RegisteredRoots, spec.CWD, spec.ScratchDir)
	attached := false
	defer func() {
		if err == nil {
			return
		}
		if cmd.Process != nil {
			_ = terminateCommandProcess(cmd)
			_ = cmd.Wait()
		} else if f, ok := cmd.Stdin.(*os.File); ok {
			f.Close()
		}
		if attached {
			err = errors.Join(err, releaseCommandProcess(cmd))
		} else if box != nil {
			err = errors.Join(err, box.Close())
		}
	}()
	if err != nil {
		return err
	}
	data, err := box.Request(spec.Executable, spec.Args, spec.CWD, spec.CustomEnv)
	if err != nil {
		return err
	}
	return winsandbox.Handshake(func(args []string, handles []windows.Handle) error {
		cmd.Args = append(cmd.Args, args...)
		for _, h := range handles {
			cmd.SysProcAttr.AdditionalInheritedHandles = append(cmd.SysProcAttr.AdditionalInheritedHandles, syscall.Handle(h))
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		if err := attachWindowsJob(cmd, box.Close); err != nil {
			return err
		}
		attached = true
		return nil
	}, data)
}

package tool

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/teatak/pudding-core/internal/agentprocess"
	"github.com/teatak/pudding-core/internal/winsandbox"
)

//go:embed assets/powershell_validate.ps1
var powerShellValidator string

type commandShellError struct{ reason, detail string }

func (e *commandShellError) Error() string { return e.detail }

func powerShellArgs(script string) []string {
	units := utf16.Encode([]rune(script))
	bytes := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(bytes[2*i:], unit)
	}
	return []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand", base64.StdEncoding.EncodeToString(bytes)}
}

func powerShellScript(command string) string {
	// Carry user text as data, not as interpolated bootstrap syntax. stdin stays
	// available for managed background processes. The original command is also
	// kept unchanged in the approval and result payloads.
	return `$ErrorActionPreference = 'Stop'
if ($PSVersionTable.PSEdition -ne 'Core' -or $PSVersionTable.PSVersion.Major -lt 7 -or ($IsWindows -and [System.Runtime.InteropServices.RuntimeInformation]::ProcessArchitecture -notin @('X64', 'Arm64'))) { throw 'PowerShell 7 (x64 or ARM64) is required on Windows' }
$OutputEncoding = [Console]::InputEncoding = [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$puddingSource = [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('` + base64.StdEncoding.EncodeToString([]byte(command)) + `'))
$puddingScript = [scriptblock]::Create($puddingSource + '

if (-not $?) { if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }; exit 1 }
exit 0
')
$global:LASTEXITCODE = 0
& $puddingScript
`
}

func powerShellInputLimit(command string) error {
	args := powerShellArgs(powerShellScript(command))
	if len(args[len(args)-1]) > 30000 {
		return fmt.Errorf("PowerShell command exceeds the Windows command-line limit; save a script in the project and invoke it instead")
	}
	return nil
}

// persistedPowerShellPATH is the PATH Windows gives new processes. The MSI adds
// its directory there, while this process keeps the PATH it started with.
var persistedPowerShellPATH = persistedWindowsPATH

func lookupPowerShell(goos string) (string, error) {
	if goos != "windows" {
		// Used by the optional portable PowerShell regression tests on macOS.
		return exec.LookPath("pwsh")
	}
	if executable, err := exec.LookPath("pwsh.exe"); err == nil {
		return executable, nil
	}
	for _, dir := range filepath.SplitList(persistedPowerShellPATH()) {
		candidate := filepath.Join(dir, "pwsh.exe")
		// Like exec.LookPath on Windows, accept any non-directory. winget installs
		// the MSIX package by default since PowerShell 7.6; its pwsh.exe is an
		// App Execution Alias in WindowsApps, which os.Stat reports as irregular.
		if info, err := os.Stat(candidate); err == nil && filepath.IsAbs(dir) && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

// CommandShellStatus reports whether the Windows command tool can find
// PowerShell 7. Version and architecture are still checked before each command.
type CommandShellStatus struct {
	State string `json:"state"` // installed, missing or not_required
	Path  string `json:"path,omitempty"`
}

func CurrentCommandShellStatus() CommandShellStatus {
	if runtime.GOOS != "windows" {
		return CommandShellStatus{State: "not_required"}
	}
	executable, err := lookupPowerShell(runtime.GOOS)
	if err != nil {
		return CommandShellStatus{State: "missing"}
	}
	return CommandShellStatus{State: "installed", Path: executable}
}

// inspectPowerShell returns the host-selected runtime and, only for a
// single literal command, its source words from the PowerShell parser.
func (r *BuiltinRunner) inspectPowerShell(ctx context.Context, call Call, command, goos string) (string, []string, error) {
	executable, err := lookupPowerShell(goos)
	if err != nil {
		return "", nil, &commandShellError{"shell_unavailable", "PowerShell 7 (x64 or ARM64) (pwsh.exe) is required on Windows; install it from Pudding's prompt or with `winget install --id Microsoft.PowerShell --exact --source winget`. No fallback to Windows PowerShell 5.1 or Git Bash."}
	}
	if err := powerShellInputLimit(command); err != nil {
		return "", nil, &commandShellError{"invalid_arguments", err.Error()}
	}
	// The parser itself runs on the host before approval. A writable
	// project must not be able to supply the parser through the host PATH.
	if winsandbox.Enabled() && call.CommandSandbox == CommandSandboxEnforce {
		executable, err = filepath.EvalSymlinks(executable)
		if err != nil || !filepath.IsAbs(executable) || !strings.EqualFold(filepath.Base(executable), "pwsh.exe") {
			return "", nil, &commandShellError{"shell_unavailable", "Could not verify the PowerShell 7 executable"}
		}
		for _, root := range call.ProjectDirs {
			dir, err := filepath.EvalSymlinks(root)
			if err != nil || pathInsideRoot(executable, dir) {
				return "", nil, &commandShellError{"shell_unavailable", "PowerShell 7 must be installed outside writable project directories"}
			}
		}
	}
	words, err := r.preflight.validate(ctx, executable, command, goos)
	return executable, words, err
}

// One host parser per runner. Only a single request can own the pipes,
// including while starting the process or discarding a failed response.
type powerShellParser struct {
	lifetime context.Context
	cancel   context.CancelFunc
	gate     chan struct{}
	worker   *powerShellWorker
	idle     *time.Timer
}

type powerShellWorker struct {
	cmd *exec.Cmd
	in  io.Writer
	out *bufio.Reader
}

func newPowerShellParser() *powerShellParser {
	ctx, cancel := context.WithCancel(context.Background())
	return &powerShellParser{lifetime: ctx, cancel: cancel, gate: make(chan struct{}, 1)}
}

func (p *powerShellParser) close() {
	p.cancel()
	p.gate <- struct{}{}
	p.discard()
	<-p.gate
}

func (p *powerShellParser) discard() {
	if p.idle != nil {
		p.idle.Stop()
		p.idle = nil
	}
	if w := p.worker; w != nil {
		p.worker = nil
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
	}
}

func (p *powerShellParser) release() {
	if p.worker != nil {
		if p.idle != nil {
			p.idle.Stop()
		}
		var timer *time.Timer
		timer = time.AfterFunc(5*time.Minute, func() {
			p.gate <- struct{}{}
			// A request may have renewed the idle timer while this one waited.
			if p.idle == timer {
				p.discard()
			}
			<-p.gate
		})
		p.idle = timer
	}
	<-p.gate
}

func (p *powerShellParser) start(executable string) error {
	// Never use the model's env/cwd. Only the fixed validator runs on the host.
	cmd := exec.CommandContext(p.lifetime, executable, powerShellArgs(powerShellValidator)...)
	env, err := commandEnvironment(nil)
	if err != nil {
		return err
	}
	cmd.Env = env
	agentprocess.Configure(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	p.worker = &powerShellWorker{cmd: cmd, in: in, out: bufio.NewReader(out)}
	return nil
}

func (w *powerShellWorker) parse(ctx context.Context, command string) ([]byte, error) {
	// Cancellation must unblock both the write and the read. Never hand a
	// partially consumed stream back to a later caller.
	stop := context.AfterFunc(ctx, func() { _ = w.cmd.Process.Kill() })
	_, err := io.WriteString(w.in, base64.StdEncoding.EncodeToString([]byte(command))+"\n")
	var line []byte
	if err == nil {
		line, err = w.out.ReadBytes('\n')
	}
	if !stop() || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return line, err
}

func (p *powerShellParser) validate(ctx context.Context, executable, command, goos string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.lifetime.Done():
		return nil, p.lifetime.Err()
	case p.gate <- struct{}{}:
	}
	defer p.release()
	if p.worker != nil && p.worker.cmd.Path != executable {
		p.discard()
	}
	var output []byte
	var err error
	// A reused process may have exited between requests. Only retry the
	// parser exchange, once, within the original budget. Never replay a command.
	for ctx.Err() == nil && p.lifetime.Err() == nil {
		reused := p.worker != nil
		if p.worker == nil {
			if err = p.start(executable); err != nil {
				break
			}
		}
		output, err = p.worker.parse(ctx, command)
		if err == nil {
			break
		}
		p.discard()
		if !reused {
			break
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if p.lifetime.Err() != nil {
		return nil, p.lifetime.Err()
	}
	if err != nil {
		return nil, &commandShellError{"shell_unavailable", fmt.Sprintf("PowerShell 7 preflight failed: %v", err)}
	}
	var parsed struct {
		Major      int      `json:"major"`
		Edition    string   `json:"edition"`
		Arch       string   `json:"arch"`
		Errors     []string `json:"errors"`
		Background bool     `json:"background"`
		Words      []string `json:"words"`
	}
	if err := json.Unmarshal(output, &parsed); err != nil {
		p.discard()
		return nil, &commandShellError{"shell_unavailable", "PowerShell returned an invalid preflight response"}
	}
	if !powerShellRuntimeSupported(parsed.Major, parsed.Edition, parsed.Arch, goos) {
		p.discard()
		return nil, &commandShellError{"shell_unavailable", "PowerShell 7 (x64 or ARM64) is required; Windows PowerShell 5.1 and x86 runtimes are not supported"}
	}
	if len(parsed.Errors) > 0 {
		return nil, &commandShellError{"invalid_arguments", "invalid PowerShell command: " + strings.Join(parsed.Errors, "; ")}
	}
	if parsed.Background {
		return nil, &commandShellError{"invalid_arguments", "PowerShell background operators are not supported; set background=true instead"}
	}
	return parsed.Words, nil
}

func powerShellRuntimeSupported(major int, edition, arch, goos string) bool {
	return major >= 7 && edition == "Core" && (goos != "windows" || arch == "X64" || arch == "Arm64")
}

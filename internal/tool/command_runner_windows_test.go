package tool

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/winsandbox"
	"golang.org/x/sys/windows"
)

// Run on a Windows desktop with PowerShell 7 and the MXC runtime.
// Each fixture owns its project, home and private control samples.
func TestWindowsMXC(t *testing.T) {
	if os.Getenv("PUDDING_TEST_WINDOWS_MXC") != "1" {
		t.Skip("requires an interactive Windows MXC test environment")
	}
	t.Setenv("PUDDING_WINDOWS_COMMAND_SANDBOX", "")
	if !winsandbox.Enabled() {
		t.Fatal("MXC runtime unavailable")
	}
	t.Setenv("SSH_AUTH_SOCK", "host-only")
	pwsh := testPowerShell(t)
	control := t.TempDir()
	home := filepath.Join(control, "pudding")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	project := filepath.Join(fixture, "中文 project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	const session = "sandbox"
	runner := NewBuiltinRunner(WithHomeDir(home), WithCommandSandbox(home))
	t.Cleanup(func() {
		if err := runner.Close(); err != nil {
			t.Error(err)
		}
	})
	run := func(t *testing.T, cmd string, extra map[string]any) Result {
		t.Helper()
		args := map[string]any{"scope": "project", "command": cmd}
		if extra["background"] != true {
			args["yield_ms"] = 60000
		}
		for k, v := range extra {
			args[k] = v
		}
		res := runner.Call(t.Context(), Call{Name: CommandRun, SessionID: session, ProjectDirs: []string{project}, Args: resultJSON(args)})
		if args["yield_ms"] == 60000 && res.Ok {
			if id, ok := decodeToolResult(t, res)["processID"].(string); ok && id != "" {
				// A cold Go build can outlast the maximum foreground wait.
				proc := runner.processes.Get(session, id)
				if proc == nil {
					t.Fatalf("missing yielded process %s", id)
				}
				select {
				case <-proc.done:
					if proc.finalResult == nil {
						t.Fatalf("no final result for %s", id)
					}
					return *proc.finalResult
				case <-t.Context().Done():
					t.Fatal("command did not finish")
				}
			}
		}
		return res
	}
	acl := func(path string) string {
		t.Helper()
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION|windows.GROUP_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		return sd.String()
	}
	driveMask := func() uint32 {
		t.Helper()
		mask, err := windows.GetLogicalDrives()
		if err != nil {
			t.Fatal(err)
		}
		return mask
	}
	input := filepath.Join(project, "input.txt")
	writePatchTestFile(t, input, "project")
	initialACL, initialFileACL, drives := acl(project), acl(input), driveMask()
	checkCleanup := func(t *testing.T) {
		t.Helper()
		if acl(project) != initialACL || acl(input) != initialFileACL || driveMask() != drives {
			t.Fatalf("project permissions or drive mapping changed after cleanup: %q -> %q, %q -> %q, %x -> %x", initialACL, acl(project), initialFileACL, acl(input), drives, driveMask())
		}
	}
	t.Run("project_and_session", func(t *testing.T) {
		defer checkCleanup(t)
		file := Call{SessionID: session, Name: FileWrite, Args: resultJSON(map[string]string{"scope": "temp", "path": "from-tool", "content": "hello"})}
		if res := runner.Call(t.Context(), file); !res.Ok {
			t.Fatal(res.Content)
		}
		res := run(t, `
if ($env:SSH_AUTH_SOCK -or $env:EXAMPLE -ne 'custom') {throw 'wrong environment'}
if ([IO.File]::ReadAllText('input.txt') -ne 'project') {throw 'wrong cwd'}
[IO.File]::WriteAllText('result.txt', '项目')
$text = [IO.File]::ReadAllText([IO.Path]::Combine($env:TEMP, 'from-tool'))
[IO.File]::WriteAllText([IO.Path]::Combine($env:TMP, 'from-command'), $text + ' world')
[console]::WriteLine("测试")
[console]::Error.WriteLine("错误流")
`, map[string]any{"env": map[string]string{"EXAMPLE": "custom"}})
		p := decodeCommandPayload(t, res)
		if !res.Ok || !p.OK || p.ExitCode != 0 || p.Execution != "sandbox" || p.SandboxKind != "windows-mxc" || !strings.Contains(p.Stdout, "测试") || !strings.Contains(p.Stderr, "错误流") || p.CWD != project {
			t.Fatal(res.Content)
		}
		if a := acl(filepath.Join(project, "result.txt")); strings.Contains(a, "S-1-15-2-") {
			t.Fatalf("new file retained a container grant: %s", a)
		}
		if got := readPatchTestFile(t, filepath.Join(project, "result.txt")); got != "项目" {
			t.Fatal(got)
		}
		file.Name = FileSlice
		file.Args = resultJSON(map[string]string{"scope": "temp", "path": "from-command"})
		if got := runner.Call(t.Context(), file); !got.Ok || !strings.Contains(got.Content, "hello world") {
			t.Fatal(got.Content)
		}
	})
	t.Run("isolation", func(t *testing.T) {
		defer checkCleanup(t)
		private := t.TempDir()
		otherSession := testSessionScratch(t, runner, "other")
		link := filepath.Join(project, "junction")
		if data, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, private).CombinedOutput(); err != nil {
			t.Fatalf("junction: %s %v", data, err)
		}
		for _, dir := range []string{private, fixture, otherSession} {
			writePatchTestFile(t, filepath.Join(dir, "secret"), "private")
		}
		t.Cleanup(func() {
			if err := os.Remove(link); err != nil {
				t.Error(err)
			}
		})
		if readPatchTestFile(t, filepath.Join(link, "secret")) != "private" {
			t.Fatal("invalid junction")
		}
		script := fmt.Sprintf(`
$dirs = @(%s, %s, %s, %s)
foreach ($dir in $dirs) {
 $file=[IO.Path]::Combine($dir, 'secret')
 try { [void][IO.File]::ReadAllText($file); throw "unexpected read $file" } catch [UnauthorizedAccessException] {}
 try { [void][IO.Directory]::GetFiles($dir); throw "unexpected list $dir" } catch [UnauthorizedAccessException] {}
 try { [IO.File]::WriteAllText($file, 'changed'); throw "unexpected write $file" } catch [UnauthorizedAccessException] {}
 try { [IO.File]::WriteAllText([IO.Path]::Combine($dir,'unexpected'), 'new'); throw "unexpected create $dir" } catch [UnauthorizedAccessException] {}
}
[console]::WriteLine('denied')
`, psQuote(private), psQuote(fixture), psQuote(otherSession), psQuote(link))
		res := run(t, script, nil)
		for _, dir := range []string{private, fixture, otherSession} {
			if got := readPatchTestFile(t, filepath.Join(dir, "secret")); got != "private" {
				t.Errorf("changed private sample %s", dir)
			}
			if _, err := os.Stat(filepath.Join(dir, "unexpected")); !os.IsNotExist(err) {
				t.Errorf("unexpected file: %v", err)
			}
		}
		if p := decodeCommandPayload(t, res); !res.Ok || p.ExitCode != 0 || !strings.Contains(p.Stdout, "denied") {
			t.Fatal(res.Content)
		}
	})
	t.Run("failed_start", func(t *testing.T) {
		defer checkCleanup(t)
		for _, registered := range [][]string{nil, {project}} {
			execution, err := runner.commands.Prepare(commandSpec{SessionID: session, StateKey: "project:test", Executable: filepath.Join(project, "missing", "pwsh.exe"), CWD: project, ProjectDirs: []string{project}, RegisteredRoots: registered})
			if err != nil {
				t.Fatal(err)
			}
			if err := execution.start(); err == nil || !strings.Contains(err.Error(), "MXC launch failed") {
				t.Fatalf("expected a native startup error: %v", err)
			}
			if execution.Cmd.ProcessState == nil || !execution.Cmd.ProcessState.Exited() {
				t.Fatal("helper still running after failed launch")
			}
			checkCleanup(t)
		}
		// Reject a project which would expose the daemon home.
		execution, err := runner.commands.Prepare(commandSpec{Executable: pwsh, CWD: project, ProjectDirs: []string{project, control}, Args: powerShellArgs("exit 0")})
		if err != nil {
			t.Fatal(err)
		}
		if err := execution.start(); err == nil || !strings.Contains(err.Error(), "would expose") {
			t.Fatalf("unsafe root: %v", err)
		}
	})

	t.Run("per_command_roots", func(t *testing.T) {
		defer checkCleanup(t)
		next := t.TempDir()
		nextACL := acl(next)
		call := func(id, dir, script string, background bool) Result {
			t.Helper()
			args := map[string]any{"scope": "project", "command": script, "background": background}
			res := runner.Call(t.Context(), Call{Name: CommandRun, SessionID: id, CommandStateKey: "project:test", ProjectDirs: []string{dir}, Args: resultJSON(args)})
			if !res.Ok {
				t.Fatal(res.Content)
			}
			return res
		}
		defer runner.CloseSession("one")
		defer runner.CloseSession("two")
		read := "Get-Content -LiteralPath input.txt"
		first := decodeCommandPayload(t, call("one", project, read, false))
		projectACL := acl(project)
		if first.ExitCode != 0 || strings.TrimSpace(first.Stdout) != "project" || projectACL != initialACL || driveMask() != drives {
			t.Fatalf("project read changed permissions or drive mappings: %+v, %s", first, projectACL)
		}
		second := decodeCommandPayload(t, call("one", project, read, false))
		if second.ExitCode != 0 || strings.TrimSpace(second.Stdout) != "project" || acl(project) != projectACL {
			t.Fatalf("project permissions changed between commands: %+v", second)
		}
		other := decodeCommandPayload(t, call("two", project, read, false))
		if other.ExitCode != 0 || strings.TrimSpace(other.Stdout) != "project" || acl(project) != projectACL {
			t.Fatalf("another session changed project permissions: %+v", other)
		}
		runner.CloseSession("two")
		if acl(project) != projectACL {
			t.Fatal("closing another session changed project permissions")
		}

		// An existing background task keeps the old directory. A new command
		// in the same session with changed roots must not inherit it.
		bg := call("one", project, "if ([Console]::ReadLine() -ne 'read' -or [IO.File]::ReadAllText('input.txt') -ne 'project') { exit 1 }", true)
		id, _ := decodeToolResult(t, bg)["processID"].(string)
		proc := runner.processes.Get("one", id)
		if proc == nil {
			t.Fatal(bg.Content)
		}
		restricted := decodeCommandPayload(t, call("one", next, fmt.Sprintf("try { [IO.File]::ReadAllText(%s); exit 1 } catch [UnauthorizedAccessException] { 'denied' }", psQuote(input)), false))
		if restricted.ExitCode != 0 || strings.TrimSpace(restricted.Stdout) != "denied" || acl(project) != projectACL {
			t.Fatalf("changed roots must isolate new commands: %+v", restricted)
		}
		if _, err := proc.writeInput(t.Context(), "read\n"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-proc.done:
		case <-time.After(15 * time.Second):
			t.Fatal("background command did not finish")
		}
		if s := proc.snapshot(); s.ExitCode == nil || *s.ExitCode != 0 || acl(project) != initialACL || acl(next) != nextACL {
			t.Fatalf("background task failed or changed permissions: %+v", s)
		}
		runner.CloseSession("one")
		if acl(next) != nextACL {
			t.Fatal("session close changed permissions")
		}
	})

	t.Run("registered_project", func(t *testing.T) {
		defer checkCleanup(t)
		open := func() *MultiRunner {
			return NewMultiRunner(NewBuiltinRunner(WithHomeDir(home), WithCommandSandbox(home)))
		}
		extra := t.TempDir()
		sample := filepath.Join(extra, "extra.txt")
		writePatchTestFile(t, sample, "one-off")
		extraACL := acl(extra)
		call := func(r *MultiRunner, sid, key, script string, roots ...string) Result {
			t.Helper()
			return r.Call(t.Context(), Call{Name: CommandRun, SessionID: sid, CommandStateKey: "project:" + key,
				CommandProjectRoots: roots[:1], ProjectDirs: roots,
				Args: resultJSON(map[string]any{"scope": "project", "cwd": roots[0], "command": script, "yield_ms": 60000})})
		}
		output := func(res Result) string {
			t.Helper()
			p := decodeCommandPayload(t, res)
			if !res.Ok || !p.OK || p.ExitCode != 0 || p.SandboxKind != "windows-mxc" {
				t.Fatal(res.Content)
			}
			return strings.TrimSpace(p.Stdout)
		}
		first := open()
		source := filepath.Join(project, "moving.txt")
		movedFile := filepath.Join(extra, "moved.txt")
		writePatchTestFile(t, source, "moving")
		cache := output(call(first, "one", "A", fmt.Sprintf(`
if ([IO.File]::ReadAllText('moving.txt') -ne 'moving') {throw 'missing source'}
if ([IO.File]::ReadAllText(%s) -ne 'one-off') {throw 'missing extra'}
[IO.File]::WriteAllText([IO.Path]::Combine($env:GOCACHE, 'marker'), 'compiled')
[Console]::WriteLine($env:GOCACHE)`, psQuote(sample)), project, extra))
		marker := filepath.Join(cache, "marker")
		saved := filepath.Join(filepath.Dir(cache), "cache.json")
		if readPatchTestFile(t, marker) != "compiled" || readPatchTestFile(t, saved) == "" || acl(extra) != extraACL {
			t.Fatal("missing project state or extra access persisted")
		}
		granted := acl(project)
		first.CloseSession("one")
		if err := first.Close(); err != nil || granted != initialACL || acl(project) != granted || driveMask() != drives {
			t.Fatalf("shutdown changed permissions or kept a drive: %v", err)
		}
		deny := func(path string) string {
			return fmt.Sprintf(`
try { [void][IO.File]::ReadAllText(%[1]s); throw 'unexpected read' } catch [UnauthorizedAccessException] {}
try { [IO.File]::WriteAllText(%[1]s, 'overwritten'); throw 'unexpected write' } catch [UnauthorizedAccessException] {}
`, psQuote(path))
		}
		// Same-volume moves preserve NTFS ACLs. A previous command must
		// not confer any rights to the file at its new path.
		if err := os.Rename(source, movedFile); err != nil {
			t.Fatal(err)
		}
		second := open()
		t.Cleanup(func() {
			if err := second.Close(); err != nil {
				t.Error(err)
			}
		})
		got := output(call(second, "two", "A", deny(sample)+deny(saved)+deny(movedFile)+`
if ([IO.File]::ReadAllText([IO.Path]::Combine($env:GOCACHE, 'marker')) -ne 'compiled') {throw 'lost cache'}
[Console]::WriteLine($env:GOCACHE)`, project))
		if got != cache || acl(project) != granted || readPatchTestFile(t, movedFile) != "moving" {
			t.Fatalf("project not reused: %q -> %q", cache, got)
		}
		other := output(call(second, "three", "B", deny(input)+deny(marker)+"[Console]::WriteLine($env:GOCACHE)", extra))
		if other == cache || acl(extra) != extraACL {
			t.Fatal("second project changed permissions or shared a cache")
		}
		// A new object at the same path cannot inherit access to the saved cache.
		moved := project + "-old"
		if err := os.Rename(project, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(project, 0700); err != nil {
			t.Fatal(err)
		}
		third := open()
		defer third.Close()
		bad := call(third, "four", "A", "exit 0", project)
		if bad.Ok || !strings.Contains(bad.Content, "project directory changed") {
			t.Fatalf("accepted replacement: %s", bad.Content)
		}
		if err := os.Remove(project); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(moved, project); err != nil {
			t.Fatal(err)
		}
		if err := third.RevokeCommandProject("A"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(other); err != nil || acl(extra) != extraACL {
			t.Fatal("revocation affected another project")
		}
		if err := third.RevokeCommandProject("B"); err != nil || acl(extra) != extraACL {
			t.Fatalf("extra access after revocation: %v", err)
		}
		for _, path := range []string{saved, cache, other} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("state remaining after revocation: %s: %v", path, err)
			}
		}
	})

	t.Run("network", func(t *testing.T) {
		defer checkCleanup(t)
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		destinations := []string{listener.Addr().String()}
		if address := os.Getenv("PUDDING_TEST_WINDOWS_HTTPS"); address != "" {
			destinations = append(destinations, net.JoinHostPort(address, "443"))
		}
		for _, target := range destinations {
			controlConnect := func() *net.TCPAddr {
				t.Helper()
				conn, err := net.DialTimeout("tcp4", target, 4*time.Second)
				if err != nil {
					t.Fatalf("network control %s: %v", target, err)
				}
				defer conn.Close()
				if target == listener.Addr().String() {
					// The next accepted connection must be this control. Any
					// connection queued by the sandbox fails the second check.
					if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
						t.Fatal(err)
					}
					accepted, err := listener.Accept()
					if err != nil {
						t.Fatal(err)
					}
					defer accepted.Close()
					if accepted.RemoteAddr().String() != conn.LocalAddr().String() {
						t.Fatal("unexpected loopback connection")
					}
				}
				return conn.RemoteAddr().(*net.TCPAddr)
			}
			remote := controlConnect()
			script := fmt.Sprintf(`
$tcp=[Net.Sockets.TcpClient]::new()
try { $tcp.Connect([Net.IPAddress]::Parse('%s'), %d); throw 'unexpected network access' }
catch [Net.Sockets.SocketException] { [Console]::WriteLine($_.Exception.NativeErrorCode) }
finally { $tcp.Dispose() }
`, remote.IP, remote.Port)
			res := run(t, script, nil)
			p := decodeCommandPayload(t, res)
			code := strings.TrimSpace(p.Stdout)
			// Windows can silently drop loopback SYNs. Verify the actual
			// listener before and after, independent of the socket error.
			local := target == listener.Addr().String()
			if local {
				controlConnect()
			}
			if !res.Ok || p.ExitCode != 0 || (code != "10013" && !(local && code == "10060")) {
				t.Errorf("sandbox socket %s: %s", target, res.Content)
			}
		}
	})
	if os.Getenv("PUDDING_TEST_WINDOWS_TOOLCHAIN") == "1" {
		t.Run("toolchain", func(t *testing.T) {
			// Check HEAD creation both under a volume root and below private
			// ancestors, where the previous backend failed to lock HEAD.
			const initCommand = "git init -q new-repo"
			t.Run("init", func(t *testing.T) {
				dir, err := os.MkdirTemp(filepath.VolumeName(project)+string(filepath.Separator), "pudding-git-init-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.RemoveAll(dir); err != nil {
						t.Error(err)
					}
				})
				before := acl(dir)
				res := runner.Call(t.Context(), Call{Name: CommandRun, ProjectDirs: []string{dir}, Args: resultJSON(map[string]string{"scope": "project", "command": initCommand})})
				p := decodeCommandPayload(t, res)
				if !res.Ok || p.ExitCode != 0 || p.Execution != "sandbox" || !strings.HasPrefix(readPatchTestFile(t, filepath.Join(dir, "new-repo", ".git", "HEAD")), "ref: refs/heads/") {
					t.Fatal(res.Content)
				}
				if acl(dir) != before || driveMask() != drives {
					t.Fatal("unexpected permissions or drive after git init")
				}
			})
			defer checkCleanup(t)
			// Use an existing local repository, as in a normal coding session.
			initRepo := exec.Command("git.exe", "init", "-q", ".")
			initRepo.Dir = project
			initRepo.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"))
			if data, err := initRepo.CombinedOutput(); err != nil {
				t.Fatalf("git fixture: %v %s", err, data)
			}
			writePatchTestFile(t, filepath.Join(project, "package.json"), `{"name":"pudding-sandbox-test","version":"1.0.0","scripts":{"build":"node build.js"}}`)
			writePatchTestFile(t, filepath.Join(project, "build.js"), `const fs = require("node:fs");
const temp = fs.realpathSync(require("node:os").tmpdir());
fs.writeFileSync(require("node:path").join(temp, "from-node"), "shared scratch");
fs.writeFileSync("output.txt","built");`)
			writePatchTestFile(t, filepath.Join(project, "go.mod"), "module example.org/test\n\ngo 1.23\n")
			writePatchTestFile(t, filepath.Join(project, "main_test.go"), `package example
import (
	"path/filepath"
	"testing"
)
func TestGo(t *testing.T) {
	if _, err := filepath.EvalSymlinks(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}
`)
			for _, tc := range []struct{ name, command, want string }{
				{"add", "git add input.txt", ""},
				{"status", "git status --short", "A  input.txt"},
				{"diff", "git diff --cached -- input.txt", "+project"},
				{"npm", "npm.cmd run build", "node build.js"},
				{"go", "go test -v ./...", "--- PASS: TestGo"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					res := run(t, tc.command, map[string]any{"timeout_ms": 140000, "env": map[string]string{"CGO_ENABLED": "0", "GOPROXY": "off", "GOTOOLCHAIN": "local", "NPM_CONFIG_OFFLINE": "true"}})
					p := decodeCommandPayload(t, res)
					if !res.Ok || p.ExitCode != 0 || !strings.Contains(p.Stdout, tc.want) {
						t.Errorf("%s exit=%d %s\nstdout=%s\nstderr=%s", tc.name, p.ExitCode, p.Error, p.Stdout, p.Stderr)
					}
					if tc.name == "npm" {
						file := runner.Call(t.Context(), Call{Name: FileSlice, SessionID: session, Args: resultJSON(map[string]string{"scope": "temp", "path": "from-node"})})
						if !file.Ok || !strings.Contains(file.Content, "shared scratch") {
							t.Fatalf("cannot read Node output via session temp: %s", file.Content)
						}
					}
				})
			}
			t.Run("init_private_parent", func(t *testing.T) {
				before := acl(fixture)
				res := run(t, initCommand, map[string]any{"env": map[string]string{"LC_ALL": "C"}})
				p := decodeCommandPayload(t, res)
				if !res.Ok || p.Execution != "sandbox" || p.ExitCode != 0 || acl(fixture) != before {
					t.Fatal(res.Content)
				}
				if !strings.HasPrefix(readPatchTestFile(t, filepath.Join(project, "new-repo", ".git", "HEAD")), "ref: refs/heads/") {
					t.Fatal("git init did not create HEAD")
				}
			})
			if readPatchTestFile(t, filepath.Join(project, "output.txt")) != "built" {
				t.Fatal("missing build output")
			}
		})
	}

	t.Run("exit_and_timeout", func(t *testing.T) {
		defer checkCleanup(t)
		res := run(t, "exit 17", nil)
		if p := decodeCommandPayload(t, res); !res.Ok || !p.OK || p.ExitCode != 17 || p.Reason != "non_zero_exit" {
			t.Fatal(res.Content)
		}
		res = run(t, "Start-Sleep -Seconds 20", map[string]any{"timeout_ms": 500})
		if res.Ok || !decodeCommandPayload(t, res).TimedOut {
			t.Fatal(res.Content)
		}
	})
	for _, mode := range []string{"yield", "background", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			defer checkCleanup(t)
			args := map[string]any{"background": true}
			if mode == "yield" {
				args = map[string]any{"yield_ms": 0}
			}
			ready := mode + ".pid"
			res := run(t, fmt.Sprintf(`
if ('%s' -eq 'background' -and [Console]::ReadLine() -ne 'start') {throw 'background stdin'}
$p=[Diagnostics.ProcessStartInfo]::new([IO.Path]::Combine($PSHOME,'pwsh.exe'),'-NoProfile -NonInteractive -Command "Start-Sleep -Seconds 45"')
$p.UseShellExecute=$false
$child=[Diagnostics.Process]::Start($p)
[IO.File]::WriteAllText('%s',[string]$child.Id)
Start-Sleep -Seconds 45
`, mode, ready), args)
			msg := decodeToolResult(t, res)
			id, _ := msg["processID"].(string)
			if !res.Ok || id == "" || (mode == "yield" && msg["yielded"] != true) {
				t.Fatal(res.Content)
			}
			proc := runner.processes.Get(session, id)
			if proc == nil {
				t.Fatalf("missing process %q", id)
			}
			if mode == "background" {
				if _, err := proc.writeInput(t.Context(), "start\n"); err != nil {
					t.Fatal(err)
				}
			}
			deadline := time.After(12 * time.Second)
			var child windows.Handle
			for child == 0 {
				select {
				case <-proc.done:
					t.Fatalf("early exit: %+v", proc.snapshot())
				case <-deadline:
					t.Fatal("child startup timed out")
				case <-time.After(40 * time.Millisecond):
					content, err := os.ReadFile(filepath.Join(project, ready))
					if err != nil || len(content) == 0 {
						continue
					}
					pid, err := strconv.Atoi(string(content))
					if err != nil {
						t.Fatal(err)
					}
					child, err = windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			defer windows.CloseHandle(child)
			if mode == "shutdown" {
				if err := runner.Close(); err != nil {
					t.Fatal(err)
				}
			} else if _, err := runner.StopBackgroundProcess(session, id); err != nil {
				t.Fatal(err)
			}
			select {
			case <-proc.done:
			case <-time.After(8 * time.Second):
				t.Fatal("process still running")
			}
			if status, err := windows.WaitForSingleObject(child, 1500); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Fatalf("child still running: status=%d err=%v", status, err)
			}
		})
	}
}

func TestWindowsPowerShellReadBoundary(t *testing.T) {
	t.Setenv("PUDDING_WINDOWS_COMMAND_SANDBOX", "")
	runner := NewBuiltinRunner()
	t.Cleanup(func() { _ = runner.Close() })
	if !winsandbox.Enabled() {
		if os.Getenv("PUDDING_TEST_WINDOWS_MXC") == "1" {
			t.Fatal("MXC runtime unavailable")
		}
		call := Call{Name: CommandRun, ProjectDirs: []string{t.TempDir()}, Args: resultJSON(map[string]string{"scope": "project", "command": "Get-Location"})}
		details, err := runner.ApprovalDetails(t.Context(), call)
		if err != nil || call.BindPowerShellRead(details, true) {
			t.Fatalf("unsupported MXC must never authorize a sandbox read: %v", err)
		}
		return
	}
	project, private := t.TempDir(), t.TempDir()
	for _, dir := range []string{project, private} {
		writePatchTestFile(t, filepath.Join(dir, "main.go"), "test data")
	}
	if data, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", filepath.Join(project, "link"), private).CombinedOutput(); err != nil {
		t.Fatalf("junction: %s %v", data, err)
	}
	if err := os.Link(filepath.Join(private, "main.go"), filepath.Join(project, "alias.go")); err != nil {
		t.Fatal(err)
	}
	hidden := filepath.Join(project, "hidden.go")
	writePatchTestFile(t, hidden, "hidden")
	p, err := windows.UTF16PtrFromString(hidden)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetFileAttributes(p, windows.FILE_ATTRIBUTE_HIDDEN); err != nil {
		t.Fatal(err)
	}
	call := Call{Name: CommandRun, ProjectDirs: []string{project}}
	t.Run("reject project runtime before parsing", func(t *testing.T) {
		writeFakePowerShell(t, project)
		t.Setenv("PATH", project)
		_, _, err := runner.inspectPowerShell(t.Context(), call, "Get-Location", "windows")
		if err == nil || !strings.Contains(err.Error(), "outside writable project") {
			t.Fatalf("unexpected runtime check: %v", err)
		}
	})
	check := func(command string, want bool) {
		t.Helper()
		call.Args = resultJSON(map[string]string{"scope": "project", "command": command})
		details, err := runner.ApprovalDetails(t.Context(), call)
		if err != nil || call.BindPowerShellRead(details, true) != want {
			t.Fatalf("preflight %q: want read=%v, err=%v", command, want, err)
		}
	}
	check("Get-Content link/main.go", false)
	check("Get-Content alias.go", false)
	check("Get-Content hidden.go", false)
	check("Get-Content main.go", true)
	args, err := decodeCommandRunArgs(call.Args)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := resolveCommandCWD(call.ProjectDirs, "")
	if err != nil {
		t.Fatal(err)
	}
	args.Command = "Get-Content other.go"
	if _, _, _, err := runner.commandInvocation(t.Context(), call, args, cwd); err == nil {
		t.Fatal("changed command reused a preflight")
	}
	args.Command = "Get-Content main.go"
	if _, _, _, err := runner.commandInvocation(t.Context(), call, args, private); err == nil {
		t.Fatal("changed cwd reused a preflight")
	}
	call.CommandSandbox = CommandSandboxBypass
	if _, _, _, err := runner.commandInvocation(t.Context(), call, args, cwd); err == nil {
		t.Fatal("sandbox read was allowed to run on the host")
	}
}

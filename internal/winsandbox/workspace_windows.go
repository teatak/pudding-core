package winsandbox

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/teatak/pudding-core/internal/projectpath"
	"golang.org/x/sys/windows"
)

// Workspace holds only directory handles and private command state. The OS
// applies path rules to the workload; the daemon never edits project ACLs.
type Workspace struct {
	owner                       *Projects
	cache                       *buildCache
	state, scratch              string
	handles                     []windows.Handle
	write                       []string
	scratchDrive, scratchTarget *uint16
}

func (c *Workspace) pin(dir string) (directoryID, error) {
	h, id, err := openDirectory(dir)
	if err != nil {
		return id, err
	}
	c.handles = append(c.handles, h)
	c.write = append(c.write, dir)
	return id, nil
}

func (p *Projects) Open(home, key string, projects, registered []string, cwd, scratch string) (_ *Workspace, err error) {
	_, actual, _, err := projectpath.Resolve(projects, cwd, true, false)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(actual, cwd) {
		return nil, errors.New("command working directory changed")
	}
	profile, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	temp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return nil, err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return nil, err
	}
	c := &Workspace{owner: p}
	defer func() {
		if err != nil {
			err = errors.Join(err, c.Close())
		}
	}()
	var fixed []string
	var ids []directoryID
	registered = projectpath.NormalizeRoots(registered)
	for _, path := range projectpath.NormalizeRoots(projects) {
		dir, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		if projectpath.Inside(home, dir) || projectpath.Inside(dir, home) || projectpath.Inside(profile, dir) || projectpath.Inside(temp, dir) {
			return nil, fmt.Errorf("project would expose the application, user or system temp directory: %q", dir)
		}
		id, err := c.pin(dir)
		if err != nil {
			return nil, err
		}
		if slices.Contains(registered, path) {
			fixed = append(fixed, dir)
			ids = append(ids, id)
		}
	}
	if len(fixed) != len(registered) {
		return nil, errors.New("registered project directories changed")
	}
	c.state, err = os.MkdirTemp(temp, "pudding-mxc-")
	if err != nil {
		return nil, err
	}
	for _, part := range []string{"home", "roaming", "local", "cache", "temp"} {
		if err = os.Mkdir(filepath.Join(c.state, part), 0700); err != nil {
			return nil, err
		}
	}
	c.write = append(c.write, c.state)
	c.scratch = filepath.Join(c.state, "temp")
	if scratch != "" {
		if _, err = c.pin(scratch); err != nil {
			return nil, err
		}
		c.scratch = scratch
	}
	if err := c.mapScratch(); err != nil {
		return nil, err
	}
	if len(fixed) > 0 && strings.HasPrefix(key, "project:") {
		c.cache, err = p.acquire(home, key, fixed, ids)
		if err != nil {
			return nil, err
		}
		id, err := c.pin(c.cache.cachePath())
		if err != nil {
			return nil, err
		}
		if id != c.cache.IDs[len(fixed)] {
			return nil, errors.New("Windows sandbox build cache was replaced")
		}
	}
	return c, nil
}

// Go's EvalSymlinks walks every ancestor of TEMP with FindFirstFile.
// A short-lived drive alias lets it stop at the authorized directory. MXC
// still enforces the original path, with no access to the private parents.
var driveMu sync.Mutex

func (c *Workspace) mapScratch() error {
	driveMu.Lock()
	defer driveMu.Unlock()
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(c.scratch)
	if err != nil {
		return err
	}
	for letter := 'Z'; letter >= 'D'; letter-- {
		if mask&(1<<(letter-'A')) != 0 {
			continue
		}
		name := string(letter) + ":"
		drive, _ := windows.UTF16PtrFromString(name)
		if err := windows.DefineDosDevice(windows.DDD_NO_BROADCAST_SYSTEM, drive, target); err != nil {
			return err
		}
		c.scratchDrive, c.scratchTarget = drive, target
		c.scratch = name + "\\"
		return nil
	}
	return errors.New("no free drive letter for MXC scratch directory")
}

func (c *Workspace) Close() error {
	var errs []error
	if c.scratchDrive != nil {
		driveMu.Lock()
		errs = append(errs, windows.DefineDosDevice(windows.DDD_REMOVE_DEFINITION|windows.DDD_EXACT_MATCH_ON_REMOVE|windows.DDD_NO_BROADCAST_SYSTEM, c.scratchDrive, c.scratchTarget))
		driveMu.Unlock()
	}
	for _, h := range c.handles {
		errs = append(errs, windows.CloseHandle(h))
	}
	if c.cache != nil {
		errs = append(errs, c.owner.release(c.cache))
	}
	if c.state != "" {
		errs = append(errs, os.RemoveAll(c.state))
	}
	return errors.Join(errs...)
}

// Emit the SDK's V1 one-shot contract. Keep Win32k for PowerShell DLL startup
// but block clipboard, input injection and network access, including loopback.
func (c *Workspace) Request(exe string, args []string, cwd string, custom map[string]string) ([]byte, error) {
	read := []string{filepath.Dir(exe)}
	for _, key := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)"} {
		if dir := os.Getenv(key); filepath.IsAbs(dir) && filepath.Dir(dir) != dir {
			if _, err := os.Stat(dir); err == nil {
				read = append(read, dir)
			}
		}
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	return json.Marshal(map[string]any{
		"version": "1.0.0", "containerId": hex.EncodeToString(nonce[:]), "containment": "processcontainer",
		"lifecycle":        map[string]bool{"destroyOnExit": true, "preservePolicy": false},
		"process":          map[string]any{"commandLine": windows.ComposeCommandLine(append([]string{exe}, args...)), "timeout": 0, "cwd": cwd, "env": c.environment(custom)},
		"filesystem":       map[string][]string{"readwritePaths": c.write, "readonlyPaths": read, "deniedPaths": {}},
		"network":          map[string]any{"egress": map[string]string{"default": "deny"}, "ingress": map[string]string{"default": "deny", "hostLoopback": "deny"}},
		"telemetry":        map[string]bool{"enabled": false},
		"ui":               map[string]any{"disable": false, "clipboard": "none", "injection": false},
		"processContainer": map[string]any{"leastPrivilege": false, "capabilities": []string{}},
	})
}

// Never inherit credentials, login configuration, SSH agents or the user's
// writable caches. The caller supplies the explicit command env separately.
func (c *Workspace) environment(custom map[string]string) []string {
	values := map[string]string{}
	for _, k := range []string{"PATH", "PATHEXT", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "OS", "PROCESSOR_ARCHITECTURE", "NUMBER_OF_PROCESSORS", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)"} {
		if v := os.Getenv(k); v != "" {
			values[k] = v
		}
	}
	for key, value := range custom {
		values[strings.ToUpper(strings.TrimSpace(key))] = value
	}
	home := filepath.Join(c.state, "home")
	cache := filepath.Join(c.state, "cache")
	values["USERPROFILE"], values["HOME"] = home, home
	values["HOMEDRIVE"] = filepath.VolumeName(home)
	values["HOMEPATH"] = strings.TrimPrefix(home, values["HOMEDRIVE"])
	values["APPDATA"] = filepath.Join(c.state, "roaming")
	values["LOCALAPPDATA"] = filepath.Join(c.state, "local")
	values["TMPDIR"], values["TMP"], values["TEMP"] = c.scratch, c.scratch, c.scratch
	values["GIT_CONFIG_GLOBAL"] = filepath.Join(home, ".gitconfig")
	values["GIT_CONFIG_NOSYSTEM"] = "1"
	values["GIT_TERMINAL_PROMPT"] = "0"
	values["GOCACHE"] = filepath.Join(cache, "go-build")
	if c.cache != nil {
		values["GOCACHE"] = c.cache.cachePath()
	}
	values["GOPATH"] = filepath.Join(cache, "go")
	values["GOMODCACHE"] = filepath.Join(cache, "go", "pkg", "mod")
	values["GOENV"] = "off"
	values["NPM_CONFIG_USERCONFIG"] = filepath.Join(home, ".npmrc")
	values["NPM_CONFIG_CACHE"] = filepath.Join(cache, "npm")
	values["POWERSHELL_TELEMETRY_OPTOUT"] = "1"
	values["POWERSHELL_UPDATECHECK"] = "Off"
	env := make([]string, 0, len(values))
	for key, value := range values {
		env = append(env, key+"="+value)
	}
	return env
}

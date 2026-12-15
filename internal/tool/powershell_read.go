package tool

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/teatak/pudding-core/internal/winsandbox"
)

// A read is specific to a single preflight. The public approval details and
// result retain the original spelling, but execution uses only the checked
// cmdlet and literal arguments, never the model's script.
type powerShellRead struct {
	executable, cwd, source string
	cmdlet, path, switches  string
}

func eligiblePowerShellRead(args commandRunArgs) bool {
	return args.Execution == CommandExecutionSandbox && !args.Background && !args.TTY &&
		len(args.Env) == 0 && len(args.MutationPaths) == 0
}

// BindPowerShellRead consumes the private preflight result before approval
// details can be sent to an approval model, persisted or shown to the user.
func (c *Call) BindPowerShellRead(details map[string]any, auto bool) bool {
	read, _ := details["powerShellRead"].(*powerShellRead)
	delete(details, "powerShellRead")
	if !auto || read == nil || !winsandbox.Enabled() || c.Name != CommandRun || c.CommandSandbox != CommandSandboxEnforce {
		return false
	}
	c.powerShellRead = read
	return true
}

func preparePowerShellRead(args commandRunArgs, roots []string, cwd, executable string, words []string) *powerShellRead {
	if !eligiblePowerShellRead(args) || len(words) == 0 || !filepath.IsAbs(executable) {
		return nil
	}
	read := &powerShellRead{executable: executable, cwd: cwd, source: args.Command}
	switch strings.ToLower(words[0]) {
	case "get-location":
		read.cmdlet = "Get-Location"
	case "get-childitem":
		read.cmdlet = "Get-ChildItem"
	case "get-item":
		read.cmdlet = "Get-Item"
	case "test-path":
		read.cmdlet = "Test-Path"
	case "get-content":
		read.cmdlet = "Get-Content"
	default:
		return nil
	}
	var name, kind, content bool
	for i := 1; i < len(words); i++ {
		word := strings.ToLower(words[i])
		switch {
		case word == "-name" && read.cmdlet == "Get-ChildItem" && !name:
			read.switches += " -Name"
			name = true
		case (word == "-file" || word == "-directory") && read.cmdlet == "Get-ChildItem" && !kind:
			read.switches += " " + word
			kind = true
		case word == "-raw" && read.cmdlet == "Get-Content" && !content:
			read.switches += " -Raw"
			content = true
		case (word == "-totalcount" || word == "-tail") && read.cmdlet == "Get-Content" && !content && i+1 < len(words):
			i++
			n, err := strconv.Atoi(words[i])
			if err != nil || n < 1 || n > 10000 || strconv.Itoa(n) != words[i] {
				return nil
			}
			read.switches += " " + word + " " + strconv.Itoa(n)
			content = true
		case read.path == "" && read.cmdlet != "Get-Location":
			if word == "-literalpath" || word == "-path" {
				i++
				if i == len(words) {
					return nil
				}
			}
			path := words[i]
			if len(path) >= 2 && (path[0] == '\'' || path[0] == '"') && path[len(path)-1] == path[0] {
				path = path[1 : len(path)-1]
			}
			if path == "" || strings.HasPrefix(path, "-") {
				return nil
			}
			read.path = strings.ReplaceAll(path, `\`, "/")
		default:
			return nil
		}
	}
	if !read.validTarget(roots) {
		return nil
	}
	return read
}

// Exclude providers, drive paths, wildcards, ADS, 8.3 aliases and hidden
// entries. Check every path component before descending into it.
var powerShellReadName = regexp.MustCompile(`^[\pL\pN_][\pL\pN_. -]*$`)
var powerShellSensitiveName = regexp.MustCompile(`(?i)secret|credential|password|passwd|token|private|api[._ -]?key|id_(rsa|dsa|ecdsa|ed25519)|^keys?([._ -]|$)|^env([._ -]|$)`)

func (r *powerShellRead) validTarget(roots []string) bool {
	_, cwd, relative, err := resolveProjectPath(roots, r.cwd, true, false)
	if err != nil || cwd != r.cwd {
		return false
	}
	for _, part := range strings.Split(relative, "/") {
		if part != "." && (strings.HasPrefix(part, ".") || powerShellSensitiveName.MatchString(part)) {
			return false
		}
	}
	if r.path == "" {
		return r.cmdlet == "Get-Location" || r.cmdlet == "Get-ChildItem"
	}
	if !filepath.IsLocal(r.path) {
		return false
	}
	target := cwd
	isDir := true
	for _, part := range strings.Split(r.path, "/") {
		if part == "." {
			continue
		}
		if !powerShellReadName.MatchString(part) || strings.TrimRight(part, " .") != part || powerShellSensitiveName.MatchString(part) {
			return false
		}
		target = filepath.Join(target, part)
		var ok bool
		isDir, ok = powerShellReadEntry(target)
		if !ok {
			return false
		}
	}
	if isDir {
		return r.cmdlet != "Get-Content"
	}
	if r.cmdlet == "Get-ChildItem" {
		return false
	}
	switch strings.ToLower(filepath.Ext(target)) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".vue", ".html", ".css", ".py", ".rs", ".c", ".cpp", ".h", ".cs", ".java", ".md":
		return true
	}
	return false
}

func (r *powerShellRead) script() string {
	script := `$env:PSModulePath = [IO.Path]::Combine($PSHOME, 'Modules')
Microsoft.PowerShell.Management\` + r.cmdlet
	if r.path != "" {
		script += " -LiteralPath '" + r.path + "'"
	}
	script += r.switches
	// Table formatting otherwise buffers objects past the wrapper's exit.
	switch r.cmdlet {
	case "Get-Location", "Get-Item", "Get-ChildItem":
		script += ` | Microsoft.PowerShell.Utility\Out-String -Stream`
	}
	return script
}

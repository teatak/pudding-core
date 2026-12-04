package prompt

import (
	"strings"
	"testing"
)

const posixCurlExample = "curl -q -fsSL"

func TestCodeCommandPromptMatchesPlatform(t *testing.T) {
	windows := codeModePromptForOS("windows")
	for _, want := range []string{"PowerShell 7 (x64 or ARM64)", "Ask and Auto require a fresh approval", "No reusable Windows command grants"} {
		if !strings.Contains(windows, want) {
			t.Errorf("Windows prompt missing %q", want)
		}
	}
	for _, wrong := range []string{"{{COMMAND_PLATFORM}}", "Auto trusts code execution within", "Use $TMPDIR", "another `sh -c`", "default sandbox for complex scripts"} {
		if strings.Contains(windows, wrong) {
			t.Errorf("Windows prompt includes %q", wrong)
		}
	}
	if strings.Contains(coreSystemPrompt+"\n"+windows, posixCurlExample) {
		t.Errorf("Windows prompt includes POSIX-only command %q", posixCurlExample)
	}
	for _, goos := range []string{"darwin", "linux"} {
		posix := codeModePromptForOS(goos)
		if !strings.Contains(posix, posixCurlExample) {
			t.Errorf("%s prompt missing %q", goos, posixCurlExample)
		}
		if !strings.Contains(posix, "Auto trusts code execution within") || strings.Contains(posix, "PowerShell 7") || strings.Contains(posix, "{{COMMAND_PLATFORM}}") {
			t.Errorf("%s command instructions changed", goos)
		}
	}
}

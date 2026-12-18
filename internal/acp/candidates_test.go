package acp

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestAutoCompactEnvironment(t *testing.T) {
	const prefix = "AGY_CLI_AUTO_COMPACT_OVERRIDE="
	for _, tc := range []struct{ inherited, override, want string }{
		{"", "", ""}, {"400K", "", "400K"}, {"", "800000", "800000"}, {"400K", "80%", "80%"},
	} {
		cmd := &exec.Cmd{Env: []string{"KEEP=1"}}
		if tc.inherited != "" {
			cmd.Env = append(cmd.Env, prefix+tc.inherited)
		}
		agent := Antigravity
		if tc.override != "" {
			agent.Env = map[string]string{"AGY_CLI_AUTO_COMPACT_OVERRIDE": tc.override}
		}
		agent.applyACPEnvironment(cmd)
		env := cmd.Environ()
		if !slices.Contains(env, "KEEP=1") || !slices.Contains(env, HostedProcessEnv+"=1") {
			t.Fatalf("missing process environment: %v", env)
		}
		var values []string
		for _, entry := range env {
			if value, ok := strings.CutPrefix(entry, prefix); ok {
				values = append(values, value)
			}
		}
		if (tc.want == "" && len(values) != 0) || (tc.want != "" && !slices.Equal(values, []string{tc.want})) {
			t.Fatalf("%+v: got %v", tc, values)
		}
	}
}

func TestAgentEnvironmentIsLocal(t *testing.T) {
	t.Setenv("SAMPLE_ENV", "parent")
	a := QoderCN
	a.Env = map[string]string{"SAMPLE_ENV": "child=a b", "OTHER_ENV": ""}
	cmd := &exec.Cmd{Env: []string{"SAMPLE_ENV=parent"}}
	a.applyACPEnvironment(cmd)
	env := cmd.Environ()
	if !slices.Contains(env, "SAMPLE_ENV=child=a b") || !slices.Contains(env, "OTHER_ENV=") || slices.Contains(env, HostedProcessEnv+"=1") || os.Getenv("SAMPLE_ENV") != "parent" {
		t.Fatal(env)
	}
}

func TestAgentSearchPathAfterInstall(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	old, fresh := filepath.Join(root, "old"), filepath.Join(root, "Agent Tools")
	for _, dir := range []string{old, fresh} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", old)
	sep := string(os.PathListSeparator)
	name := "probe"
	if runtime.GOOS == "windows" {
		name += ".cmd"
	}
	freshExe := filepath.Join(fresh, name)
	if err := os.WriteFile(freshExe, nil, 0700); err != nil {
		t.Fatal(err)
	}
	agent := Agent{Programs: []string{"probe"}}
	if got := agent.Candidates(); len(got) != 0 {
		t.Fatalf("unexpected discovery: %v", got)
	}
	agent = agent.WithSearchPath(strings.Join([]string{"relative", old, fresh}, sep))
	if got := agent.Candidates(); !slices.Equal(got, []string{freshExe}) {
		t.Fatal(got)
	}
	// A launcher can delegate to a second tool on the new PATH. An explicit
	// per-agent environment must still win and never affect the daemon.
	for _, want := range []string{old + sep + fresh, "custom"} {
		if want == "custom" {
			agent.Env = map[string]string{"PATH": want}
		}
		cmd := &exec.Cmd{Env: []string{"PATH=" + old}}
		agent.applyACPEnvironment(cmd)
		if !slices.Contains(cmd.Environ(), "PATH="+want) || os.Getenv("PATH") != old {
			t.Fatal(cmd.Environ())
		}
	}
	oldExe := filepath.Join(old, name)
	if err := os.WriteFile(oldExe, nil, 0700); err != nil {
		t.Fatal(err)
	}
	if got := agent.Candidates(); !slices.Equal(got, []string{oldExe}) {
		t.Fatalf("existing installation changed: %v", got)
	}
	agent.Programs = []string{freshExe}
	if got := agent.Candidates(); !slices.Equal(got, []string{freshExe}) {
		t.Fatalf("explicit command changed: %v", got)
	}
}

func TestWindowsCandidateExecutables(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	appData := filepath.Join(home, "AppData", "Local")
	bundled := filepath.Join(home, ".gemini", "bin", "agy.exe")
	standalone := filepath.Join(appData, "agy", "bin", "agy.exe")
	for _, path := range []string{bundled, standalone} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0700); err != nil {
			t.Fatal(err)
		}
		if path == bundled {
			if got := candidateExecutables("windows", home, appData, ""); !slices.Equal(got, []string{bundled}) {
				t.Fatalf("IDE only, empty PATH: got %v", got)
			}
		}
	}
	if got := candidateExecutables("windows", home, appData, standalone); !slices.Equal(got, []string{standalone, bundled}) {
		t.Fatalf("standalone also on PATH: got %v", got)
	}
}

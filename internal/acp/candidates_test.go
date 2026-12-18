package acp

import (
	"os"
	"os/exec"
	"path/filepath"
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

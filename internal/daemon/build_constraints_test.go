package daemon

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWindowsDaemonNativeDependencies(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for _, arch := range []string{"amd64", "arm64"} {
		cmd := exec.CommandContext(ctx, "go", "list", "-deps", "-tags", "sqlite_fts5", "-f", "{{if and .CgoFiles (not .Standard)}}{{.ImportPath}}{{end}}", "./cmd/puddingd")
		cmd.Dir = filepath.Join("..", "..")
		cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH="+arch, "CGO_ENABLED=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("Windows dependency graph: %v\n%s\n%s", err, out, stderr.String())
		}
		got := strings.Fields(string(out))
		slices.Sort(got)
		want := []string{"github.com/mattn/go-sqlite3", "github.com/teatak/pudding-core/internal/audio/asr/sherpa"}
		if !slices.Equal(got, want) {
			t.Fatalf("unexpected Windows %s native dependencies: %q", arch, got)
		}
	}
}

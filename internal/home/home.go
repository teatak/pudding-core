// Package home 解析数据目录与通道默认值。
// 隔离规则见 docs/technology-decisions.md 第 10 节:dev 一律 ~/.pudding-dev,
// release 一律 ~/.pudding。
package home

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/teatak/pudding-core/internal/buildinfo"
)

// Resolve 按 flag > PUDDING_HOME > 通道默认值的顺序确定 home 目录。
func Resolve(flagValue string) (string, error) {
	if flagValue != "" {
		return filepath.Abs(flagValue)
	}
	if env := os.Getenv("PUDDING_HOME"); env != "" {
		return filepath.Abs(env)
	}
	usr, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("home: resolve user home: %w", err)
	}
	if buildinfo.IsRelease() {
		return filepath.Join(usr, ".pudding"), nil
	}
	return filepath.Join(usr, ".pudding-dev"), nil
}

// Prepare 创建 home 目录结构。
func Prepare(dir string) error {
	for _, d := range []string{dir, filepath.Join(dir, "data"), filepath.Join(dir, "config"), filepath.Join(dir, "logs"), filepath.Join(dir, "plugins"), filepath.Join(dir, "skills"), filepath.Join(dir, "temp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("home: mkdir %s: %w", d, err)
		}
	}
	return migratePluginLayout(dir)
}

// DefaultAddr 返回通道默认监听地址(release 9669 / dev 9679)。
// 每通道**只有一个端口**:CLI 与桌面壳是同一 daemon 的两种宿主
// (同 home 同库,单写者),绝不并存双跑;壳启动时端口被活的
// pudding daemon 占用则 attach(直连 + 读 daemon.token),保证
// loopback origin 稳定(localStorage 按 origin 含端口隔离)。
func DefaultAddr() string {
	if buildinfo.IsRelease() {
		return "127.0.0.1:9669"
	}
	return "127.0.0.1:9679"
}

func DBPath(dir string) string { return filepath.Join(dir, "data", "pudding.db") }

func TokenPath(dir string) string { return filepath.Join(dir, "daemon.token") }

func PluginsPath(dir string) string { return filepath.Join(dir, "plugins") }

func SkillsPath(dir string) string { return filepath.Join(dir, "skills") }

func TempPath(dir string) string { return filepath.Join(dir, "temp") }

// SessionWorkspacePath is the stable default cwd for local CLIs and projectless Code.
// It is distinct from the disposable OS temp directory used by commands.
func SessionWorkspacePath(dir, id string) string {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(id) == "" {
		return ""
	}
	return filepath.Join(dir, "workspaces", safePathComponent(id))
}

func OpenSessionWorkspace(dir, id string) (*os.Root, error) {
	if SessionWorkspacePath(dir, id) == "" {
		return nil, os.ErrNotExist
	}
	return OpenExistingArtifactRoot(dir, "workspaces", safePathComponent(id))
}

func PrepareSessionWorkspace(dir, id string) (string, error) {
	path := SessionWorkspacePath(dir, id)
	if path == "" {
		return "", errors.New("home: workspace requires home and session id")
	}
	root, err := openArtifactRoot(dir, true, "workspaces", safePathComponent(id))
	if err != nil {
		return "", err
	}
	root.Close()
	return path, nil
}

// Keep the Code grant outside the directory the agent can edit. A chat-only
// CLI working directory must not by itself authorize project file APIs.
const workspaceMeta = "workspace-meta"

// WorkspacePreviousPaths maps old absolute roots to their relative locations
// in the session workspace. The keys are for link resolution, never for I/O.
func WorkspacePreviousPaths(dir, id string) (map[string]string, error) {
	meta, err := OpenExistingArtifactRoot(dir, "data", workspaceMeta, safePathComponent(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer meta.Close()
	b, err := meta.ReadFile("paths.json")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths map[string]string
	err = json.Unmarshal(b, &paths)
	return paths, err
}

// TODO(2027-02-18): remove this writer with the one-time migration.
// Existing links still need the reader after that date.
func RecordWorkspaceMove(dir, id, from, prefix string) error {
	paths, err := WorkspacePreviousPaths(dir, id)
	if err != nil {
		return err
	}
	if paths == nil {
		paths = make(map[string]string)
	}
	paths[from] = prefix
	b, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	meta, err := openArtifactRoot(dir, true, "data", workspaceMeta, safePathComponent(id))
	if err != nil {
		return err
	}
	defer meta.Close()
	if err := meta.WriteFile("paths.tmp", b, 0600); err != nil {
		return err
	}
	return meta.Rename("paths.tmp", "paths.json")
}

func PrepareCodeScratch(dir, id string) (string, error) {
	path, err := PrepareSessionWorkspace(dir, id)
	if err != nil {
		return "", err
	}
	grants, err := openArtifactRoot(dir, true, "data", workspaceMeta, safePathComponent(id))
	if err != nil {
		return "", err
	}
	defer grants.Close()
	f, err := grants.OpenFile("code", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		if err := f.Close(); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return "", err
	} else if info, err := grants.Lstat("code"); err != nil || !info.Mode().IsRegular() {
		return "", errors.New("home: invalid Code workspace grant")
	}
	return filepath.EvalSymlinks(path)
}

func ExistingCodeScratch(dir, id string) (string, bool, error) {
	path := SessionWorkspacePath(dir, id)
	if path == "" {
		return "", false, nil
	}
	grants, err := OpenExistingArtifactRoot(dir, "data", workspaceMeta, safePathComponent(id))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer grants.Close()
	info, err := grants.Lstat("code")
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", false, errors.New("home: invalid Code workspace grant")
	}
	root, err := OpenSessionWorkspace(dir, id)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	root.Close()
	resolved, err := filepath.EvalSymlinks(path)
	return resolved, err == nil, err
}

// RemoveSessionWorkspace only targets the private child of this Pudding home.
// Never use a saved cwd here: it could point at a user's project.
func RemoveSessionWorkspace(dir, id string) error {
	if SessionWorkspacePath(dir, id) == "" {
		return nil
	}
	name := safePathComponent(id)
	grants, err := OpenExistingArtifactRoot(dir, "data", workspaceMeta)
	if err == nil {
		err = grants.RemoveAll(name)
		grants.Close()
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	base, err := OpenExistingArtifactRoot(dir, "workspaces")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer base.Close()
	return base.RemoveAll(name)
}

func safePathComponent(value string) string {
	if len(value) <= 128 {
		safe := value != ""
		for _, r := range value {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				continue
			}
			safe = false
			break
		}
		if safe {
			return value
		}
	}
	sum := sha256.Sum256([]byte(value))
	return "session-" + hex.EncodeToString(sum[:16])
}

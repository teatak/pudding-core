// Package codexaccount manages Pudding's own local ChatGPT registrations.
package codexaccount

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/credentialstore"
)

const Provider = "local_agent:codex"
const issuer = "https://auth.openai.com"
const resource = "https://api.openai.com/v1"
const direct = "chatgpt.tokens.use.direct"

type Account struct {
	ID          string `json:"id"`
	Email       string `json:"email,omitempty"`
	SignedIn    bool   `json:"signedIn"`
	PlanEnabled bool   `json:"planEnabled"`
}

type registration struct {
	ID          string `json:"id"`
	Subject     string `json:"subject"`
	Email       string `json:"email,omitempty"`
	Ref         string `json:"ref,omitempty"`
	PlanEnabled bool   `json:"planEnabled"`
}

type snapshot struct {
	Host     string         `json:"host"`
	Active   string         `json:"active,omitempty"`
	Accounts []registration `json:"accounts"`
}

type tokens struct {
	Access   string    `json:"access_token"`
	Refresh  string    `json:"refresh_token"`
	ID       string    `json:"id_token"`
	Scope    string    `json:"scope"`
	Expires  int64     `json:"expires_in"`
	Deadline time.Time `json:"deadline"`
}

type State struct {
	Installed bool      `json:"installed"`
	Active    string    `json:"active"`
	Accounts  []Account `json:"accounts"`
	Pending   bool      `json:"pending"`
	Notice    string    `json:"notice,omitempty"`
}

type Service struct {
	turns            map[*TurnCredential]struct{}
	mu               sync.Mutex
	path             string
	creds            *credentialstore.Store
	client           *http.Client
	issuer, resource string
	installed        func() bool
	pending          *attempt
	notice           string
}

func New(home string, cipher credentialstore.Cipher) *Service {
	if cipher == nil {
		cipher = credentialstore.NewBridge(home)
	}
	return &Service{path: filepath.Join(home, "config", "codex-accounts.json"), creds: credentialstore.NewScoped(home, "codex", cipher), client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, issuer: issuer, resource: resource, installed: cliInstalled}
}

func cliInstalled() bool { return Executable() != "" }

func Executable() string {
	pathExecutable, err := exec.LookPath("codex")
	if err != nil {
		pathExecutable = ""
	}
	home, _ := os.UserHomeDir()
	return resolveExecutable(
		runtime.GOOS,
		home,
		os.Getenv("LOCALAPPDATA"),
		os.Getenv("APPDATA"),
		pathExecutable,
		os.Stat,
	)
}

func resolveExecutable(goos, home, localAppData, appData, pathExecutable string, stat func(string) (os.FileInfo, error)) string {
	if pathExecutable != "" && filepath.IsAbs(pathExecutable) && (goos != "windows" || strings.EqualFold(filepath.Ext(pathExecutable), ".exe")) {
		return pathExecutable
	}
	for _, p := range fallbackExecutables(goos, home, localAppData, appData) {
		f, err := stat(p)
		if err != nil || !f.Mode().IsRegular() {
			continue
		}
		if goos != "windows" && f.Mode().Perm()&0111 == 0 {
			continue
		}
		return p
	}
	return ""
}

func fallbackExecutables(goos, home, localAppData, appData string) []string {
	var paths []string
	switch goos {
	case "windows":
		if localAppData != "" {
			paths = append(paths,
				filepath.Join(localAppData, "Programs", "OpenAI", "Codex", "bin", "codex.exe"),
				filepath.Join(localAppData, "OpenAI", "Codex", "bin", "codex.exe"),
				filepath.Join(localAppData, "OpenAI", "Codex", "codex.exe"),
			)
		}
		if home != "" {
			paths = append(paths,
				filepath.Join(home, ".local", "bin", "codex.exe"),
				filepath.Join(home, ".cargo", "bin", "codex.exe"),
			)
		}
		if appData != "" {
			paths = append(paths, filepath.Join(appData, "npm", "codex.exe"))
		}
	case "darwin":
		if home != "" {
			paths = append(paths, filepath.Join(home, ".local", "bin", "codex"))
		}
		paths = append(paths,
			"/opt/homebrew/bin/codex",
			"/usr/local/bin/codex",
			"/Applications/Codex.app/Contents/Resources/codex",
			"/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex",
		)
	default:
		if home != "" {
			paths = append(paths, filepath.Join(home, ".local", "bin", "codex"))
		}
	}
	return paths
}

func (s *Service) load() (snapshot, error) {
	var d snapshot
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &d)
	}
	return d, err
}

func (s *Service) save(d snapshot) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".codex-accounts-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	if err = credentialstore.SyncDirectory(dir); err != nil {
		return err
	}
	live := map[string]bool{}
	for _, a := range d.Accounts {
		if a.Ref != "" {
			live[a.Ref] = true
		}
	}
	return s.creds.Prune(live)
}

func (d *snapshot) find(id string) *registration {
	for i := range d.Accounts {
		if d.Accounts[i].ID == id {
			return &d.Accounts[i]
		}
	}
	return nil
}

// Active is the default for new choices. Each saved registration remains usable independently.
func (s State) CanUse(id string) bool {
	for _, a := range s.Accounts {
		if a.ID == id && a.SignedIn && a.PlanEnabled {
			return true
		}
	}
	return false
}

func (s *Service) state(d snapshot) State {
	out := State{Installed: s.installed(), Active: d.Active, Pending: s.pending != nil, Notice: s.notice, Accounts: []Account{}}
	for _, a := range d.Accounts {
		out.Accounts = append(out.Accounts, Account{a.ID, a.Email, a.Ref != "", a.PlanEnabled})
	}
	return out
}
func (s *Service) Status() (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, e := s.load()
	return s.state(d), e
}

// Select reuses the saved grant. Running turns keep the account they started with.
func (s *Service) Select(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.installed() {
		return ErrNotInstalled
	}
	if s.pending != nil {
		return ErrLoginPending
	}
	d, err := s.load()
	if err != nil {
		return err
	}
	if _, err := s.credential(ctx, d, d.find(id)); err != nil {
		return err
	}
	if d.Active == id {
		return nil
	}
	d.Active = id
	if err := s.save(d); err != nil {
		return err
	}
	s.notice = ""
	return nil
}

func (s *Service) read(a *registration) (tokens, error) {
	var t tokens
	data, err := s.creds.Read(a.Ref, a.ID)
	if err == nil {
		err = json.Unmarshal(data, &t)
	}
	return t, err
}
func (s *Service) put(d snapshot, a *registration, t tokens) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	ref, err := s.creds.Write(a.ID, raw)
	if err != nil {
		return err
	}
	a.Ref = ref
	a.PlanEnabled = slices.Contains(splitScopes(t.Scope), direct)
	return s.save(d)
}

func (s *Service) Logout(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, e := s.load()
	if e != nil {
		return e
	}
	a := d.find(id)
	if a == nil {
		return ErrSignedOut
	}
	s.stopLocked()
	for turn := range s.turns {
		if turn.accountID == id {
			turn.cancel()
		}
	}
	s.notice = ""
	if a.Ref != "" {
		t, err := s.read(a)
		if err != nil {
			return err
		}
		if t.Refresh != "" && s.revoke(ctx, a.ID, t.Refresh) != nil {
			s.notice = "revocation_unconfirmed"
		}
	}
	a.Ref = ""
	a.PlanEnabled = false
	// Keep the selected registration so the next sign-in reuses its issued client ID.
	return s.save(d)
}

func newHost() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

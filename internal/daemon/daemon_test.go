package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/desktopcamera"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/sqlitestore"
)

func TestElectronCameraLocalCapture(t *testing.T) {
	var data bytes.Buffer
	if err := jpeg.Encode(&data, image.NewGray(image.Rect(0, 0, 4, 3)), nil); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/desktop/camera" || r.Header.Get("Authorization") != "Bearer local" {
			t.Errorf("unexpected camera request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch requests.Add(1) {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{"jpeg": data.Bytes()})
		case 2:
			fmt.Fprint(w, `{"error":"camera_permission_denied"}`)
		default:
			fmt.Fprint(w, `{"jpeg":"AQI="}`)
		}
	}))
	defer server.Close()
	bridge, err := browser.NewElectronBridgeService(browser.ElectronBridgeConfig{URL: server.URL, Token: "local"})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	camera := electronCamera{bridge}
	if _, err := camera.CapturePhoto(t.Context()); desktopcamera.Code(err) != desktopcamera.CodePermissionDenied || requests.Load() != 0 {
		t.Fatalf("non-desktop capture reached camera or was not rejected: %v", err)
	}
	ctx := engine.WithRequestSource(t.Context(), "desktop")
	got, err := camera.CapturePhoto(ctx)
	if err != nil || got.MIME != "image/jpeg" || !strings.HasSuffix(got.Name, ".jpg") || !bytes.Equal(got.Data, data.Bytes()) {
		t.Fatalf("photo mismatch: %v", err)
	}
	for _, want := range []string{desktopcamera.CodePermissionDenied, desktopcamera.CodeFailed} {
		if got, err := camera.CapturePhoto(ctx); got != nil || desktopcamera.Code(err) != want {
			t.Fatalf("expected %s, got %v", want, err)
		}
	}
}

func TestShutdownClosesIncompleteHTTPRequest(t *testing.T) {
	d, err := Start(Options{Home: t.TempDir(), Addr: "127.0.0.1:0", Mock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Shutdown(context.Background())
	conn, err := net.DialTimeout("tcp", d.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// A cancelled request context alone cannot interrupt a pending body read.
	_, err = fmt.Fprintf(conn, "POST /sessions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 128\r\nExpect: 100-continue\r\n\r\n", d.Addr(), d.Token())
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != http.StatusContinue {
		t.Fatalf("pending body read: %v, %v", resp, err)
	}
	resp.Body.Close()
	started := time.Now()
	if err := d.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed >= 2*time.Second {
		t.Fatalf("incomplete request delayed shutdown by %s", elapsed)
	}
	if _, err := reader.ReadByte(); err == nil || os.IsTimeout(err) {
		t.Fatalf("HTTP connection not closed: %v", err)
	}
}

// The provider does not observe cancellation until its initial request returns.
type slowProvider struct {
	started  chan struct{}
	returned chan struct{}
}

func (*slowProvider) Name() string { return "slow" }
func (p *slowProvider) Stream(ctx context.Context, _ provider.Request) (<-chan provider.Chunk, error) {
	close(p.started)
	<-p.returned
	return nil, ctx.Err()
}

func TestShutdownDeadlineKeepsSQLiteUntilTurnFinishes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	cfg := config.NewManager(dir)
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	p := &slowProvider{started: make(chan struct{}), returned: make(chan struct{})}
	if err := cfg.PutProviderProfile(ctx, &store.ProviderProfile{ID: p.Name(), Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "model"}}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "pudding.db")
	db, err := sqlitestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{store: db, server: &http.Server{}, stopSSE: func() {},
		engine: engine.New(db, event.NewHub(), registry.Static(p), cfg)}
	release := sync.OnceFunc(func() { close(p.returned) })
	defer func() { release(); d.Shutdown(context.Background()) }()
	if err := db.CreateSession(ctx, &store.Session{ID: "s", Provider: p.Name(), Model: "model"}); err != nil {
		t.Fatal(err)
	}
	res, err := d.engine.Submit(ctx, engine.SubmitInput{SessionID: "s", ClientMessageID: "first", Text: "start"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.started:
	case <-time.After(3 * time.Second):
		turn, err := db.GetConversationTurn(ctx, "s", res.TurnID)
		t.Fatalf("provider did not start: %+v, %v", turn, err)
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- d.Shutdown(short) }()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown with blocked provider: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown ignored caller deadline")
	}
	if _, err := db.RunningTurn(ctx, "s"); err != nil {
		t.Fatalf("SQLite closed before the turn finished: %v", err)
	}
	release()
	if err := d.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetSession(ctx, "s"); err == nil {
		t.Fatal("SQLite still open after shutdown")
	}
	reopened, err := sqlitestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	turn, err := reopened.GetConversationTurn(ctx, "s", res.TurnID)
	if err != nil || turn.Status != store.TurnCancelled {
		t.Fatalf("interrupted turn after reopening SQLite: %+v, %v", turn, err)
	}
}

func TestStartClaimsPortBeforeOpeningRuntimeState(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	dir := t.TempDir()
	tmp := filepath.Join(dir, "runtime", "command-sandbox", strings.Repeat("a", 64), "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(Options{Home: dir, Addr: listener.Addr().String()}); err == nil {
		t.Fatal("expected occupied port error")
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("failed startup touched sandbox: %v", err)
	}
	for _, path := range []string{home.DBPath(dir), home.TokenPath(dir)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("runtime state created before port claim: path=%s err=%v", path, err)
		}
	}
}

func TestStartCleansLegacyCommandTempOnce(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "runtime", "command-sandbox", strings.Repeat("a", 64), "tmp")
	cutoff := time.Date(2027, 2, 12, 16, 0, 0, 0, time.UTC)
	for attempt := range 2 {
		if err := os.MkdirAll(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		d, err := Start(Options{Home: dir, Addr: "127.0.0.1:0", Mock: true})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err = d.Shutdown(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		_, err = os.Stat(tmp)
		if runtime.GOOS == "darwin" && attempt == 0 && time.Now().Before(cutoff) {
			if !os.IsNotExist(err) {
				t.Fatalf("first startup retained legacy tmp: %v", err)
			}
		} else if err != nil {
			t.Fatalf("unexpected cleanup on startup %d: %v", attempt+1, err)
		}
	}
}

func TestStartMigratesSessionWorkspaceOnce(t *testing.T) {
	dir := t.TempDir()
	if err := home.Prepare(dir); err != nil {
		t.Fatal(err)
	}
	st, err := sqlitestore.OpenWithHome(home.DBPath(dir), dir)
	if err != nil {
		t.Fatal(err)
	}
	const id = "sess_agent"
	if err := st.CreateSession(t.Context(), &store.Session{ID: id, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "local-agents", "workspaces", id, ".qoder")
	cutoff := time.Date(2027, 2, 17, 16, 0, 0, 0, time.UTC)
	for attempt := range 2 {
		if err := os.MkdirAll(old, 0700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(old, "settings.local.json")
		if err := os.WriteFile(file, []byte("grant"), 0600); err != nil {
			t.Fatal(err)
		}
		d, err := Start(Options{Home: dir, Addr: "127.0.0.1:0", Mock: true})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err = d.Shutdown(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 0 && time.Now().Before(cutoff) {
			if _, err := os.Lstat(file); !os.IsNotExist(err) {
				t.Fatalf("legacy folder not moved: %v", err)
			}
			file = filepath.Join(home.SessionWorkspacePath(dir, id), ".qoder", "settings.local.json")
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != "grant" {
			t.Fatalf("unexpected contents after startup %d: %q, %v", attempt+1, b, err)
		}
	}
}

func TestStartRejectsNonLoopbackBeforeOpeningDatabase(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "[::]:0", ":0", "192.0.2.1:0"} {
		t.Run(addr, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := Start(Options{Home: dir, Addr: addr}); err == nil {
				t.Fatal("accepted a non-loopback listener")
			}
			if _, err := os.Stat(home.DBPath(dir)); !os.IsNotExist(err) {
				t.Fatalf("database opened before address validation: %v", err)
			}
		})
	}
}

func TestLoadOrCreateTokenIsAtomicAcrossConcurrentStarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.token")
	const workers = 32
	start := make(chan struct{})
	results := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			token, err := loadOrCreateToken(path)
			if err != nil {
				errs <- err
				return
			}
			results <- token
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var want string
	for token := range results {
		if want == "" {
			want = token
		}
		if token != want {
			t.Fatalf("concurrent token mismatch: got %q, want %q", token, want)
		}
	}
	if len(want) != 48 {
		t.Fatalf("token length = %d, want 48", len(want))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("persisted token = %q, want %q", data, want)
	}
}

func TestLoadOrCreateTokenTrimsPersistedToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.token")
	if err := os.WriteFile(path, []byte("existing-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := loadOrCreateToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if token != "existing-token" {
		t.Fatalf("token = %q, want existing-token", token)
	}
}

func TestLoadOrCreateTokenRecoversStaleEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.token")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-3 * time.Second)
	if err := os.Chtimes(path, stale, stale); err != nil {
		t.Fatal(err)
	}
	token, err := loadOrCreateToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 48 {
		t.Fatalf("token length = %d, want 48", len(token))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != token {
		t.Fatalf("persisted token = %q, want %q", data, token)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "daemon.token" {
		t.Fatalf("token candidate leaked: %+v", entries)
	}
}

func TestLoadOrCreateTokenRecoversStaleEmptyFileConcurrently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.token")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-3 * time.Second)
	if err := os.Chtimes(path, stale, stale); err != nil {
		t.Fatal(err)
	}

	const workers = 16
	start := make(chan struct{})
	results := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			token, err := loadOrCreateToken(path)
			if err != nil {
				errs <- err
				return
			}
			results <- token
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var want string
	for token := range results {
		if want == "" {
			want = token
		}
		if token != want {
			t.Fatalf("concurrent stale-token recovery mismatch: got %q, want %q", token, want)
		}
	}
}

func TestLoadOrCreateTokenRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside-token")
	if err := os.WriteFile(outside, []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "daemon.token")
	if err := os.Symlink(outside, path); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := loadOrCreateToken(path); err == nil {
		t.Fatal("symlinked daemon token should be rejected")
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "outside-secret" {
		t.Fatalf("outside token changed: %q %v", data, err)
	}
}

func TestLoadOrCreateTokenTightensPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose POSIX permission bits consistently")
	}
	path := filepath.Join(t.TempDir(), "daemon.token")
	if err := os.WriteFile(path, []byte("existing-token"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateToken(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestBrowserServiceRequiresDesktopBridge(t *testing.T) {
	for _, tc := range []struct {
		name, url, token       string
		wantError, wantService bool
	}{
		{name: "absent"},
		{name: "url only", url: "http://127.0.0.1:12345", wantError: true},
		{name: "token only", token: "test", wantError: true},
		{name: "configured", url: "http://127.0.0.1:12345", token: "test", wantService: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PUDDING_ELECTRON_BROWSER_BRIDGE_URL", tc.url)
			t.Setenv("PUDDING_ELECTRON_BROWSER_BRIDGE_TOKEN", tc.token)
			service, err := newBrowserService(nil)
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v", err)
			}
			if (service != nil) != tc.wantService {
				t.Fatalf("service = %T", service)
			}
			if service != nil {
				t.Cleanup(func() { _ = service.Close() })
			}
		})
	}
}

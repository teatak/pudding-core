// Package daemon 封装 puddingd 的启动/关闭逻辑,供 CLI 和 Electron shell
// 启动的 daemon 二进制复用。
package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/api"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/buildinfo"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/computer"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/desktopcamera"
	"github.com/teatak/pudding-core/internal/desktopscreen"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/lsp"
	appsvc "github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/pluginexec"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	skillsvc "github.com/teatak/pudding-core/internal/skill"
	"github.com/teatak/pudding-core/internal/store/sqlitestore"
	"github.com/teatak/pudding-core/internal/tool"
)

type Options struct {
	Home             string // 空 = 通道默认目录
	Addr             string // 空 = 通道默认地址
	Mock             bool
	UIDir            string                 // Optional external client bundle; empty means API-only.
	CredentialCipher credentialstore.Cipher // An embedded host can supply its native credential backend.
}

type Daemon struct {
	store     *sqlitestore.Store
	engine    *engine.Engine
	server    *http.Server
	listener  net.Listener
	localAddr string
	token     string
	homeDir   string
	voice     *voice.Service
	browser   browser.Service
	lsp       *lsp.Manager
	stopSSE   context.CancelFunc
	serveErr  chan error

	background   sync.WaitGroup
	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownErr  error
}

// Start 完成启动并开始 serve;返回时端口已监听、恢复已完成。
func Start(opts Options) (*Daemon, error) {
	dir, err := home.Resolve(opts.Home)
	if err != nil {
		return nil, err
	}
	if err := home.Prepare(dir); err != nil {
		return nil, err
	}
	addr := opts.Addr
	if addr == "" {
		addr = home.DefaultAddr()
	}
	listenAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil || listenAddr == nil || !listenAddr.IP.IsLoopback() {
		return nil, fmt.Errorf("daemon address must resolve to loopback: %s", addr)
	}
	ui, err := api.UIHandler(opts.UIDir)
	if err != nil {
		return nil, err
	}
	ln, err := net.ListenTCP("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	listenerOwned := false
	defer func() {
		if !listenerOwned {
			_ = ln.Close()
		}
	}()
	localAddr := ln.Addr().String()
	environmentCtx, cancelEnvironment := context.WithTimeout(context.Background(), 5*time.Second)
	environment, environmentErr := tool.CaptureCommandEnvironment(environmentCtx)
	cancelEnvironment()
	if environmentErr != nil {
		slog.Warn("daemon: user development environment unavailable; using process environment", "err", environmentErr)
	} else if environment.Supported {
		slog.Info("daemon: user development environment captured", "shell", environment.Shell, "variables", environment.VariableCount)
	}

	token, err := loadOrCreateToken(home.TokenPath(dir))
	if err != nil {
		return nil, err
	}

	st, err := sqlitestore.OpenWithHome(home.DBPath(dir), dir)
	if err != nil {
		return nil, err
	}
	if err := st.MigrateSessionWorkspaces(dir, time.Now()); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("migrate session workspaces: %w", err)
	}
	cfg := config.NewManager(dir)
	if opts.CredentialCipher != nil {
		cfg.WithCredentialCipher(opts.CredentialCipher)
	}
	if err := cfg.Prepare(); err != nil {
		_ = st.Close()
		return nil, err
	}
	if err := cfg.PrepareAgents(context.Background(), st.HasAgentUsage); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("initialize agent profiles: %w", err)
	}
	audioCfg, err := cfg.Audio(context.Background())
	if err != nil {
		slog.Warn("daemon: audio config unavailable, using defaults", "err", err)
		audioCfg = config.DefaultAudioConfig()
	}
	audioCfg = audioCfg.WithDefaults()

	var resolver engine.Resolver
	providerLabel := "registry"
	if opts.Mock {
		resolver = registry.Static(mock.New())
		providerLabel = "mock"
	} else {
		resolver = registry.New(cfg)
	}
	hub := event.NewHub()
	plugins := appsvc.NewService(dir, cfg).WithSessionConnections(st)
	skills := skillsvc.NewService(dir)
	browserService, err := newBrowserService(st)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	computerController, err := newComputerController()
	if err != nil {
		if browserService != nil {
			_ = browserService.Close()
		}
		_ = st.Close()
		return nil, err
	}
	browserMCP := tool.NewBrowserMCPRunner(dir)
	plugins.WithRuntimeSource(browserMCP)
	pluginMCP := tool.NewPluginMCPRunner(plugins)
	camera := desktopcamera.New()
	if bridge, ok := browserService.(*browser.ElectronBridgeService); runtime.GOOS == "windows" && ok {
		camera = electronCamera{bridge}
	}
	screen := desktopscreen.New()
	languageServers := lsp.NewManager()
	backgroundProcessEvents := func(processEvent tool.BackgroundProcessEvent) {
		kind := event.ProcessFinished
		switch processEvent.Phase {
		case tool.BackgroundProcessStarted:
			kind = event.ProcessStarted
		case tool.BackgroundProcessStopped:
			kind = event.ProcessStopped
		case tool.BackgroundProcessRemoved:
			kind = event.ProcessRemoved
		}
		payload, err := json.Marshal(processEvent.Process)
		if err != nil {
			slog.Warn("daemon: encode background process event", "err", err)
			return
		}
		hub.Publish(event.Event{
			SessionID: processEvent.SessionID,
			Kind:      kind,
			TurnID:    processEvent.Process.TurnID,
			CallID:    processEvent.Process.CallID,
			Payload:   payload,
		})
	}
	pluginHTTP := pluginexec.New(nil)
	builtins := tool.NewBuiltinRunner(tool.WithPluginExecutor(pluginHTTP), tool.WithWebConfig(cfg), tool.WithPluginEndpoints(plugins), tool.WithPluginAuthoring(plugins), tool.WithSkills(skills), tool.WithHistorySearch(st), tool.WithBrowserState(st), tool.WithStudioItems(st), tool.WithHomeDir(dir), tool.WithCommandSandbox(dir), tool.WithBrowser(browserService), tool.WithComputer(computerController), tool.WithLanguageService(languageServers), tool.WithCamera(camera), tool.WithDesktopScreen(screen), tool.WithBackgroundProcessEvents(backgroundProcessEvents))
	plugins.WithBuiltinToolAvailability(builtins.ToolAvailable)
	tools := tool.NewMultiRunner(
		builtins,
		browserMCP,
		pluginMCP,
	)
	codexAccounts := codexaccount.New(dir, opts.CredentialCipher)
	eng := engine.New(st, hub, resolver, cfg, engine.WithCodexAccounts(codexAccounts), engine.WithPromptSource(prompt.NewLoaderWithPlugins(dir, plugins, cfg)), engine.WithAttachmentHome(dir), engine.WithTools(tools), engine.WithPlugins(plugins), engine.WithSkills(skills))
	eng.SetLocalHostEndpoint("http://" + ln.Addr().String() + "/local-agent-mcp")
	voiceService, audioRuntime := newVoiceRuntime(dir, cfg, audioCfg, eng, hub)
	if err := eng.Recover(context.Background()); err != nil {
		_ = languageServers.Close(context.Background())
		_ = st.Close()
		return nil, fmt.Errorf("recover interrupted turns: %w", err)
	}

	// request ctx 派生自此:Shutdown 时 SSE 长连接立即退出,不拖优雅关闭
	sseCtx, stopSSE := context.WithCancel(context.Background())
	apiServer := api.New(eng, st, cfg, hub).WithPluginExecutor(pluginHTTP).WithHome(dir).WithPlugins(plugins).WithSkills(skills).WithBrowserMCP(browserMCP).WithAudioRuntime(audioRuntime).WithBrowser(browserService).WithCamera(camera)

	apiServer.WithCodexAccounts(codexAccounts)
	context.AfterFunc(sseCtx, codexAccounts.Cancel)
	builtins.SetBrowserLifecycle(apiServer)
	// An absent concrete service must not become a non-nil controller interface.
	if voiceService != nil {
		apiServer.WithVoice(voiceService)
	}
	server := &http.Server{
		Handler: apiServer.Handler(
			token,
			ui,
		),
		BaseContext: func(net.Listener) context.Context { return sseCtx },
	}

	d := &Daemon{
		store:     st,
		engine:    eng,
		server:    server,
		listener:  ln,
		localAddr: localAddr,
		token:     token,
		homeDir:   dir,
		voice:     voiceService,
		browser:   browserService,
		lsp:       languageServers,
		stopSSE:   stopSSE,
		serveErr:  make(chan error, 1),
	}
	// Server.Close drops the sockets but does not join their handlers. A
	// handler can still be finishing a database write after the HTTP grace.
	server.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			d.background.Add(1)
		case http.StateClosed, http.StateHijacked:
			d.background.Done()
		}
	}
	listenerOwned = true
	eng.StartScheduledTasks()
	eng.StartAgyCleanup()
	d.background.Go(func() { apiServer.RunArchiveJanitor(sseCtx) })
	go func() { d.serveErr <- server.Serve(ln) }()
	// Only macOS used per-project sandbox tmp directories. Wait until this
	// daemon owns the port, and keep bulk filesystem cleanup off the ready path.
	if runtime.GOOS == "darwin" {
		d.background.Go(func() {
			if err := home.CleanupLegacyCommandTemp(dir, time.Now()); err != nil {
				slog.Warn("daemon: legacy sandbox temp cleanup incomplete, eligible for retry before expiry", "err", err)
			}
		})
	}

	slog.Info("puddingd starting",
		"channel", buildinfo.Channel(),
		"home", dir,
		"addr", d.Addr(),
		"listen", ln.Addr().String(),
		"provider", providerLabel,
		"store", "sqlite")
	slog.Info("puddingd ready", "api", fmt.Sprintf("http://%s/", d.Addr()))
	return d, nil
}

func newBrowserService(projectFiles browser.ProjectFileScope) (browser.Service, error) {
	fileURLs := browser.ProjectFileURLAuthorizer(projectFiles)
	bridgeURL := strings.TrimSpace(os.Getenv("PUDDING_ELECTRON_BROWSER_BRIDGE_URL"))
	bridgeToken := strings.TrimSpace(os.Getenv("PUDDING_ELECTRON_BROWSER_BRIDGE_TOKEN"))
	if bridgeURL != "" || bridgeToken != "" {
		service, err := browser.NewElectronBridgeService(browser.ElectronBridgeConfig{
			URL:               bridgeURL,
			Token:             bridgeToken,
			FileURLAuthorizer: fileURLs,
		})
		if err != nil {
			return nil, err
		}
		slog.Info("browser service", "kind", "electron-bridge")
		return service, nil
	}
	slog.Info("browser service", "kind", "unavailable")
	return nil, nil
}

func newComputerController() (computer.Controller, error) {
	bridgeURL := strings.TrimSpace(os.Getenv("PUDDING_ELECTRON_COMPUTER_BRIDGE_URL"))
	bridgeToken := strings.TrimSpace(os.Getenv("PUDDING_ELECTRON_COMPUTER_BRIDGE_TOKEN"))
	if bridgeURL == "" && bridgeToken == "" {
		slog.Info("Computer Use service", "kind", "unavailable")
		return nil, nil
	}
	service, err := computer.NewElectronBridgeService(computer.ElectronBridgeConfig{URL: bridgeURL, Token: bridgeToken})
	if err != nil {
		return nil, err
	}
	slog.Info("Computer Use service", "kind", "electron-bridge")
	return computer.NewManager(service), nil
}

func (d *Daemon) Addr() string { return d.localAddr }

func (d *Daemon) Token() string { return d.token }

func (d *Daemon) Home() string { return d.homeDir }

// ServeErr 在 serve 异常退出时收到错误(正常 Shutdown 收到 http.ErrServerClosed)。
func (d *Daemon) ServeErr() <-chan error { return d.serveErr }

const (
	shutdownTimeout = 5 * time.Second
	httpGrace       = 1250 * time.Millisecond
	lspGrace        = 1250 * time.Millisecond
)

// Shutdown bounds the caller's wait. If a task ignores cancellation, the
// same cleanup continues to own SQLite until the last writer has returned.
func (d *Daemon) Shutdown(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()
	d.shutdownOnce.Do(func() {
		d.stopSSE()
		d.shutdownDone = make(chan struct{})
		go func() {
			d.shutdownErr = d.shutdown(ctx)
			close(d.shutdownDone)
		}()
	})
	select {
	case <-d.shutdownDone:
		return d.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *Daemon) shutdown(ctx context.Context) error {
	var wg sync.WaitGroup
	var serverErr, voiceErr, browserErr, lspErr error
	wg.Go(d.engine.Stop)
	wg.Go(func() { serverErr = d.shutdownHTTP(ctx) })
	if d.voice != nil {
		wg.Go(func() { voiceErr = d.voice.Close() })
	}
	if d.browser != nil {
		wg.Go(func() { browserErr = d.browser.Close() })
	}
	if d.lsp != nil {
		wg.Go(func() {
			lspCtx, cancel := context.WithTimeout(ctx, lspGrace)
			defer cancel()
			lspErr = d.lsp.Close(lspCtx)
			d.lsp.Wait()
		})
	}
	wg.Wait()
	d.background.Wait()
	d.engine.Wait()
	return errors.Join(serverErr, voiceErr, browserErr, lspErr, d.store.Close())
}

func (d *Daemon) shutdownHTTP(ctx context.Context) error {
	httpCtx, cancel := context.WithTimeout(ctx, httpGrace)
	defer cancel()
	err := d.server.Shutdown(httpCtx)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		slog.Warn("daemon: HTTP shutdown timeout, closing active connections")
		err = nil
	}
	return errors.Join(err, d.server.Close())
}

// loadOrCreateToken 读取或生成 daemon token(0600);
// 所有 API 请求都必须带它(docs/technology-decisions.md 第 9 节)。
var tokenFileMu sync.Mutex

func loadOrCreateToken(path string) (string, error) {
	tokenFileMu.Lock()
	defer tokenFileMu.Unlock()

	const maxTokenFileBytes = 4 << 10
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, info, err := readTokenFile(path, maxTokenFileBytes)
		if err == nil {
			if token := strings.TrimSpace(string(b)); token != "" {
				return token, nil
			}
			if time.Since(info.ModTime()) >= 2*time.Second {
				if removeErr := removeTokenFileIfSame(path, info); removeErr != nil {
					return "", fmt.Errorf("remove stale token: %w", removeErr)
				}
				continue
			}
			if time.Now().After(deadline) {
				return "", errors.New("daemon token remained empty during startup")
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if errors.Is(err, errTokenFileChanged) {
			if time.Now().After(deadline) {
				return "", errors.New("daemon token kept changing during startup")
			}
			time.Sleep(time.Millisecond)
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("read token: %w", err)
		}

		candidate, token, err := createTokenCandidate(filepath.Dir(path))
		if err != nil {
			return "", err
		}
		if err := os.Link(candidate, path); errors.Is(err, os.ErrExist) {
			_ = os.Remove(candidate)
			continue
		} else if err != nil {
			_ = os.Remove(candidate)
			return "", fmt.Errorf("publish token: %w", err)
		}
		_ = os.Remove(candidate)
		return token, nil
	}
}

var errTokenFileChanged = errors.New("daemon token changed while opening")

func readTokenFile(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular() {
		return nil, nil, errors.New("daemon token must be a regular file, not a symlink")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	openInfo, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !openInfo.Mode().IsRegular() {
		return nil, nil, errors.New("daemon token must be a regular file")
	}
	if !os.SameFile(pathInfo, openInfo) {
		return nil, nil, errTokenFileChanged
	}
	if err := f.Chmod(0o600); err != nil {
		return nil, nil, fmt.Errorf("secure token permissions: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, errors.New("daemon token file is too large")
	}
	return data, openInfo, nil
}

func removeTokenFileIfSame(path string, expected os.FileInfo) error {
	current, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Mode()&os.ModeSymlink != 0 || !os.SameFile(current, expected) {
		return nil
	}
	return os.Remove(path)
}

func createTokenCandidate(dir string) (string, string, error) {
	random := make([]byte, 24)
	if _, err := rand.Read(random); err != nil {
		return "", "", err
	}
	token := hex.EncodeToString(random)
	f, err := os.CreateTemp(dir, ".daemon-token-")
	if err != nil {
		return "", "", fmt.Errorf("create token candidate: %w", err)
	}
	path := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(path)
		}
	}()
	if _, err := f.WriteString(token); err != nil {
		return "", "", fmt.Errorf("write token: %w", err)
	}
	if err := f.Sync(); err != nil {
		return "", "", fmt.Errorf("sync token: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", "", fmt.Errorf("close token: %w", err)
	}
	committed = true
	return path, token, nil
}

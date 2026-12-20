package browser

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ElectronBridgeConfig struct {
	URL               string
	Token             string
	HTTPClient        *http.Client
	FileURLAuthorizer FileURLAuthorizer
}

type ElectronBridgeService struct {
	endpoint string
	token    string
	client   *http.Client
	fileURLs FileURLAuthorizer
}

type electronBridgeRequest struct {
	OpenID    string `json:"openID,omitempty"`
	SessionID string `json:"sessionID"`
	TabID     string `json:"tabID,omitempty"`
	URL       string `json:"url,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
	FileRoot  string `json:"fileRoot,omitempty"`
	Activate  *bool  `json:"activate,omitempty"`
}

type electronBridgeObserveRequest struct {
	ObserveOptions
	SessionID string `json:"sessionID"`
	TabID     string `json:"tabID,omitempty"`
}

type electronBridgeScreenshotRequest struct {
	ScreenshotOptions
	SessionID string `json:"sessionID"`
	TabID     string `json:"tabID,omitempty"`
}

type electronBridgeClickRequest struct {
	FrameID       string   `json:"frameID,omitempty"`
	WindowID      string   `json:"windowID,omitempty"`
	ObservationID string   `json:"observationID,omitempty"`
	SessionID     string   `json:"sessionID"`
	TabID         string   `json:"tabID,omitempty"`
	Selector      string   `json:"selector,omitempty"`
	X             *float64 `json:"x,omitempty"`
	Y             *float64 `json:"y,omitempty"`
	Method        string   `json:"method,omitempty"`
	Button        string   `json:"button,omitempty"`
	ClickCount    *int     `json:"clickCount,omitempty"`
	Modifiers     []string `json:"modifiers,omitempty"`
}

type electronBridgeTypeRequest struct {
	FrameID   string `json:"frameID,omitempty"`
	WindowID  string `json:"windowID,omitempty"`
	Commit    bool   `json:"commit,omitempty"`
	SessionID string `json:"sessionID"`
	TabID     string `json:"tabID,omitempty"`
	Selector  string `json:"selector,omitempty"`
	Text      string `json:"text"`
	Clear     bool   `json:"clear,omitempty"`
}

type electronBridgeScrollRequest struct {
	ScrollInput
	SessionID string `json:"sessionID"`
}

type electronBridgeTabsResponse struct {
	Tabs        []electronBridgeSnapshot `json:"tabs"`
	ProcessMode string                   `json:"processMode,omitempty"`
}

type electronBridgeRevokeFileAccessResponse struct {
	ClosedTabIDs []string `json:"closedTabIDs"`
}

type electronBridgeSnapshot struct {
	SessionID    string `json:"sessionID"`
	TabID        string `json:"tabID"`
	Status       string `json:"status"`
	URL          string `json:"url"`
	Title        string `json:"title"`
	FaviconURL   string `json:"faviconURL"`
	CanGoBack    bool   `json:"canGoBack"`
	CanGoForward bool   `json:"canGoForward"`
	RuntimeID    string `json:"runtimeID"`
	Version      int64  `json:"version"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
}

type electronBridgeError struct {
	Error        string   `json:"error"`
	Code         string   `json:"code"`
	Retryable    bool     `json:"retryable"`
	ClosedTabIDs []string `json:"closedTabIDs"`
}

type bridgeOperationError struct {
	code         string
	message      string
	retryable    bool
	cause        error
	closedTabIDs []string
}

func (e *bridgeOperationError) Error() string { return e.message }
func (e *bridgeOperationError) Unwrap() error { return e.cause }

// ClosedTabIDs reports the part of a batch close that completed before a veto.
func ClosedTabIDs(err error) []string {
	var operationErr *bridgeOperationError
	if errors.As(err, &operationErr) {
		return operationErr.closedTabIDs
	}
	return nil
}

// ErrorCode returns a stable browser operation error code when the active
// browser implementation provides one.
func ErrorCode(err error) string {
	if errors.Is(err, ErrFileURLNotAllowed) {
		return "file_url_not_allowed"
	}
	if errors.Is(err, ErrTabLimit) {
		return "browser_tab_limit_reached"
	}
	var operationErr *bridgeOperationError
	if errors.As(err, &operationErr) {
		return operationErr.code
	}
	return ""
}

// ErrorRetryable reports whether a failed operation is safe for the caller to
// retry explicitly. The browser service never retries write operations itself.
func ErrorRetryable(err error) bool {
	var operationErr *bridgeOperationError
	return errors.As(err, &operationErr) && operationErr.retryable
}

type electronBridgeObserveResponse struct {
	Include           string                 `json:"include,omitempty"`
	Table             *ObservedTable         `json:"table,omitempty"`
	Query             string                 `json:"query,omitempty"`
	LinkFilter        string                 `json:"linkFilter,omitempty"`
	MainOnly          bool                   `json:"mainOnly,omitempty"`
	WholeBlock        bool                   `json:"wholeBlock,omitempty"`
	FrameID           string                 `json:"frameID,omitempty"`
	WindowID          string                 `json:"windowID,omitempty"`
	Frames            []FrameInfo            `json:"frames"`
	Windows           []WindowInfo           `json:"windows"`
	ObservationID     string                 `json:"observationID"`
	CoordinateSpace   string                 `json:"coordinateSpace"`
	Tab               electronBridgeSnapshot `json:"tab"`
	Title             string                 `json:"title"`
	URL               string                 `json:"url"`
	ReadyState        string                 `json:"readyState"`
	Viewport          Viewport               `json:"viewport"`
	Text              string                 `json:"text"`
	TextChars         int                    `json:"textChars"`
	TextMode          string                 `json:"textMode"`
	TextOffset        int                    `json:"textOffset"`
	NextTextOffset    *int                   `json:"nextTextOffset"`
	Truncated         bool                   `json:"truncated"`
	Elements          []ObservedElement      `json:"elements"`
	ControlTree       []ControlTreeNode      `json:"controlTree,omitempty"`
	TotalElements     int                    `json:"totalElements"`
	NextOffset        *int                   `json:"nextOffset"`
	UnavailableFrames []string               `json:"unavailableFrames,omitempty"`
	ScrollContainers  []ScrollContainer      `json:"scrollContainers"`
}

type electronBridgeScreenshotResponse struct {
	WindowID          string                 `json:"windowID,omitempty"`
	ObservationID     string                 `json:"observationID"`
	Tab               electronBridgeSnapshot `json:"tab"`
	MIME              string                 `json:"mime"`
	DataBase64        string                 `json:"dataBase64"`
	Size              int64                  `json:"size"`
	Width             int                    `json:"width,omitempty"`
	Height            int                    `json:"height,omitempty"`
	ViewportWidth     int                    `json:"viewportWidth,omitempty"`
	ViewportHeight    int                    `json:"viewportHeight,omitempty"`
	DeviceScaleFactor float64                `json:"deviceScaleFactor,omitempty"`
	CaptureBounds     Bounds                 `json:"captureBounds"`
	CapturedAt        time.Time              `json:"capturedAt"`
}

type electronBridgeActionResponse struct {
	Tab    electronBridgeSnapshot `json:"tab"`
	Action string                 `json:"action"`
	Result map[string]any         `json:"result"`
}

func NewElectronBridgeService(cfg ElectronBridgeConfig) (*ElectronBridgeService, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	token := strings.TrimSpace(cfg.Token)
	if endpoint == "" || token == "" {
		return nil, errors.New("electron browser bridge url and token are required")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		return nil, errors.New("invalid electron browser bridge url")
	}
	client := cfg.HTTPClient
	if client == nil {
		// A first open can spend up to 10s waiting for the renderer webview and
		// another 15s waiting for the main-frame CDP navigation commit.
		client = &http.Client{Timeout: 35 * time.Second}
	}
	return &ElectronBridgeService{
		endpoint: endpoint,
		token:    token,
		client:   client,
		fileURLs: cfg.FileURLAuthorizer,
	}, nil
}

func (s *ElectronBridgeService) ProcessMode(context.Context, string) string {
	return "webview"
}

func (s *ElectronBridgeService) SupportsMetadataRecovery() bool {
	return true
}

func (s *ElectronBridgeService) CreateTab(ctx context.Context, sessionID string) (TabSnapshot, error) {
	tabID := newID("tab")
	var snapshot electronBridgeSnapshot
	if err := s.post(ctx, "/browser/tabs/create", electronBridgeRequest{
		SessionID: sessionID,
		TabID:     tabID,
		URL:       "about:blank",
	}, &snapshot); err != nil {
		return TabSnapshot{}, err
	}
	return snapshot.tab(), nil
}

func (s *ElectronBridgeService) OpenNewTab(ctx context.Context, sessionID, rawURL string) (TabSnapshot, error) {
	authorizedURL, err := normalizeAuthorizedURL(ctx, sessionID, rawURL, s.fileURLs)
	if err != nil {
		return TabSnapshot{}, err
	}
	tabID := newID("tab")
	openID := newID("open")
	var snapshot electronBridgeSnapshot
	if err := s.post(ctx, "/browser/tabs/open", electronBridgeRequest{
		OpenID:    openID,
		SessionID: sessionID,
		TabID:     tabID,
		URL:       authorizedURL.URL,
		FileRoot:  authorizedURL.FileRoot,
	}, &snapshot); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.post(cleanupCtx, "/browser/tabs/close", electronBridgeRequest{SessionID: sessionID, TabID: tabID}, nil)
		return TabSnapshot{}, err
	}
	tab := snapshot.tab()
	tab.OpenID = openID
	return tab, nil
}

func (s *ElectronBridgeService) ListTabs(ctx context.Context, sessionID string) ([]TabSnapshot, error) {
	var out electronBridgeTabsResponse
	if err := s.post(ctx, "/browser/tabs/list", electronBridgeRequest{SessionID: sessionID}, &out); err != nil {
		return nil, err
	}
	tabs := make([]TabSnapshot, 0, len(out.Tabs))
	for _, snapshot := range out.Tabs {
		if snapshot.Status == "lost" || strings.TrimSpace(snapshot.SessionID) != sessionID {
			continue
		}
		tabs = append(tabs, snapshot.tab())
	}
	return tabs, nil
}

func (s *ElectronBridgeService) GetTab(ctx context.Context, sessionID, tabID string) (TabSnapshot, error) {
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return TabSnapshot{}, err
	}
	tabs, err := s.ListTabs(ctx, sessionID)
	if err != nil {
		return TabSnapshot{}, err
	}
	for _, tab := range tabs {
		if tab.ID == tabID {
			return tab, nil
		}
	}
	return TabSnapshot{}, ErrTabNotFound
}

func (s *ElectronBridgeService) Recover(ctx context.Context, sessionID string, hint RecoverHint) (TabSnapshot, error) {
	tabID := strings.TrimSpace(hint.TabID)
	if tabID == "" {
		tabID = newID("tab")
	}
	rawURL := strings.TrimSpace(hint.URL)
	if rawURL == "" {
		return TabSnapshot{}, ErrTabNotFound
	}
	authorizedURL, err := normalizeAuthorizedURL(ctx, sessionID, rawURL, s.fileURLs)
	if err != nil {
		return TabSnapshot{}, err
	}
	var snapshot electronBridgeSnapshot
	activate := false
	request := electronBridgeRequest{
		SessionID: sessionID,
		TabID:     tabID,
		URL:       authorizedURL.URL,
		FileRoot:  authorizedURL.FileRoot,
		Activate:  &activate,
	}
	if !hint.CreatedAt.IsZero() {
		request.CreatedAt = hint.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	if err := s.post(ctx, "/browser/tabs/ensure", request, &snapshot); err != nil {
		return TabSnapshot{}, err
	}
	return snapshot.tab(), nil
}

func (s *ElectronBridgeService) CloseSessionBrowser(ctx context.Context, sessionID string) error {
	return s.post(ctx, "/browser/session/close", electronBridgeRequest{SessionID: sessionID}, nil)
}

func (s *ElectronBridgeService) RevokeFileAccess(ctx context.Context, sessionID string) ([]string, error) {
	var out electronBridgeRevokeFileAccessResponse
	if err := s.post(ctx, "/browser/session/revoke-file-access", electronBridgeRequest{SessionID: sessionID}, &out); err != nil {
		return nil, err
	}
	return out.ClosedTabIDs, nil
}

func (s *ElectronBridgeService) ReleaseTab(ctx context.Context, sessionID, tabID string) error {
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return err
	}
	return s.post(ctx, "/browser/tabs/close", electronBridgeRequest{SessionID: sessionID, TabID: tabID}, nil)
}

func (s *ElectronBridgeService) DiscardOpen(ctx context.Context, sessionID string, tab TabSnapshot) error {
	if tab.ID == "" || tab.OpenID == "" {
		return errors.New("cannot discard browser open without its identity")
	}
	return s.post(ctx, "/browser/tabs/discard-open", electronBridgeRequest{
		SessionID: sessionID, TabID: tab.ID, OpenID: tab.OpenID,
	}, nil)
}

func (s *ElectronBridgeService) ReleaseSession(ctx context.Context, sessionID string) error {
	return s.post(ctx, "/browser/session/release", electronBridgeRequest{SessionID: sessionID}, nil)
}

func (s *ElectronBridgeService) Open(ctx context.Context, sessionID, tabID, rawURL string) (TabSnapshot, error) {
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, true)
	if err != nil {
		return TabSnapshot{}, err
	}
	authorizedURL, err := normalizeAuthorizedURL(ctx, sessionID, rawURL, s.fileURLs)
	if err != nil {
		return TabSnapshot{}, err
	}
	openID := newID("open")
	var snapshot electronBridgeSnapshot
	if err := s.post(ctx, "/browser/tabs/open", electronBridgeRequest{
		OpenID:    openID,
		SessionID: sessionID,
		TabID:     tabID,
		URL:       authorizedURL.URL,
		FileRoot:  authorizedURL.FileRoot,
	}, &snapshot); err != nil {
		return TabSnapshot{}, err
	}
	tab := snapshot.tab()
	tab.OpenID = openID
	return tab, nil
}

func (s *ElectronBridgeService) Back(ctx context.Context, sessionID, tabID string) (TabSnapshot, error) {
	return s.navigation(ctx, "/browser/tabs/back", sessionID, tabID)
}

func (s *ElectronBridgeService) Forward(ctx context.Context, sessionID, tabID string) (TabSnapshot, error) {
	return s.navigation(ctx, "/browser/tabs/forward", sessionID, tabID)
}

func (s *ElectronBridgeService) Reload(ctx context.Context, sessionID, tabID string) (TabSnapshot, error) {
	return s.navigation(ctx, "/browser/tabs/reload", sessionID, tabID)
}

func (s *ElectronBridgeService) Observe(ctx context.Context, sessionID, tabID string, opts ObserveOptions) (ObserveResult, error) {
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ObserveResult{}, err
	}
	var out electronBridgeObserveResponse
	if err := s.post(ctx, "/browser/tabs/observe", electronBridgeObserveRequest{
		ObserveOptions: opts,
		SessionID:      sessionID,
		TabID:          tabID,
	}, &out); err != nil {
		return ObserveResult{}, err
	}
	return out.result(), nil
}

func (s *ElectronBridgeService) Screenshot(ctx context.Context, sessionID, tabID string, opts ScreenshotOptions) (ScreenshotResult, error) {
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ScreenshotResult{}, err
	}
	var out electronBridgeScreenshotResponse
	if err := s.post(ctx, "/browser/tabs/screenshot", electronBridgeScreenshotRequest{
		ScreenshotOptions: opts,
		SessionID:         sessionID,
		TabID:             tabID,
	}, &out); err != nil {
		return ScreenshotResult{}, err
	}
	return out.result(), nil
}

func (s *ElectronBridgeService) Click(ctx context.Context, sessionID, tabID string, in ClickInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	var out electronBridgeActionResponse
	if err := s.post(ctx, "/browser/tabs/click", electronBridgeClickRequest{
		FrameID: in.FrameID, WindowID: in.WindowID,
		ObservationID: in.ObservationID,
		SessionID:     sessionID,
		TabID:         tabID,
		Selector:      in.Selector,
		X:             in.X,
		Y:             in.Y,
		Method:        in.Method,
		Button:        in.Button, ClickCount: in.ClickCount, Modifiers: in.Modifiers,
	}, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("click"), nil
}

func (s *ElectronBridgeService) Type(ctx context.Context, sessionID, tabID string, in TypeInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	if in.Text == "" && !in.Clear {
		return ActionResult{}, errors.New("text is required")
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	var out electronBridgeActionResponse
	if err := s.post(ctx, "/browser/tabs/type", electronBridgeTypeRequest{
		FrameID: in.FrameID, WindowID: in.WindowID,
		Commit:    in.Commit,
		SessionID: sessionID,
		TabID:     tabID,
		Selector:  in.Selector,
		Text:      in.Text,
		Clear:     in.Clear,
	}, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("type"), nil
}

func (s *ElectronBridgeService) Select(ctx context.Context, sessionID, tabID string, in SelectInput) (ActionResult, error) {
	if err := in.Validate(); err != nil {
		return ActionResult{}, err
	}
	if tabID == "" {
		tabID = in.TabID
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	in.TabID = tabID
	var out electronBridgeActionResponse
	request := struct {
		SessionID string `json:"sessionID"`
		SelectInput
	}{sessionID, in}
	if err := s.post(ctx, "/browser/tabs/select", request, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("select"), nil
}

func (s *ElectronBridgeService) Scroll(ctx context.Context, sessionID, tabID string, in ScrollInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	if in.DeltaX == 0 && in.DeltaY == 0 {
		in.DeltaY = 600
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	var out electronBridgeActionResponse
	in.TabID = tabID
	if err := s.post(ctx, "/browser/tabs/scroll", electronBridgeScrollRequest{
		SessionID: sessionID, ScrollInput: in,
	}, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("scroll"), nil
}

func (s *ElectronBridgeService) Close() error {
	return nil
}

func (s *ElectronBridgeService) Dialog(ctx context.Context, sessionID, tabID string, in DialogInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	in.TabID = tabID
	var out electronBridgeActionResponse
	request := struct {
		SessionID string `json:"sessionID"`
		DialogInput
	}{sessionID, in}
	if err := s.post(ctx, "/browser/tabs/dialog", request, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("dialog"), nil
}

func (s *ElectronBridgeService) Hover(ctx context.Context, sessionID, tabID string, in HoverInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	in.TabID = tabID
	var out electronBridgeActionResponse
	request := struct {
		SessionID string `json:"sessionID"`
		HoverInput
	}{sessionID, in}
	if err := s.post(ctx, "/browser/tabs/hover", request, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("hover"), nil
}
func (s *ElectronBridgeService) Drag(ctx context.Context, sessionID, tabID string, in DragInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	in.TabID = tabID
	var out electronBridgeActionResponse
	request := struct {
		SessionID string `json:"sessionID"`
		DragInput
	}{sessionID, in}
	if err := s.post(ctx, "/browser/tabs/drag", request, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("drag"), nil
}

func (s *ElectronBridgeService) PressKey(ctx context.Context, sessionID, tabID string, in KeyInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	in.TabID = tabID
	var out electronBridgeActionResponse
	request := struct {
		SessionID string `json:"sessionID"`
		KeyInput
	}{sessionID, in}
	if err := s.post(ctx, "/browser/tabs/press-key", request, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("press-key"), nil
}

func (s *ElectronBridgeService) Wait(ctx context.Context, sessionID, tabID string, in WaitInput) (ActionResult, error) {
	if tabID == "" {
		tabID = in.TabID
	}
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	in.TabID = tabID
	var out electronBridgeActionResponse
	request := struct {
		SessionID string `json:"sessionID"`
		WaitInput
	}{sessionID, in}
	if err := s.post(ctx, "/browser/tabs/wait", request, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("wait"), nil
}

func (s *ElectronBridgeService) navigation(ctx context.Context, path, sessionID, tabID string) (TabSnapshot, error) {
	tabID, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return TabSnapshot{}, err
	}
	var snapshot electronBridgeSnapshot
	if err := s.post(ctx, path, electronBridgeRequest{SessionID: sessionID, TabID: tabID}, &snapshot); err != nil {
		return TabSnapshot{}, err
	}
	return snapshot.tab(), nil
}

func (s *ElectronBridgeService) resolveTabID(ctx context.Context, sessionID, tabID string, create bool) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	tabID = strings.TrimSpace(tabID)
	if sessionID == "" {
		return "", errors.New("session id is required")
	}
	if tabID != "" {
		return tabID, nil
	}
	tabs, err := s.ListTabs(ctx, sessionID)
	if err != nil {
		return "", err
	}
	switch len(tabs) {
	case 0:
		if create {
			return newID("tab"), nil
		}
		return "", ErrTabRequired
	case 1:
		return tabs[0].ID, nil
	default:
		return "", ErrTabRequired
	}
}

// CameraPhoto uses the same authenticated local transport without creating a browser tab.
func (s *ElectronBridgeService) CameraPhoto(ctx context.Context) ([]byte, string, error) {
	var photo struct {
		JPEG  []byte `json:"jpeg"`
		Error string `json:"error"`
	}
	err := s.post(ctx, "/desktop/camera", nil, &photo)
	return photo.JPEG, photo.Error, err
}

func (s *ElectronBridgeService) post(ctx context.Context, path string, in any, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	client := s.client
	if path == "/browser/tabs/close" || path == "/browser/session/close" {
		// A user may leave the native confirmation open longer than the normal
		// operation deadline. Request cancellation still follows ctx.
		copy := *client
		copy.Timeout = 0
		client = &copy
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return bridgeHTTPError(resp)
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode electron browser bridge response: %w", err)
	}
	return nil
}

func bridgeHTTPError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var payload electronBridgeError
	if err := json.Unmarshal(raw, &payload); err != nil || strings.TrimSpace(payload.Error) == "" {
		payload.Error = strings.TrimSpace(string(raw))
	}
	if payload.Error == "" {
		payload.Error = resp.Status
	}
	code := strings.TrimSpace(payload.Code)
	var cause error
	switch {
	case code == "file_url_not_allowed":
		cause = ErrFileURLNotAllowed
	case code == "browser_tab_limit_reached" || (code == "" && resp.StatusCode == http.StatusTooManyRequests):
		cause = ErrTabLimit
	case code == "browser_tab_not_found" || (code == "" && resp.StatusCode == http.StatusNotFound):
		cause = ErrTabNotFound
	case code == "browser_webview_not_ready" || code == "cdp_detached" || (code == "" && resp.StatusCode == http.StatusServiceUnavailable):
		cause = ErrUnavailable
	case code == "browser_screenshot_prepare_timeout" || code == "browser_screenshot_prepare_failed" || code == "browser_screenshot_capture_failed":
		cause = ErrUnavailable
	case code == "browser_tab_required" || (code == "" && resp.StatusCode == http.StatusBadRequest && strings.Contains(payload.Error, "tab id")):
		cause = ErrTabRequired
	}
	return &bridgeOperationError{
		code:         code,
		message:      payload.Error,
		retryable:    payload.Retryable,
		cause:        cause,
		closedTabIDs: payload.ClosedTabIDs,
	}
}

func (snapshot electronBridgeSnapshot) tab() TabSnapshot {
	now := time.Now().UTC()
	createdAt := parseElectronBridgeTime(snapshot.CreatedAt, now)
	updatedAt := parseElectronBridgeTime(snapshot.UpdatedAt, now)
	rawURL := strings.TrimSpace(snapshot.URL)
	if rawURL == "" {
		rawURL = "about:blank"
	}
	title := strings.TrimSpace(snapshot.Title)
	if rawURL == "about:blank" {
		title = ""
	} else if title == "" {
		title = rawURL
	}
	return TabSnapshot{
		ID:           strings.TrimSpace(firstNonBlank(snapshot.TabID, "default")),
		SessionID:    strings.TrimSpace(snapshot.SessionID),
		TargetID:     strings.TrimSpace(snapshot.RuntimeID),
		URL:          rawURL,
		Title:        title,
		FaviconURL:   strings.TrimSpace(snapshot.FaviconURL),
		Mode:         "webview",
		CanGoBack:    snapshot.CanGoBack,
		CanGoForward: snapshot.CanGoForward,
		CreatedAt:    createdAt,
		UpdatedAt:    updatedAt,
	}
}

func parseElectronBridgeTime(value string, fallback time.Time) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return fallback
	}
	return parsed.UTC()
}

func (out electronBridgeObserveResponse) result() ObserveResult {
	return ObserveResult{
		Include: out.Include, Query: out.Query, LinkFilter: out.LinkFilter, Table: out.Table,
		MainOnly: out.MainOnly, WholeBlock: out.WholeBlock,
		FrameID: out.FrameID, WindowID: out.WindowID, Frames: out.Frames, Windows: out.Windows,
		ObservationID:     out.ObservationID,
		CoordinateSpace:   out.CoordinateSpace,
		Tab:               out.Tab.tab(),
		Title:             out.Title,
		URL:               out.URL,
		ReadyState:        out.ReadyState,
		Viewport:          out.Viewport,
		Text:              out.Text,
		TextChars:         out.TextChars,
		TextMode:          out.TextMode,
		TextOffset:        out.TextOffset,
		NextTextOffset:    out.NextTextOffset,
		Truncated:         out.Truncated,
		Elements:          out.Elements,
		ControlTree:       out.ControlTree,
		TotalElements:     out.TotalElements,
		NextOffset:        out.NextOffset,
		ScrollContainers:  out.ScrollContainers,
		UnavailableFrames: out.UnavailableFrames,
	}
}

func (out electronBridgeScreenshotResponse) result() ScreenshotResult {
	capturedAt := out.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	}
	mime := strings.TrimSpace(out.MIME)
	if mime == "" {
		mime = "image/png"
	}
	return ScreenshotResult{
		WindowID:          out.WindowID,
		ObservationID:     out.ObservationID,
		Tab:               out.Tab.tab(),
		MIME:              mime,
		DataBase64:        out.DataBase64,
		Size:              out.Size,
		Width:             out.Width,
		Height:            out.Height,
		ViewportWidth:     out.ViewportWidth,
		ViewportHeight:    out.ViewportHeight,
		DeviceScaleFactor: out.DeviceScaleFactor,
		CaptureBounds:     out.CaptureBounds,
		CapturedAt:        capturedAt,
	}
}

func (out electronBridgeActionResponse) result(fallbackAction string) ActionResult {
	action := strings.TrimSpace(out.Action)
	if action == "" {
		action = fallbackAction
	}
	result := out.Result
	if result == nil {
		result = map[string]any{}
	}
	return ActionResult{Tab: out.Tab.tab(), Action: action, Result: result}
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + "_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func (s *ElectronBridgeService) CloseWindow(ctx context.Context, sessionID, tabID, windowID string) error {
	if strings.TrimSpace(windowID) == "" {
		return errors.New("windowID is required")
	}
	return s.post(ctx, "/browser/tabs/close", struct {
		SessionID string `json:"sessionID"`
		TabID     string `json:"tabID"`
		WindowID  string `json:"windowID"`
	}{sessionID, tabID, windowID}, nil)
}

func (s *ElectronBridgeService) Upload(ctx context.Context, sessionID, tabID string, in UploadInput) (ActionResult, error) {
	id, err := s.resolveTabID(ctx, sessionID, tabID, false)
	if err != nil {
		return ActionResult{}, err
	}
	in.TabID = id
	request := struct {
		SessionID string `json:"sessionID"`
		UploadInput
	}{sessionID, in}
	var out electronBridgeActionResponse
	if err := s.post(ctx, "/browser/tabs/upload", request, &out); err != nil {
		return ActionResult{}, err
	}
	return out.result("upload"), nil
}

func (s *ElectronBridgeService) Downloads(ctx context.Context, sessionID string, in DownloadInput) (DownloadResult, error) {
	request := struct {
		SessionID string `json:"sessionID"`
		DownloadInput
	}{sessionID, in}
	var out DownloadResult
	if err := s.post(ctx, "/browser/downloads", request, &out); err != nil {
		return DownloadResult{}, err
	}
	return out, nil
}

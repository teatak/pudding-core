package tool

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/browser"
)

func TestBuiltinBrowserObservePagination(t *testing.T) {
	next, nextText := 120, 6007
	fake := &fakeToolBrowser{observation: browser.ObserveResult{
		TextMode: "viewport", TextOffset: 6000, NextTextOffset: &nextText, TextChars: 7000, Truncated: true,
		Elements:      []browser.ObservedElement{{Index: 100, Tag: "button", Selector: "#create"}},
		TotalElements: 125, NextOffset: &next,
	}}
	runner := NewBuiltinRunner(WithBrowser(fake))
	res := runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserObserve, Args: json.RawMessage(`{"tabID":"tab_1","maxElements":20,"offset":100,"textMode":"viewport","textOffset":6000,"maxTextChars":7}`)})
	if !res.Ok || fake.observeOptions != (browser.ObserveOptions{Offset: 100, MaxElements: 20, TextMode: "viewport", TextOffset: 6000, MaxTextChars: 7}) {
		t.Fatalf("observation options lost: %+v result=%+v", fake.observeOptions, res)
	}
	observation := decodeToolResult(t, res)["observation"].(map[string]any)
	if observation["totalElements"] != float64(125) || observation["nextOffset"] != float64(120) {
		t.Fatalf("pagination lost: %+v", observation)
	}
	if observation["textMode"] != "viewport" || observation["textOffset"] != float64(6000) || observation["nextTextOffset"] != float64(6007) {
		t.Fatalf("text pagination lost: %+v", observation)
	}
	fake.observation.NextOffset = nil
	fake.observation.NextTextOffset = nil
	fake.observation.Truncated = false
	res = runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserObserve, Args: json.RawMessage(`{"tabID":"tab_1","offset":120}`)})
	observation = decodeToolResult(t, res)["observation"].(map[string]any)
	if next, exists := observation["nextOffset"]; !exists || next != nil {
		t.Fatalf("last page must have explicit null nextOffset: %+v", observation)
	}
	if next, exists := observation["nextTextOffset"]; !exists || next != nil {
		t.Fatalf("last text page must have explicit null nextTextOffset: %+v", observation)
	}
	for _, start := range []int{0, 50} {
		res = runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserObserve, Args: json.RawMessage(`{"tabID":"tab_1","offset":120,"maxElements":1,"optionOffset":` + strconv.Itoa(start) + `}`)})
		opts := fake.observeOptions
		if !res.Ok || opts.OptionOffset == nil || *opts.OptionOffset != start || opts.Offset != 120 || opts.MaxElements != 1 {
			t.Fatalf("option page lost: %+v result=%+v", opts, res)
		}
	}
	for _, args := range []string{`{"tabID":"tab_1","offset":-1}`, `{"tabID":"tab_1","textOffset":-1}`, `{"tabID":"tab_1","optionOffset":-1}`, `{"tabID":"tab_1","textMode":"other"}`, `{"tabID":"tab_1","include":"other"}`, `{"tabID":"tab_1","query":"  "}`} {
		res = runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserObserve, Args: json.RawMessage(args)})
		if res.Ok || !strings.Contains(res.Content, "invalid_arguments") || fake.observeOptions.Offset != 120 {
			t.Fatalf("invalid arguments reached browser: %+v result=%+v", fake.observeOptions, res)
		}
	}
	const post = "[0] 骑车🚲 <https://feed.example/u/status/1>"
	fake.observation = browser.ObserveResult{Include: "text", Query: "骑车", LinkFilter: "/status/", Text: post}
	res = runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserObserve, Args: json.RawMessage(`{"tabID":"tab_1","include":"text","query":"骑车","linkFilter":"/status/"}`)})
	if !res.Ok || fake.observeOptions.Include != "text" || fake.observeOptions.Query != "骑车" || fake.observeOptions.LinkFilter != "/status/" || res.SummaryKind != SummaryReadChars || res.SummaryCount != len([]rune(post)) {
		t.Fatalf("text-only observe lost filters or character count: %+v result=%+v", fake.observeOptions, res)
	}
	observation = decodeToolResult(t, res)["observation"].(map[string]any)
	if observation["include"] != "text" || observation["query"] != "骑车" || observation["text"] != post {
		t.Fatalf("lost search result: %+v", observation)
	}
	view := ModelResultContent(BrowserObserve, true, res.Content, "turn", "read", true)
	if !strings.Contains(view, post) || strings.Contains(view, "Controls:") {
		t.Fatalf("missing inline link or unexpected controls in %s", view)
	}
	fake.observation.MainOnly, fake.observation.WholeBlock = true, true
	fake.observation.Text = "骑车🚲\n经过大桥"
	res = runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserObserve, Args: json.RawMessage(`{"tabID":"tab_1","include":"text","query":"骑车","mainOnly":true,"wholeBlock":true}`)})
	view = ModelResultContent(BrowserObserve, true, res.Content, "turn", "block", true)
	if !res.Ok || !fake.observeOptions.WholeBlock || !fake.observeOptions.MainOnly || !strings.Contains(view, "Matching blocks:\n"+fake.observation.Text) || strings.Contains(view, "source offset") {
		t.Fatalf("expected a complete block without an excerpt offset: %s", view)
	}
	fake.observation = browser.ObserveResult{Include: "table", Table: &browser.ObservedTable{
		Index: 1, Count: 2, Headers: []string{"Order", "Cost"}, Rows: [][]string{{"A", "12"}, {"B", "16"}}, TotalRows: 2,
	}}
	res = runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserObserve, Args: json.RawMessage(`{"tabID":"tab_1","include":"table","tableIndex":1}`)})
	if !res.Ok || fake.observeOptions.Include != "table" || fake.observeOptions.TableIndex == nil || *fake.observeOptions.TableIndex != 1 || res.SummaryCount != 2 || !strings.Contains(res.Content, `"rows":[["A","12"],["B","16"]]`) {
		t.Fatalf("lost structured table: %+v result=%+v", fake.observeOptions, res)
	}
}

func TestBuiltinBrowserScreenshotRejectsFullPage(t *testing.T) {
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()), WithBrowser(&fakeToolBrowser{}))
	res := runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserScreenshot, Args: json.RawMessage(`{"tabID":"tab_1","fullPage":true}`)})
	if res.Ok || !strings.Contains(res.Content, "Full-page screenshots are not supported") || len(res.Attachments) != 0 {
		t.Fatalf("expected explicit full-page rejection: %+v", res)
	}
}

func TestBuiltinBrowserScreenshotClip(t *testing.T) {
	clip := browser.Bounds{X: 48, Y: 36, Width: 120, Height: 60}
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewNRGBA(image.Rect(0, 0, 240, 120))); err != nil {
		t.Fatal(err)
	}
	fake := &fakeToolBrowser{screenshot: browser.ScreenshotResult{
		Tab:  browser.TabSnapshot{ID: "tab_1", SessionID: "sess_browser"},
		MIME: "image/png", DataBase64: base64.StdEncoding.EncodeToString(imageData.Bytes()),
		Width: 240, Height: 120, CaptureBounds: clip, ViewportWidth: 1252, ViewportHeight: 994, DeviceScaleFactor: 2,
		ObservationID: "clip-1",
	}}
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()), WithBrowser(fake))
	call := Call{SessionID: "sess_browser", Name: BrowserScreenshot, Args: json.RawMessage(`{"tabID":"tab_1","clip":{"x":48,"y":36,"width":0,"height":60}}`)}
	if res := runner.Call(context.Background(), call); res.Ok || !strings.Contains(res.Content, "invalid_arguments") || fake.shotOptions.Clip != nil {
		t.Fatalf("invalid clip reached the browser: %+v", res)
	}
	call.Args = json.RawMessage(`{"tabID":"tab_1","clip":{"x":48,"y":36,"width":120,"height":60}}`)
	res := runner.Call(context.Background(), call)
	if !res.Ok || fake.shotOptions.Clip == nil || *fake.shotOptions.Clip != clip || len(res.Attachments) != 1 {
		t.Fatalf("screenshot region not passed through: %+v %+v", fake.shotOptions, res)
	}
	payload := decodeToolResult(t, res)
	bounds := payload["captureBounds"].(map[string]any)
	if bounds["x"] != clip.X || bounds["y"] != clip.Y || payload["modelWidth"] != float64(240) || payload["modelHeight"] != float64(120) {
		t.Fatalf("lost region origin or native detail: %+v", payload)
	}
	for path, view := range map[string]string{
		"native": ModelResultContent(res.Name, res.Ok, res.Content, "turn", "call", true),
		"mcp":    MCPResultPreview(res, ResultReference{"turn", "call"}, true),
	} {
		fields := decodeToolResult(t, Result{Content: view})
		hint, _ := fields["coordinateHint"].(string)
		if fields["exportHint"] != nil || len(hint) >= len(payload["coordinateHint"].(string)) ||
			!strings.Contains(hint, "captureBounds") || !strings.Contains(hint, "modelWidth") || !strings.Contains(hint, "modelHeight") {
			t.Fatalf("%s: expected compact coordinate guidance: %s", path, view)
		}
		for _, key := range []string{"captureBounds", "modelWidth", "modelHeight", "observationID", "attachmentKey", "exportTool"} {
			if jsonString(fields[key]) != jsonString(payload[key]) {
				t.Fatalf("%s: screenshot changed %s: %s", path, key, view)
			}
		}
	}
}

func TestBuiltinBrowserScreenshotRoutesAttachment(t *testing.T) {
	home := t.TempDir()
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewNRGBA(image.Rect(0, 0, 2504, 1988))); err != nil {
		t.Fatal(err)
	}
	imageBytes := imageData.Bytes()
	runner := NewBuiltinRunner(WithHomeDir(home), WithBrowser(&fakeToolBrowser{
		screenshot: browser.ScreenshotResult{
			Tab:        browser.TabSnapshot{ID: "tab_1", SessionID: "sess_browser", URL: "https://example.com", Title: "Example"},
			MIME:       "image/png",
			DataBase64: base64.StdEncoding.EncodeToString(imageBytes),
			Size:       int64(len(imageBytes)),
			Width:      2504, Height: 1988, ViewportWidth: 1252, ViewportHeight: 994, DeviceScaleFactor: 2,
			CaptureBounds: browser.Bounds{Width: 1252, Height: 994},
			CapturedAt:    time.Now().UTC(),
		},
	}))

	res := runner.Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserScreenshot,
		Args:      json.RawMessage(`{"tabID":"tab_1"}`),
	})
	if !res.Ok {
		t.Fatalf("screenshot should succeed: %+v", res)
	}
	if len(res.Attachments) != 1 || res.Attachments[0].Origin != attachment.OriginTool || res.Attachments[0].MIME != "image/png" {
		t.Fatalf("unexpected screenshot attachment: %+v", res.Attachments)
	}
	if len(res.ContextAttachments) != 1 || res.ContextAttachments[0].AttachmentKey != res.Attachments[0].AttachmentKey {
		t.Fatalf("browser screenshot should route a context attachment: %+v", res.ContextAttachments)
	}
	payload := decodeToolResult(t, res)
	modelWidth, modelHeight := attachment.ScreenshotDimensions(2504, 1988)
	if payload["attachmentKey"] == "" || payload["url"] == "" || payload["exportTool"] != AttachmentExport || payload["exportHint"] == "" {
		t.Fatalf("missing attachment metadata: %+v", payload)
	}
	if payload["width"] != float64(2504) || payload["height"] != float64(1988) || payload["modelWidth"] != float64(modelWidth) || payload["modelHeight"] != float64(modelHeight) || payload["viewportWidth"] != float64(1252) || payload["viewportHeight"] != float64(994) || payload["deviceScaleFactor"] != float64(2) || payload["fullPage"] != false || payload["coordinateSpace"] != "viewport_css_pixels" || payload["coordinateHint"] == "" {
		t.Fatalf("screenshot lost coordinate metadata: %+v", payload)
	}
	// A model-image point at its center maps to the current CSS viewport,
	// independently of Retina pixels and the provider image downscale.
	bounds := payload["captureBounds"].(map[string]any)
	y := bounds["y"].(float64) + payload["modelHeight"].(float64)/2*bounds["height"].(float64)/payload["modelHeight"].(float64)
	if y != 497 {
		t.Fatalf("incorrect image-to-viewport mapping: y=%v", y)
	}
	path, ok, err := attachment.NewService(home).Path("sess_browser", res.Attachments[0].AttachmentKey)
	if err != nil || !ok {
		t.Fatalf("stored screenshot missing: ok=%v err=%v", ok, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(imageBytes) {
		t.Fatalf("stored screenshot bytes changed")
	}
}

func TestBuiltinBrowserMissingService(t *testing.T) {
	res := NewBuiltinRunner().Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserOpen,
		Args:      json.RawMessage(`{"url":"https://example.com"}`),
	})
	if res.Ok {
		t.Fatalf("missing browser service should fail: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["reason"] != "browser_unavailable" {
		t.Fatalf("unexpected payload: %+v", payload)
	}
}

func TestHistoricalScreenshotCoordinateProjection(t *testing.T) {
	original := `{"ok":true,"width":3032,"height":1852,"modelWidth":2048,"modelHeight":1251,"captureBounds":{"x":20,"y":10,"width":1516,"height":926},"attachmentKey":"saved"}`
	view := ModelResultContent(BrowserScreenshot, true, original, "t1", "c1", true)
	var payload map[string]any
	if err := json.Unmarshal([]byte(view), &payload); err != nil {
		t.Fatal(err)
	}
	w, h := attachment.ScreenshotDimensions(3032, 1852)
	if payload["modelWidth"] != float64(w) || payload["modelHeight"] != float64(h) || payload["width"] != float64(3032) || payload["attachmentKey"] != "saved" {
		t.Fatalf("wrong projection: %s", view)
	}
	if ModelResultContent(BrowserScreenshot, true, view, "t1", "c1", true) != view {
		t.Fatal("projection is not stable")
	}
	if !strings.Contains(original, `"modelWidth":2048`) {
		t.Fatal("canonical result changed")
	}
}

func TestBuiltinBrowserStatusListsSessionTabs(t *testing.T) {
	now := time.Now().UTC()
	runner := NewBuiltinRunner(WithBrowser(&fakeToolBrowser{
		tabs: []browser.TabSnapshot{
			{ID: "tab_old", SessionID: "sess_browser", URL: "https://old.example", Title: "Old", UpdatedAt: now.Add(-time.Minute)},
			{ID: "tab_new", SessionID: "sess_browser", URL: "https://new.example", Title: "New", UpdatedAt: now, FaviconURL: "data:image/png;base64,AAAA"},
		},
	}))

	res := runner.Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserStatus,
		Args:      json.RawMessage(`{}`),
	})
	if !res.Ok {
		t.Fatalf("status should succeed: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["has_tab"] != true || payload["tab_count"] != float64(2) || len(payload["tabs"].([]any)) != 2 {
		t.Fatalf("unexpected status payload: %+v", payload)
	}
	view := ModelResultContent(res.Name, res.Ok, res.Content, "turn", "call", true)
	if !strings.Contains(res.Content, "data:image/png;base64,AAAA") || strings.Contains(view, "faviconURL") {
		t.Fatal("tab icon should remain available only in the original result")
	}
}

func TestBuiltinBrowserNavigationRequiresTabIDWhenMultipleTabsExist(t *testing.T) {
	now := time.Now().UTC()
	fake := &fakeToolBrowser{
		tabs: []browser.TabSnapshot{
			{ID: "tab_old", SessionID: "sess_browser", UpdatedAt: now.Add(-time.Minute)},
			{ID: "tab_new", SessionID: "sess_browser", UpdatedAt: now},
		},
	}
	runner := NewBuiltinRunner(WithBrowser(fake))

	res := runner.Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserReload,
		Args:      json.RawMessage(`{}`),
	})
	if res.Ok {
		t.Fatalf("reload without tabID should fail: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["reason"] != "browser_tab_required" {
		t.Fatalf("unexpected reload error: %+v", payload)
	}

	res = runner.Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserReload,
		Args:      json.RawMessage(`{"tabID":"tab_new"}`),
	})
	if !res.Ok {
		t.Fatalf("reload with tabID should succeed: %+v", res)
	}
	if fake.reloadTabID != "tab_new" {
		t.Fatalf("reload used wrong tab: %q", fake.reloadTabID)
	}
}

func TestBuiltinBrowserCloseCanCloseOneTab(t *testing.T) {
	fake := &fakeToolBrowser{
		tabs: []browser.TabSnapshot{
			{ID: "tab_a", SessionID: "sess_browser", URL: "https://a.example"},
			{ID: "tab_b", SessionID: "sess_browser", URL: "https://b.example"},
		},
	}
	runner := NewBuiltinRunner(WithBrowser(fake))

	res := runner.Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserClose,
		Args:      json.RawMessage(`{"tabID":"tab_a"}`),
	})
	if !res.Ok {
		t.Fatalf("close tab should succeed: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["closed"] != float64(1) || payload["has_tab"] != true {
		t.Fatalf("unexpected close tab payload: %+v", payload)
	}
	if len(fake.tabs) != 1 || fake.tabs[0].ID != "tab_b" {
		t.Fatalf("wrong remaining tabs: %+v", fake.tabs)
	}
}

func TestBuiltinBrowserOpenCanCreateNewTab(t *testing.T) {
	fake := &fakeToolBrowser{
		tabs: []browser.TabSnapshot{{ID: "tab_existing", SessionID: "sess_browser", URL: "https://existing.example"}},
	}
	runner := NewBuiltinRunner(WithBrowser(fake))
	res := runner.Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserOpen,
		Args:      json.RawMessage(`{"url":"https://new.example","newTab":true}`),
	})
	if !res.Ok {
		t.Fatalf("open new tab should succeed: %+v", res)
	}
	payload := decodeToolResult(t, res)
	tab := payload["tab"].(map[string]any)
	if tab["id"] != "tab_created_1" || tab["url"] != "https://new.example" {
		t.Fatalf("unexpected opened tab: %+v", payload)
	}
	if fake.blankTabs != 0 || fake.openNewTabURL != "https://new.example" {
		t.Fatalf("new tab should open its URL atomically: blankTabs=%d openNewTabURL=%q", fake.blankTabs, fake.openNewTabURL)
	}
	if fake.observeOptions.Include != "" || payload["text"] != nil {
		t.Fatal("open should only read text on request")
	}
}

func TestBuiltinBrowserOpenOnlyNavigatesAnExplicitTab(t *testing.T) {
	user := browser.TabSnapshot{ID: "user", SessionID: "s", URL: "https://draft.example/"}
	fake := &fakeToolBrowser{tabs: []browser.TabSnapshot{user}}
	runner := NewBuiltinRunner(WithBrowser(fake))
	for _, step := range []struct{ args, wantID string }{
		{`{"url":"https://first.example/"}`, "tab_created_1"},
		{`{"url":"https://second.example/"}`, "tab_created_2"},
		{`{"url":"https://next.example/","tabID":"tab_created_1"}`, "tab_created_1"},
	} {
		res := runner.Call(context.Background(), Call{SessionID: "s", Name: BrowserOpen, Args: json.RawMessage(step.args)})
		if !res.Ok || decodeToolResult(t, res)["tab"].(map[string]any)["id"] != step.wantID {
			t.Fatalf("opening %s should target %s: %+v", step.args, step.wantID, res)
		}
	}
	if fake.createdTabs != 2 || fake.tabs[0].URL != user.URL {
		t.Fatalf("unexpected tabs: %+v", fake.tabs)
	}
}

func TestBuiltinBrowserCloseClosesSessionBrowser(t *testing.T) {
	fake := &fakeToolBrowser{
		tabs: []browser.TabSnapshot{
			{ID: "tab_a", SessionID: "sess_browser"},
			{ID: "tab_b", SessionID: "sess_browser"},
		},
	}
	runner := NewBuiltinRunner(WithBrowser(fake))

	res := runner.Call(context.Background(), Call{
		SessionID: "sess_browser",
		Name:      BrowserClose,
		Args:      json.RawMessage(`{}`),
	})
	if !res.Ok {
		t.Fatalf("close should succeed: %+v", res)
	}
	payload := decodeToolResult(t, res)
	if payload["closed"] != float64(2) || payload["has_tab"] != false {
		t.Fatalf("unexpected close payload: %+v", payload)
	}
	if fake.closedSession != "sess_browser" {
		t.Fatalf("closed session = %q", fake.closedSession)
	}
}

// A failed background open must not fall back to a user tab.
func TestBuiltinBrowserOpenWithoutTabIDReportsOpenFailure(t *testing.T) {
	for _, tabs := range [][]browser.TabSnapshot{nil, {{ID: "tab_only", SessionID: "sess_browser"}}} {
		fake := &fakeToolBrowser{tabs: tabs, openErr: browser.ErrUnavailable}
		runner := NewBuiltinRunner(WithBrowser(fake))
		res := runner.Call(context.Background(), Call{
			SessionID: "sess_browser",
			Name:      BrowserOpen,
			Args:      json.RawMessage(`{"url":"https://blocked.example"}`),
		})
		if res.Ok {
			t.Fatalf("open with %d tabs must report the open failure: %+v", len(tabs), res)
		}
	}
}

type fakeToolBrowser struct {
	hoverInput  browser.HoverInput
	dragInput   browser.DragInput
	dialogInput browser.DialogInput
	keyInput    browser.KeyInput
	waitInput   browser.WaitInput
	scrollInput browser.ScrollInput
	waitFrameID string
	actionError error

	observation     browser.ObserveResult
	observeOptions  browser.ObserveOptions
	screenshot      browser.ScreenshotResult
	shotOptions     browser.ScreenshotOptions
	tabs            []browser.TabSnapshot
	releasedTabIDs  []string
	closedSession   string
	closedWindow    string
	closedWindowTab string
	reloadTabID     string
	createdTabs     int
	blankTabs       int
	openNewTabURL   string
	openErr         error
}

func (f *fakeToolBrowser) ProcessMode(context.Context, string) string {
	return "headless"
}

func (f *fakeToolBrowser) CreateTab(_ context.Context, sessionID string) (browser.TabSnapshot, error) {
	f.createdTabs++
	f.blankTabs++
	tab := browser.TabSnapshot{ID: "tab_created_" + strconv.Itoa(f.createdTabs), SessionID: sessionID, URL: "about:blank"}
	f.tabs = append(f.tabs, tab)
	return tab, nil
}

func (f *fakeToolBrowser) OpenNewTab(_ context.Context, sessionID, rawURL string) (browser.TabSnapshot, error) {
	if f.openErr != nil {
		return browser.TabSnapshot{}, f.openErr
	}
	f.createdTabs++
	f.openNewTabURL = rawURL
	tab := browser.TabSnapshot{ID: "tab_created_" + strconv.Itoa(f.createdTabs), SessionID: sessionID, URL: rawURL}
	f.tabs = append(f.tabs, tab)
	return tab, nil
}

func (f *fakeToolBrowser) ListTabs(context.Context, string) ([]browser.TabSnapshot, error) {
	return append([]browser.TabSnapshot(nil), f.tabs...), nil
}

func (f *fakeToolBrowser) GetTab(context.Context, string, string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{}, nil
}

func (f *fakeToolBrowser) ReleaseTab(_ context.Context, _ string, tabID string) error {
	f.releasedTabIDs = append(f.releasedTabIDs, tabID)
	for index, tab := range f.tabs {
		if tab.ID == tabID {
			f.tabs = append(f.tabs[:index], f.tabs[index+1:]...)
			break
		}
	}
	return nil
}

func (f *fakeToolBrowser) DiscardOpen(ctx context.Context, sessionID string, tab browser.TabSnapshot) error {
	for _, current := range f.tabs {
		if current.ID == tab.ID && current.OpenID == tab.OpenID && tab.OpenID != "" {
			return f.ReleaseTab(ctx, sessionID, tab.ID)
		}
	}
	return nil
}

func (f *fakeToolBrowser) CloseSessionBrowser(_ context.Context, sessionID string) error {
	f.closedSession = sessionID
	return nil
}

func (f *fakeToolBrowser) ReleaseSession(context.Context, string) error {
	return nil
}

func (f *fakeToolBrowser) Open(_ context.Context, sessionID, tabID, rawURL string) (browser.TabSnapshot, error) {
	if f.openErr != nil {
		return browser.TabSnapshot{}, f.openErr
	}
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID, URL: rawURL}, nil
}

func (f *fakeToolBrowser) Recover(_ context.Context, sessionID string, hint browser.RecoverHint) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: hint.TabID, SessionID: sessionID, URL: hint.URL, Title: hint.Title, Mode: hint.Mode}, nil
}

func (f *fakeToolBrowser) Back(_ context.Context, sessionID, tabID string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID}, nil
}

func (f *fakeToolBrowser) Forward(_ context.Context, sessionID, tabID string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID}, nil
}

func (f *fakeToolBrowser) Reload(_ context.Context, sessionID, tabID string) (browser.TabSnapshot, error) {
	f.reloadTabID = tabID
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID}, nil
}

func (f *fakeToolBrowser) Observe(_ context.Context, sessionID, tabID string, options browser.ObserveOptions) (browser.ObserveResult, error) {
	f.observeOptions = options
	out := f.observation
	out.Tab = browser.TabSnapshot{ID: tabID, SessionID: sessionID}
	out.Title, out.URL = "Example", "https://example.com"
	if out.Text == "" && out.Include == "" {
		out.Text = "Example"
	}
	return out, nil
}

func (f *fakeToolBrowser) Screenshot(_ context.Context, _, _ string, opts browser.ScreenshotOptions) (browser.ScreenshotResult, error) {
	f.shotOptions = opts
	return f.screenshot, nil
}

func (f *fakeToolBrowser) Click(context.Context, string, string, browser.ClickInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func (f *fakeToolBrowser) Type(context.Context, string, string, browser.TypeInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func (f *fakeToolBrowser) Scroll(_ context.Context, _, _ string, in browser.ScrollInput) (browser.ActionResult, error) {
	f.scrollInput = in
	result := map[string]any{"moved": true}
	if in.ReadText {
		result["text"], result["textMode"] = "🚲 <https://feed.example/status/1>", "viewport"
	}
	return browser.ActionResult{Action: "scroll", Result: result}, nil
}

func TestBuiltinBrowserScrollText(t *testing.T) {
	fake := &fakeToolBrowser{}
	runner := NewBuiltinRunner(WithBrowser(fake))
	res := runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserScroll, Args: json.RawMessage(`{"tabID":"tab_1","readText":true,"mainOnly":true,"linkFilter":"/status/"}`)})
	const body = "🚲 <https://feed.example/status/1>"
	view := ModelResultContent(BrowserScroll, res.Ok, res.Content, "turn", "read", true)
	if !res.Ok || res.SummaryKind != SummaryReadChars || res.SummaryCount != len([]rune(body)) || !strings.Contains(view, `"moved":true`) || !strings.HasSuffix(view, body) {
		t.Fatalf("scroll outcome or inline text lost: %+v %s", res, view)
	}
	if fake.scrollInput.SkipOverlap {
		t.Fatal("scroll should return the full viewport by default")
	}
	invalid := runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserScroll, Args: json.RawMessage(`{"tabID":"tab_1","skipOverlap":true,"deltaY":123}`)})
	if invalid.Ok || decodeToolResult(t, invalid)["reason"] != "invalid_arguments" || fake.scrollInput.DeltaY == 123 {
		t.Fatalf("skipOverlap without readText should fail before scrolling: %+v", invalid)
	}
	next := runner.Call(context.Background(), Call{SessionID: "sess_browser", Name: BrowserScroll, Args: json.RawMessage(`{"tabID":"tab_1","readText":true,"skipOverlap":true}`)})
	if !next.Ok || !fake.scrollInput.SkipOverlap {
		t.Fatalf("scroll lost skipOverlap: %+v", next)
	}
}

func TestBuiltinBrowserOpenAndWaitText(t *testing.T) {
	const body = "新帖🚲\n<https://feed.example/status/1>"
	next := len([]rune(body))
	fake := &fakeToolBrowser{observation: browser.ObserveResult{
		Text: body, TextChars: next + 20, NextTextOffset: &next, Truncated: true, ReadyState: "complete",
	}}
	runner := NewBuiltinRunner(WithBrowser(fake))
	read := func(name, args string, want browser.ObserveOptions) {
		t.Helper()
		res := runner.Call(context.Background(), Call{SessionID: "s", Name: name, Args: json.RawMessage(args)})
		if !res.Ok || fake.observeOptions != want || res.SummaryKind != SummaryReadChars || res.SummaryCount != next {
			t.Fatalf("%s read: %+v, options: %+v", name, res, fake.observeOptions)
		}
		raw := decodeToolResult(t, res)
		if name == BrowserWait {
			raw = raw["action"].(map[string]any)["result"].(map[string]any)
			if raw["matched"] != true || raw["frameID"] != "current" || raw["windowID"] != "popup" {
				t.Fatalf("lost matched target: %v", raw)
			}
		}
		if raw["text"] != body || raw["textMode"] != "document" || raw["nextTextOffset"] != float64(next) || raw["truncated"] != true {
			t.Fatalf("lost document page: %v", raw)
		}
		for _, view := range []string{ModelResultContent(name, true, res.Content, "turn", "read", true), MCPResultPreview(res, ResultReference{"turn", "read"}, true)} {
			if !strings.Contains(view, `"id":"tab_created_1"`) || !strings.HasSuffix(view, "\nPage text:\n"+body) ||
				strings.Contains(view, "sessionID") || strings.Count(view, "新帖") != 1 {
				t.Fatalf("unexpected %s model view: %s", name, view)
			}
		}
	}
	opts := browser.ObserveOptions{Include: "text", TextMode: "document", MainOnly: true, LinkFilter: "/status/", MaxTextChars: next}
	filters := `"readText":true,"mainOnly":true,"linkFilter":"/status/","maxTextChars":` + strconv.Itoa(next)
	read(BrowserOpen, `{"url":"https://feed.example/",`+filters+`}`, opts)
	fake.waitFrameID = "current"
	opts.WindowID, opts.FrameID = "popup", "current"
	fake.observation.WindowID, fake.observation.FrameID = opts.WindowID, opts.FrameID
	read(BrowserWait, `{"tabID":"tab_created_1","windowID":"popup","frameID":"previous","condition":"visible","selector":"article",`+filters+`}`, opts)
	if fake.createdTabs != 1 || fake.waitInput.FrameID != "previous" || fake.waitInput.TabID != "tab_created_1" {
		t.Fatalf("wrong wait target: %+v", fake.waitInput)
	}
}

func TestBuiltinBrowserDocumentReadRequiresValidRequestAndMatch(t *testing.T) {
	fake := &fakeToolBrowser{}
	runner := NewBuiltinRunner(WithBrowser(fake))
	for _, test := range []struct{ name, args string }{
		{BrowserOpen, `{"url":"https://feed.example/","mainOnly":true}`},
		{BrowserWait, `{"tabID":"tab","condition":"text","text":"Ready","linkFilter":"*"}`},
		{BrowserWait, `{"tabID":"tab","condition":"newWindow","knownIDs":[],"readText":true}`},
		{BrowserWait, `{"tabID":"tab","condition":"newTab","knownIDs":[],"readText":true}`},
	} {
		res := runner.Call(context.Background(), Call{SessionID: "s", Name: test.name, Args: json.RawMessage(test.args)})
		if res.Ok || decodeToolResult(t, res)["reason"] != "invalid_arguments" || fake.createdTabs != 0 || fake.waitInput.Condition != "" {
			t.Fatalf("bad options should fail before opening or waiting: %+v", res)
		}
	}
	fake.actionError = context.DeadlineExceeded
	res := runner.Call(context.Background(), Call{SessionID: "s", Name: BrowserWait, Args: json.RawMessage(`{"tabID":"tab","condition":"text","text":"Ready","readText":true}`)})
	if res.Ok || decodeToolResult(t, res)["reason"] != "browser_operation_cancelled" || fake.observeOptions.Include != "" {
		t.Fatalf("failed wait must not read text: %+v", res)
	}
}

func (f *fakeToolBrowser) Close() error { return nil }

func (f *fakeToolBrowser) Select(context.Context, string, string, browser.SelectInput) (browser.ActionResult, error) {
	return browser.ActionResult{Action: "select"}, nil
}

func (f *fakeToolBrowser) PressKey(_ context.Context, _, tabID string, in browser.KeyInput) (browser.ActionResult, error) {
	in.TabID = tabID
	f.keyInput = in
	return browser.ActionResult{Action: "press-key", Result: map[string]any{"delivered": true, "effect": "unverified"}}, f.actionError
}

func (f *fakeToolBrowser) Wait(_ context.Context, _, tabID string, in browser.WaitInput) (browser.ActionResult, error) {
	in.TabID = tabID
	f.waitInput = in
	result := map[string]any{"matched": true}
	if f.waitFrameID != "" {
		result["frameID"] = f.waitFrameID
	}
	return browser.ActionResult{Action: "wait", Result: result}, f.actionError
}

func TestBuiltinBrowserKeyAndWait(t *testing.T) {
	fake := &fakeToolBrowser{}
	runner := NewBuiltinRunner(WithBrowser(fake))
	key := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserPressKey, Args: json.RawMessage(`{"tabID":"tab","selector":"#input","key":"Enter","modifiers":["Shift"]}`)})
	if !key.Ok || fake.keyInput.Key != "Enter" || fake.keyInput.TabID != "tab" || len(fake.keyInput.Modifiers) != 1 {
		t.Fatalf("key input lost: %+v %+v", key, fake.keyInput)
	}
	batch := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserPressKey, Args: json.RawMessage(`{"tabID":"tab","selector":"#canvas","sequence":[{"key":"Backspace","repeat":5},{"text":"dual"},{"key":"Tab","modifiers":["Shift"]}]}`)})
	steps := fake.keyInput.Sequence
	if !batch.Ok || fake.keyInput.Selector != "#canvas" || len(steps) != 3 || steps[0].Key != "Backspace" || steps[0].Repeat == nil || *steps[0].Repeat != 5 || steps[1].Text != "dual" || steps[2].Key != "Tab" || len(steps[2].Modifiers) != 1 || steps[2].Modifiers[0] != "Shift" {
		t.Fatalf("key sequence lost: %+v %+v", batch, fake.keyInput)
	}
	bad := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserPressKey, Args: json.RawMessage(`{"tabID":"tab","key":"ArrowDown","repeat":1.5}`)})
	if bad.Ok || decodeToolResult(t, bad)["reason"] != "invalid_arguments" || fake.keyInput.Selector != "#canvas" {
		t.Fatal("fractional repeat must fail before dispatch")
	}
	wait := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserWait, Args: json.RawMessage(`{"tabID":"tab","condition":"text","text":"Saved","timeoutMs":500}`)})
	if !wait.Ok || fake.waitInput.Condition != "text" || fake.waitInput.Text != "Saved" || fake.waitInput.TimeoutMS == nil || *fake.waitInput.TimeoutMS != 500 {
		t.Fatalf("wait input lost: %+v %+v", wait, fake.waitInput)
	}
	if fake.observeOptions.Include != "" || wait.SummaryKind != SummaryReturnedFields {
		t.Fatal("wait should only read text on request")
	}
	for _, condition := range []string{"enabled", "disabled", "checked", "unchecked", "expanded", "collapsed", "value", "valueChanged"} {
		args := map[string]any{"tabID": "tab", "selector": "#field", "condition": condition}
		if condition == "value" || condition == "valueChanged" {
			args["value"] = ""
		}
		raw, _ := json.Marshal(args)
		res := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserWait, Args: raw})
		if !res.Ok || fake.waitInput.Condition != condition || fake.waitInput.Selector != "#field" {
			t.Fatalf("new condition rejected or lost: %+v %+v", res, fake.waitInput)
		}
		if _, exists := args["value"]; exists && (fake.waitInput.Value == nil || *fake.waitInput.Value != "") {
			t.Fatalf("empty value lost: %+v", fake.waitInput)
		}
	}
	fake.actionError = context.Canceled
	cancelled := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserPressKey, Args: json.RawMessage(`{"tabID":"tab","key":"Enter"}`)})
	if cancelled.Ok || !strings.Contains(cancelled.Content, "browser_operation_cancelled") || !strings.Contains(cancelled.Content, "observe before retrying") {
		t.Fatalf("cancellation was misreported: %+v", cancelled)
	}
}

func (f *fakeToolBrowser) CloseWindow(_ context.Context, _ string, tabID, windowID string) error {
	f.closedWindow = windowID
	f.closedWindowTab = tabID
	return f.actionError
}

func TestBuiltinBrowserFrameAndPopupTargets(t *testing.T) {
	fake := &fakeToolBrowser{}
	runner := NewBuiltinRunner(WithBrowser(fake))
	observed := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserObserve, Args: json.RawMessage(`{"tabID":"tab","windowID":"popup","frameID":"frame"}`)})
	if !observed.Ok || fake.observeOptions.FrameID != "frame" || fake.observeOptions.WindowID != "popup" {
		t.Fatalf("target lost: %+v %+v", observed, fake.observeOptions)
	}
	key := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserPressKey, Args: json.RawMessage(`{"tabID":"tab","windowID":"popup","frameID":"frame","key":"Enter"}`)})
	if !key.Ok || fake.keyInput.FrameID != "frame" || fake.keyInput.WindowID != "popup" {
		t.Fatalf("target lost: %+v %+v", key, fake.keyInput)
	}
	closed := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserClose, Args: json.RawMessage(`{"tabID":"tab","windowID":"popup"}`)})
	if !closed.Ok || fake.closedWindow != "popup" || fake.closedWindowTab != "tab" || fake.closedSession != "" || len(fake.releasedTabIDs) != 0 {
		t.Fatalf("popup close affected parent: %+v %+v", closed, fake)
	}
	fake.actionError = context.Canceled
	failed := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserClose, Args: json.RawMessage(`{"tabID":"tab","windowID":"popup"}`)})
	if failed.Ok {
		t.Fatalf("failed popup close reported success: %+v", failed)
	}
}

func (f *fakeToolBrowser) Hover(_ context.Context, sessionID, tabID string, in browser.HoverInput) (browser.ActionResult, error) {
	f.hoverInput = in
	return browser.ActionResult{Tab: browser.TabSnapshot{ID: tabID, SessionID: sessionID}, Action: "hover"}, f.actionError
}

func TestBuiltinBrowserHoverAndNewTargets(t *testing.T) {
	fake := &fakeToolBrowser{}
	runner := NewBuiltinRunner(WithBrowser(fake))
	res := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserHover, Args: json.RawMessage(`{"tabID":"tab","frameID":"frame","windowID":"popup","selector":"#menu"}`)})
	if !res.Ok || fake.hoverInput.FrameID != "frame" || fake.hoverInput.WindowID != "popup" || fake.hoverInput.Selector != "#menu" {
		t.Fatalf("hover target lost: %+v %+v", res, fake.hoverInput)
	}
	for _, condition := range []string{"newTab", "newWindow"} {
		args, _ := json.Marshal(map[string]any{"tabID": "tab", "condition": condition, "knownIDs": []string{}})
		waited := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserWait, Args: args})
		if !waited.Ok || fake.waitInput.KnownIDs == nil || len(*fake.waitInput.KnownIDs) != 0 || fake.waitInput.Condition != condition {
			t.Fatalf("empty baseline lost: %+v %+v", waited, fake.waitInput)
		}
	}
	fake.actionError = context.Canceled
	cancelled := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserHover, Args: json.RawMessage(`{"tabID":"tab","selector":"#menu"}`)})
	if cancelled.Ok || !strings.Contains(cancelled.Content, "browser_operation_cancelled") {
		t.Fatalf("hover cancellation lost: %+v", cancelled)
	}
}

func (f *fakeToolBrowser) Dialog(_ context.Context, sessionID, tabID string, in browser.DialogInput) (browser.ActionResult, error) {
	f.dialogInput = in
	return browser.ActionResult{Tab: browser.TabSnapshot{ID: tabID, SessionID: sessionID}, Action: "dialog"}, f.actionError
}

func TestBuiltinBrowserDialogDispatch(t *testing.T) {
	fake := &fakeToolBrowser{}
	runner := NewBuiltinRunner(WithBrowser(fake))
	res := runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserDialog, Args: json.RawMessage(`{"tabID":"tab","windowID":"popup","action":"respond","dialogID":"dialog","accept":true,"promptText":""}`)})
	if !res.Ok || fake.dialogInput.WindowID != "popup" || fake.dialogInput.DialogID != "dialog" || fake.dialogInput.Accept == nil || !*fake.dialogInput.Accept || fake.dialogInput.PromptText == nil || *fake.dialogInput.PromptText != "" {
		t.Fatalf("dialog response lost: %+v %+v", res, fake.dialogInput)
	}
	fake.actionError = context.Canceled
	res = runner.Call(context.Background(), Call{SessionID: "session", Name: BrowserDialog, Args: json.RawMessage(`{"tabID":"tab","action":"inspect"}`)})
	if res.Ok {
		t.Fatalf("cancelled dialog reported success: %+v", res)
	}
}

func (f *fakeToolBrowser) Drag(_ context.Context, sessionID, tabID string, in browser.DragInput) (browser.ActionResult, error) {
	f.dragInput = in
	return browser.ActionResult{Tab: browser.TabSnapshot{ID: tabID, SessionID: sessionID}, Action: "drag"}, f.actionError
}

func TestBuiltinBrowserDragDispatch(t *testing.T) {
	fake := &fakeToolBrowser{}
	runner := NewBuiltinRunner(WithBrowser(fake))
	call := Call{SessionID: "session", Name: BrowserDrag, Args: json.RawMessage(`{"tabID":"tab","frameID":"frame","windowID":"popup","source":{"selector":"pudding-ref:start"},"target":{"selector":"pudding-ref:end"},"durationMs":600}`)}
	result := runner.Call(context.Background(), call)
	if !result.Ok || fake.dragInput.FrameID != "frame" || fake.dragInput.WindowID != "popup" || fake.dragInput.Source.Selector != "pudding-ref:start" || fake.dragInput.Target.Selector != "pudding-ref:end" || (fake.dragInput.DurationMS == nil || *fake.dragInput.DurationMS != 600) {
		t.Fatalf("drag lost: %+v %+v", result, fake.dragInput)
	}
	fake.actionError = context.Canceled
	if result = runner.Call(context.Background(), call); result.Ok || !strings.Contains(result.Content, "browser_operation_cancelled") {
		t.Fatalf("cancel lost: %+v", result)
	}
}

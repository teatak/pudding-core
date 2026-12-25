package browser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestElectronBridgeServiceOpenListAndRelease(t *testing.T) {
	const token = "bridge-token"
	tabsBySession := map[string][]electronBridgeSnapshot{}
	var closedTabID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var req electronBridgeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json body"}`, http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/browser/tabs/list":
			writeElectronBridgeTestJSON(w, electronBridgeTabsResponse{Tabs: tabsBySession[req.SessionID], ProcessMode: "webview"})
		case "/browser/tabs/open":
			if req.SessionID == "" || req.TabID == "" || req.URL != "https://example.com" {
				t.Fatalf("unexpected open request: %+v", req)
			}
			tab := electronBridgeSnapshot{
				SessionID: req.SessionID,
				TabID:     req.TabID,
				Status:    "detached",
				URL:       req.URL,
				Title:     "Example",
				RuntimeID: "webContents:1",
			}
			tabsBySession[req.SessionID] = []electronBridgeSnapshot{tab}
			writeElectronBridgeTestJSON(w, tab)
		case "/browser/tabs/close":
			closedTabID = req.TabID
			writeElectronBridgeTestJSON(w, map[string]bool{"ok": true})
		default:
			http.Error(w, `{"error":"browser bridge route not found"}`, http.StatusNotFound)
		}
	}))
	defer server.Close()

	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	tab, err := service.Open(context.Background(), "sess_a", "", "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	if tab.SessionID != "sess_a" || tab.ID == "" || tab.URL != "https://example.com" || tab.Mode != "webview" {
		t.Fatalf("unexpected tab snapshot: %+v", tab)
	}
	tabs, err := service.ListTabs(context.Background(), "sess_a")
	if err != nil {
		t.Fatal(err)
	}
	if len(tabs) != 1 || tabs[0].ID != tab.ID {
		t.Fatalf("unexpected tabs: %+v", tabs)
	}
	if err := service.ReleaseTab(context.Background(), "sess_a", tab.ID); err != nil {
		t.Fatal(err)
	}
	if closedTabID != tab.ID {
		t.Fatalf("expected closed tab %q, got %q", tab.ID, closedTabID)
	}
}

func TestElectronBridgeServiceCreateTabReservesNativeSlot(t *testing.T) {
	var created electronBridgeRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/browser/tabs/create" {
			t.Fatalf("unexpected bridge path: %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
			t.Fatal(err)
		}
		writeElectronBridgeTestJSON(w, electronBridgeSnapshot{
			SessionID: created.SessionID,
			TabID:     created.TabID,
			Status:    "pending",
			URL:       created.URL,
		})
	}))
	defer server.Close()

	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	tab, err := service.CreateTab(context.Background(), "sess_blank")
	if err != nil {
		t.Fatal(err)
	}
	if created.SessionID != "sess_blank" || created.TabID != tab.ID || created.URL != "about:blank" {
		t.Fatalf("unexpected create request: %+v", created)
	}
	if tab.SessionID != "sess_blank" || tab.ID == "" || tab.URL != "about:blank" || tab.Title != "" {
		t.Fatalf("unexpected blank tab metadata: %+v", tab)
	}
}

func TestElectronBridgeServiceOpenNewTabUsesSingleOpenRequest(t *testing.T) {
	var opened electronBridgeRequest
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path != "/browser/tabs/open" {
			t.Fatalf("unexpected bridge path: %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&opened); err != nil {
			t.Fatal(err)
		}
		writeElectronBridgeTestJSON(w, electronBridgeSnapshot{
			SessionID: opened.SessionID,
			TabID:     opened.TabID,
			Status:    "detached",
			URL:       opened.URL,
			Title:     "Example",
			RuntimeID: "webContents:3",
		})
	}))
	defer server.Close()

	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	tab, err := service.OpenNewTab(context.Background(), "sess_new", "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != "/browser/tabs/open" {
		t.Fatalf("new tab should use one atomic open request, got %v", paths)
	}
	if opened.SessionID != "sess_new" || opened.TabID == "" || opened.URL != "https://example.com" {
		t.Fatalf("unexpected open request: %+v", opened)
	}
	if tab.ID != opened.TabID || tab.URL != opened.URL || tab.OpenID == "" || tab.OpenID != opened.OpenID {
		t.Fatalf("unexpected opened tab: %+v", tab)
	}
}

func TestElectronBridgeOpenRollbackCarriesPrivateIdentity(t *testing.T) {
	for _, newTab := range []bool{false, true} {
		t.Run(strconv.FormatBool(newTab), func(t *testing.T) {
			var opened, discarded electronBridgeRequest
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/browser/tabs/open":
					if err := json.NewDecoder(r.Body).Decode(&opened); err != nil {
						t.Error(err)
					}
					writeElectronBridgeTestJSON(w, electronBridgeSnapshot{SessionID: opened.SessionID, TabID: opened.TabID, URL: opened.URL})
				case "/browser/tabs/discard-open":
					if err := json.NewDecoder(r.Body).Decode(&discarded); err != nil {
						t.Error(err)
					}
					writeElectronBridgeTestJSON(w, map[string]bool{"discarded": true})
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
			if err != nil {
				t.Fatal(err)
			}
			var tab TabSnapshot
			if newTab {
				tab, err = service.OpenNewTab(context.Background(), "session", "https://example.com/")
			} else {
				tab, err = service.Open(context.Background(), "session", "tab", "https://example.com/")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := service.DiscardOpen(context.Background(), "session", tab); err != nil {
				t.Fatal(err)
			}
			if opened.OpenID == "" || discarded.OpenID != opened.OpenID || discarded.SessionID != opened.SessionID || discarded.TabID != opened.TabID {
				t.Fatalf("rollback identity lost: open=%+v discard=%+v", opened, discarded)
			}
			data, err := json.Marshal(tab)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), opened.OpenID) {
				t.Fatal("internal open identity leaked into public snapshot")
			}
		})
	}
}

func TestElectronBridgeServiceRecoverEnsuresWithoutAutomation(t *testing.T) {
	var ensured electronBridgeRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/browser/tabs/ensure" {
			t.Fatalf("recovery must not use the automation open path: %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&ensured); err != nil {
			t.Fatal(err)
		}
		writeElectronBridgeTestJSON(w, electronBridgeSnapshot{
			SessionID: ensured.SessionID,
			TabID:     ensured.TabID,
			Status:    "detached",
			URL:       ensured.URL,
			Title:     "Restored",
			RuntimeID: "webContents:4",
		})
	}))
	defer server.Close()

	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	tab, err := service.Recover(context.Background(), "sess_restore", RecoverHint{
		TabID: "tab_restore",
		URL:   "https://restore.example/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ensured.SessionID != "sess_restore" || ensured.TabID != "tab_restore" || ensured.URL != "https://restore.example/" {
		t.Fatalf("unexpected ensure request: %+v", ensured)
	}
	if ensured.Activate == nil || *ensured.Activate {
		t.Fatalf("recovery must keep the restored tab in the background: %+v", ensured)
	}
	if tab.SessionID != ensured.SessionID || tab.ID != ensured.TabID || tab.URL != ensured.URL {
		t.Fatalf("unexpected restored tab: %+v", tab)
	}
}

func TestElectronBridgeServiceListTabsFiltersLostAndCrossSessionSnapshots(t *testing.T) {
	const token = "bridge-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var req electronBridgeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json body"}`, http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/browser/tabs/list" || req.SessionID != "sess_a" {
			t.Fatalf("unexpected request path=%s req=%+v", r.URL.Path, req)
		}
		writeElectronBridgeTestJSON(w, electronBridgeTabsResponse{Tabs: []electronBridgeSnapshot{
			{SessionID: "sess_a", TabID: "tab_live", Status: "detached", URL: "https://a.example/", Title: "A", RuntimeID: "webContents:1"},
			{SessionID: "sess_a", TabID: "tab_lost", Status: "lost", URL: "https://lost.example/", Title: "Lost", RuntimeID: "webContents:2"},
			{SessionID: "sess_b", TabID: "tab_wrong", Status: "detached", URL: "https://b.example/", Title: "B", RuntimeID: "webContents:3"},
		}})
	}))
	defer server.Close()

	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	tabs, err := service.ListTabs(context.Background(), "sess_a")
	if err != nil {
		t.Fatal(err)
	}
	if len(tabs) != 1 || tabs[0].ID != "tab_live" || tabs[0].SessionID != "sess_a" {
		t.Fatalf("unexpected filtered tabs: %+v", tabs)
	}
}

func TestElectronBridgeServiceMapsMissingTab(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"browser tab not found"}`))
	}))
	defer server.Close()

	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	err = service.ReleaseTab(context.Background(), "sess_a", "tab_missing")
	if !errors.Is(err, ErrTabNotFound) {
		t.Fatalf("expected ErrTabNotFound, got %v", err)
	}
}

func TestElectronBridgeServicePreservesStructuredOperationErrors(t *testing.T) {
	type operationErrorCase struct {
		name      string
		status    int
		body      string
		code      string
		retryable bool
		cause     error
	}
	tests := []operationErrorCase{
		{
			name:   "element failure is not a missing tab",
			status: http.StatusUnprocessableEntity,
			body:   `{"error":"target element not found","code":"element_not_found","retryable":false}`,
			code:   "element_not_found",
		},
		{
			name:   "project file scope is preserved",
			status: http.StatusForbidden,
			body:   `{"error":"file URL is outside the session project","code":"file_url_not_allowed","retryable":false}`,
			code:   "file_url_not_allowed",
			cause:  ErrFileURLNotAllowed,
		},
		{
			name:   "persistent webview limit is preserved",
			status: http.StatusTooManyRequests,
			body:   `{"error":"browser tab limit reached","code":"browser_tab_limit_reached","retryable":false}`,
			code:   "browser_tab_limit_reached",
			cause:  ErrTabLimit,
		},
		{
			name:      "webview readiness is retryable",
			status:    http.StatusServiceUnavailable,
			body:      `{"error":"browser_webview_not_ready","code":"browser_webview_not_ready","retryable":true}`,
			code:      "browser_webview_not_ready",
			retryable: true,
			cause:     ErrUnavailable,
		},
	}
	for _, code := range []string{"browser_screenshot_prepare_timeout", "browser_screenshot_prepare_failed", "browser_screenshot_capture_failed"} {
		tests = append(tests, operationErrorCase{name: code, status: http.StatusServiceUnavailable,
			body: `{"error":"screenshot stage failed","code":"` + code + `","retryable":true}`,
			code: code, retryable: true, cause: ErrUnavailable})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.Click(context.Background(), "sess_a", "tab_a", ClickInput{Selector: "#missing"})
			if err == nil || ErrorCode(err) != tt.code || ErrorRetryable(err) != tt.retryable {
				t.Fatalf("unexpected structured error: err=%v code=%q retryable=%v", err, ErrorCode(err), ErrorRetryable(err))
			}
			if tt.cause != nil && !errors.Is(err, tt.cause) {
				t.Fatalf("expected cause %v, got %v", tt.cause, err)
			}
			if tt.cause == nil && errors.Is(err, ErrTabNotFound) {
				t.Fatalf("element failure must not map to ErrTabNotFound: %v", err)
			}
		})
	}
}

func TestElectronBridgeServiceToolEndpoints(t *testing.T) {
	const token = "bridge-token"
	tab := electronBridgeSnapshot{
		SessionID: "sess_a",
		TabID:     "tab_a",
		Status:    "detached",
		URL:       "https://example.com",
		Title:     "Example",
		RuntimeID: "webContents:1",
	}
	paths := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid json body"}`, http.StatusBadRequest)
			return
		}
		if req["sessionID"] != "sess_a" || req["tabID"] != "tab_a" {
			t.Fatalf("unexpected request for %s: %+v", r.URL.Path, req)
		}
		paths[r.URL.Path] = true
		switch r.URL.Path {
		case "/browser/tabs/list":
			writeElectronBridgeTestJSON(w, electronBridgeTabsResponse{Tabs: []electronBridgeSnapshot{tab}})
		case "/browser/tabs/observe":
			if req["include"] != "both" || req["query"] != "Record" || req["linkFilter"] != "/status/" || req["mainOnly"] != true || req["wholeBlock"] != true {
				t.Fatalf("lost observe filters: %+v", req)
			}
			if req["maxTextChars"] != float64(123) || req["maxElements"] != float64(4) || req["offset"] != float64(100) || req["textMode"] != "viewport" || req["textOffset"] != float64(300) || req["optionOffset"] != float64(0) {
				t.Fatalf("unexpected observe request: %+v", req)
			}
			first, next, nextText := 100, 104, 305
			start, nextOption := 0, 50
			writeElectronBridgeTestJSON(w, electronBridgeObserveResponse{
				Tab:               tab,
				Include:           "both",
				Query:             "Record",
				LinkFilter:        "/status/",
				MainOnly:          true,
				WholeBlock:        true,
				Title:             "Example",
				URL:               "https://example.com",
				ReadyState:        "complete",
				Viewport:          Viewport{Width: 800, Height: 600, DevicePixelRatio: 2, ScrollY: 120},
				Text:              "hello",
				TextChars:         400,
				TextMode:          "viewport",
				TextOffset:        300,
				NextTextOffset:    &nextText,
				Truncated:         true,
				Elements:          []ObservedElement{{Index: first, Ref: "pudding-ref:test:1", Tag: "select", Text: "Region", OptionOffset: &start, NextOptionOffset: &nextOption, Bounds: Bounds{X: 30, Y: 40, Width: 100, Height: 25}}},
				ControlTree:       []ControlTreeNode{{Role: "listitem", Name: "Record"}, {Depth: 1, ElementIndex: &first}},
				UnavailableFrames: []string{"https://frame.example.com"},
				TotalElements:     125,
				NextOffset:        &next,
			})
		case "/browser/tabs/screenshot":
			if req["fullPage"] != nil {
				t.Fatalf("unexpected screenshot request: %+v", req)
			}
			writeElectronBridgeTestJSON(w, electronBridgeScreenshotResponse{
				Tab:           tab,
				MIME:          "image/png",
				DataBase64:    "iVBORw0KGgo=",
				Size:          8,
				Width:         1,
				Height:        1,
				CaptureBounds: Bounds{Width: 800, Height: 600},
			})
		case "/browser/tabs/click":
			if req["selector"] != "#go" || req["method"] != "pointer" {
				t.Fatalf("unexpected click request: %+v", req)
			}
			writeElectronBridgeTestJSON(w, electronBridgeActionResponse{
				Tab:    tab,
				Action: "click",
				Result: map[string]any{"ok": true},
			})
		case "/browser/tabs/type":
			if req["selector"] != "#q" || req["text"] != "hello" || req["clear"] != true {
				t.Fatalf("unexpected type request: %+v", req)
			}
			writeElectronBridgeTestJSON(w, electronBridgeActionResponse{
				Tab:    tab,
				Action: "type",
				Result: map[string]any{"textLength": 5},
			})
		case "/browser/tabs/scroll":
			if req["deltaY"] != float64(600) {
				t.Fatalf("unexpected scroll request: %+v", req)
			}
			result := map[string]any{"ok": true}
			if req["readText"] == true {
				if req["linkFilter"] != "/status/" || req["mainOnly"] != true || req["maxTextChars"] != float64(10) || req["skipOverlap"] != true {
					t.Fatalf("lost scroll filters: %+v", req)
				}
				result["text"], result["nextTextOffset"] = "First post", 10
			}
			writeElectronBridgeTestJSON(w, electronBridgeActionResponse{
				Tab:    tab,
				Action: "scroll",
				Result: result,
			})
		default:
			http.Error(w, `{"error":"browser bridge route not found"}`, http.StatusNotFound)
		}
	}))
	defer server.Close()

	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	start := 0
	opts := ObserveOptions{Include: "both", Query: "Record", LinkFilter: "/status/", MainOnly: true, WholeBlock: true, MaxTextChars: 123, MaxElements: 4, Offset: 100, TextMode: "viewport", TextOffset: 300, OptionOffset: &start}
	if got, err := service.Observe(context.Background(), "sess_a", "tab_a", opts); err != nil || got.Text != "hello" || len(got.UnavailableFrames) != 1 || got.UnavailableFrames[0] != "https://frame.example.com" || len(got.Elements) != 1 || got.Viewport.ScrollY != 120 || got.Viewport.DevicePixelRatio != 2 || got.Elements[0].Ref != "pudding-ref:test:1" || got.Elements[0].Bounds.X != 30 || got.TotalElements != 125 || got.NextOffset == nil || *got.NextOffset != 104 {
		t.Fatalf("unexpected observe result: got=%+v err=%v", got, err)
	} else if got.Include != "both" || got.Query != "Record" || got.LinkFilter != opts.LinkFilter || !got.MainOnly || !got.WholeBlock {
		t.Fatalf("lost observation filters: %+v", got)
	} else if got.TextMode != "viewport" || got.TextOffset != 300 || got.NextTextOffset == nil || *got.NextTextOffset != 305 || got.TextChars != 400 || !got.Truncated {
		t.Fatalf("lost text pagination: %+v", got)
	} else if got.Elements[0].OptionOffset == nil || *got.Elements[0].OptionOffset != 0 || got.Elements[0].NextOptionOffset == nil || *got.Elements[0].NextOptionOffset != 50 {
		t.Fatalf("lost option pagination: %+v", got.Elements[0])
	} else if len(got.ControlTree) != 2 || got.ControlTree[0].Name != "Record" || got.ControlTree[1].ElementIndex == nil || *got.ControlTree[1].ElementIndex != got.Elements[0].Index {
		t.Fatalf("lost the observed control's context: %+v", got.ControlTree)
	}
	if got, err := service.Screenshot(context.Background(), "sess_a", "tab_a", ScreenshotOptions{}); err != nil || got.MIME != "image/png" || got.Width != 1 || got.CaptureBounds.Y != 0 {
		t.Fatalf("unexpected screenshot result: got=%+v err=%v", got, err)
	}
	if got, err := service.Click(context.Background(), "sess_a", "tab_a", ClickInput{Selector: "#go", Method: "pointer"}); err != nil || got.Action != "click" {
		t.Fatalf("unexpected click result: got=%+v err=%v", got, err)
	}
	if got, err := service.Type(context.Background(), "sess_a", "tab_a", TypeInput{Selector: "#q", Text: "hello", Clear: true}); err != nil || got.Action != "type" {
		t.Fatalf("unexpected type result: got=%+v err=%v", got, err)
	}
	if got, err := service.Scroll(context.Background(), "sess_a", "tab_a", ScrollInput{}); err != nil || got.Action != "scroll" {
		t.Fatalf("unexpected scroll result: got=%+v err=%v", got, err)
	}
	read := ScrollInput{SkipOverlap: true, TextReadOptions: TextReadOptions{ReadText: true, MainOnly: true, LinkFilter: "/status/", MaxTextChars: 10}}
	if got, err := service.Scroll(context.Background(), "sess_a", "tab_a", read); err != nil || got.Result["text"] != "First post" || got.Result["nextTextOffset"] != float64(10) {
		t.Fatalf("lost scroll text or cursor: got=%+v err=%v", got, err)
	}
	for _, path := range []string{"/browser/tabs/observe", "/browser/tabs/screenshot", "/browser/tabs/click", "/browser/tabs/type", "/browser/tabs/scroll"} {
		if !paths[path] {
			t.Fatalf("expected request to %s", path)
		}
	}
}

func TestElectronBridgeServiceRevokesFileAccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/browser/session/revoke-file-access" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		var req electronBridgeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req.SessionID != "sess_revoke" {
			t.Fatalf("unexpected request: %+v", req)
		}
		writeElectronBridgeTestJSON(w, electronBridgeRevokeFileAccessResponse{ClosedTabIDs: []string{"tab_file"}})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := service.RevokeFileAccess(context.Background(), "sess_revoke")
	if err != nil || len(closed) != 1 || closed[0] != "tab_file" {
		t.Fatalf("closed=%v err=%v", closed, err)
	}
}

func writeElectronBridgeTestJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil && !strings.Contains(err.Error(), "broken pipe") {
		panic(err)
	}
}

func TestElectronBridgeFormActionsPreserveInputsAndObservation(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, body)
		if r.URL.Path == "/browser/tabs/observe" {
			_, _ = w.Write([]byte(`{"elements":[{"tag":"input","accessibleName":"Account","placeholder":"name","checked":false,"expanded":false,"readOnly":false,"value":"","valueTruncated":true,"indeterminate":true}]}`))
			return
		}
		writeElectronBridgeTestJSON(w, electronBridgeActionResponse{Result: map[string]any{"delivered": true, "effect": "unverified"}})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	value := ""
	if _, err := service.Select(ctx, "session", "tab", SelectInput{Selector: "pudding-ref:select", Value: &value}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Type(ctx, "session", "tab", TypeInput{Selector: "pudding-ref:input", Text: "", Clear: true, Commit: true}); err != nil {
		t.Fatal(err)
	}
	x, y := 10.0, 20.0
	if _, err := service.Click(ctx, "session", "tab", ClickInput{X: &x, Y: &y, ObservationID: "capture"}); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 3 || bodies[0]["value"] != "" || bodies[0]["label"] != nil || bodies[0]["sessionID"] != "session" || bodies[0]["tabID"] != "tab" || bodies[1]["commit"] != true || bodies[1]["clear"] != true || bodies[2]["observationID"] != "capture" {
		t.Fatalf("lost action fields: %+v", bodies)
	}
	for _, in := range []SelectInput{{Selector: "#s"}, {Selector: "#s", Value: &value, Label: &value}, {Value: &value}} {
		if _, err := service.Select(ctx, "session", "tab", in); err == nil {
			t.Errorf("accepted invalid selection: %+v", in)
		}
	}
	if len(bodies) != 3 {
		t.Fatal("invalid selection reached the bridge")
	}
	forms, err := service.Observe(ctx, "session", "tab", ObserveOptions{})
	if err != nil || len(forms.Elements) != 1 {
		t.Fatalf("observation failed: %+v %v", forms, err)
	}
	field := forms.Elements[0]
	if field.AccessibleName != "Account" || field.Placeholder != "name" || field.Checked == nil || *field.Checked || field.Expanded == nil || *field.Expanded || field.ReadOnly == nil || *field.ReadOnly || field.Value == nil || *field.Value != "" || !field.ValueTruncated || !field.Indeterminate {
		t.Fatalf("form metadata lost during decoding: %+v", field)
	}
	observed := (electronBridgeObserveResponse{ObservationID: "observed", CoordinateSpace: "viewport_css_pixels"}).result()
	shot := (electronBridgeScreenshotResponse{ObservationID: "captured"}).result()
	if observed.ObservationID != "observed" || observed.CoordinateSpace != "viewport_css_pixels" || shot.ObservationID != "captured" {
		t.Fatal("lost observation metadata")
	}
}

func TestElectronBridgeKeyboardAndWaitContracts(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		paths = append(paths, r.URL.Path)
		bodies = append(bodies, body)
		if r.URL.Path == "/browser/tabs/wait" && body["text"] == "missing" {
			w.WriteHeader(http.StatusRequestTimeout)
			writeElectronBridgeTestJSON(w, map[string]any{"error": "browser wait timed out: text", "code": "browser_wait_timeout", "retryable": false})
			return
		}
		writeElectronBridgeTestJSON(w, electronBridgeActionResponse{Result: map[string]any{"matched": true, "delivered": true}})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := service.PressKey(context.Background(), "session", "", KeyInput{TabID: "tab", Selector: "#input", Key: "Tab", Modifiers: []string{"Shift"}})
	if err != nil || key.Action != "press-key" {
		t.Fatalf("key action: %+v %v", key, err)
	}
	timeoutMS := 750
	wait, err := service.Wait(context.Background(), "session", "tab", WaitInput{Condition: "text", Selector: "#result", Text: "Saved", TimeoutMS: &timeoutMS})
	if err != nil || wait.Action != "wait" || wait.Result["matched"] != true {
		t.Fatalf("wait action: %+v %v", wait, err)
	}
	if paths[0] != "/browser/tabs/press-key" || paths[1] != "/browser/tabs/wait" || bodies[0]["sessionID"] != "session" || bodies[0]["tabID"] != "tab" || bodies[0]["key"] != "Tab" || bodies[0]["modifiers"].([]any)[0] != "Shift" || bodies[1]["timeoutMs"] != float64(750) || bodies[1]["text"] != "Saved" {
		t.Fatalf("lost wire fields: %v %+v", paths, bodies)
	}
	repeat := 5
	sequence := []KeyStep{{Key: "Backspace", Repeat: &repeat}, {Text: "dual"}}
	if _, err := service.PressKey(context.Background(), "session", "tab", KeyInput{FrameID: "child", Sequence: sequence}); err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 || paths[2] != "/browser/tabs/press-key" || bodies[2]["key"] != nil || bodies[2]["frameID"] != "child" {
		t.Fatalf("expected one frame-scoped sequence: %v %+v", paths, bodies)
	}
	if encoded, _ := json.Marshal(bodies[2]["sequence"]); string(encoded) != `[{"key":"Backspace","repeat":5},{"text":"dual"}]` {
		t.Fatalf("lost key steps: %s", encoded)
	}
	if _, err := service.PressKey(context.Background(), "session", "tab", KeyInput{Key: "ArrowDown", Repeat: &repeat}); err != nil || bodies[3]["repeat"] != float64(repeat) || bodies[3]["sequence"] != nil {
		t.Fatalf("lost single key repeat: %v %+v", err, bodies)
	}
	_, err = service.Wait(context.Background(), "session", "tab", WaitInput{Condition: "text", Text: "missing"})
	if ErrorCode(err) != "browser_wait_timeout" {
		t.Fatalf("lost timeout classification: %v", err)
	}
	for _, condition := range []string{"value", "valueChanged"} {
		empty := ""
		if _, err := service.Wait(context.Background(), "session", "tab", WaitInput{Condition: condition, Selector: "#value", Value: &empty}); err != nil {
			t.Fatal(err)
		}
		last := bodies[len(bodies)-1]
		if last["condition"] != condition || last["value"] != "" || last["selector"] != "#value" {
			t.Fatalf("empty form value lost: %+v", last)
		}
	}
}

func TestElectronBridgeCancellationReachesHost(t *testing.T) {
	received := make(chan struct{})
	disconnected := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		close(received)
		select {
		case <-r.Context().Done():
			close(disconnected)
		case <-time.After(3 * time.Second):
			t.Error("bridge request was not cancelled")
		}
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := service.PressKey(ctx, "session", "tab", KeyInput{Key: "Enter"}); result <- err }()
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach host")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	select {
	case <-disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not see disconnect")
	}
}

func TestElectronBridgeFrameAndPopupTargets(t *testing.T) {
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		request["path"] = r.URL.Path
		requests = append(requests, request)
		writeElectronBridgeTestJSON(w, map[string]any{
			"tab":     electronBridgeSnapshot{SessionID: "session", TabID: "tab"},
			"frameID": "frame", "windowID": "popup", "coordinateSpace": "frame_viewport_css_pixels",
			"frames":  []FrameInfo{{FrameID: "frame", URL: "https://cross.example", Main: false}},
			"windows": []WindowInfo{{WindowID: "popup", URL: "https://popup.example"}},
			"result":  map[string]any{"matched": true},
		})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	observed, err := service.Observe(ctx, "session", "tab", ObserveOptions{FrameID: "frame", WindowID: "popup"})
	if err != nil || observed.FrameID != "frame" || observed.WindowID != "popup" || len(observed.Frames) != 1 || len(observed.Windows) != 1 || observed.CoordinateSpace != "frame_viewport_css_pixels" {
		t.Fatalf("target metadata lost: %+v %v", observed, err)
	}
	actions := []func() error{
		func() error {
			_, err := service.Hover(ctx, "session", "tab", HoverInput{FrameID: "frame", WindowID: "popup", Selector: "#menu"})
			return err
		},

		func() error {
			_, e := service.Click(ctx, "session", "tab", ClickInput{FrameID: "frame", WindowID: "popup", Selector: "#go"})
			return e
		},
		func() error {
			_, e := service.Type(ctx, "session", "tab", TypeInput{FrameID: "frame", WindowID: "popup", Selector: "#q", Text: "hello"})
			return e
		},
		func() error {
			value := "yes"
			_, e := service.Select(ctx, "session", "tab", SelectInput{FrameID: "frame", WindowID: "popup", Selector: "select", Value: &value})
			return e
		},
		func() error {
			_, e := service.Scroll(ctx, "session", "tab", ScrollInput{FrameID: "frame", WindowID: "popup", DeltaY: 50})
			return e
		},
		func() error {
			_, e := service.PressKey(ctx, "session", "tab", KeyInput{FrameID: "frame", WindowID: "popup", Key: "Enter"})
			return e
		},
		func() error {
			_, e := service.Wait(ctx, "session", "tab", WaitInput{FrameID: "frame", WindowID: "popup", Condition: "text", Text: "done"})
			return e
		},
	}
	for _, action := range actions {
		if err := action(); err != nil {
			t.Fatal(err)
		}
	}
	for _, request := range requests {
		if request["frameID"] != "frame" || request["windowID"] != "popup" || request["sessionID"] != "session" || request["tabID"] != "tab" {
			t.Fatalf("target lost: %+v", request)
		}
	}
	shot, err := service.Screenshot(ctx, "session", "tab", ScreenshotOptions{WindowID: "popup"})
	if err != nil || shot.WindowID != "popup" {
		t.Fatalf("screenshot target lost: %+v %v", shot, err)
	}
	if err := service.CloseWindow(ctx, "session", "tab", "popup"); err != nil {
		t.Fatal(err)
	}
	for _, request := range requests[len(requests)-2:] {
		if request["windowID"] != "popup" || request["frameID"] != nil {
			t.Fatalf("unexpected window target: %+v", request)
		}
	}
	if err := service.CloseWindow(ctx, "session", "tab", ""); err == nil {
		t.Fatal("missing popup id must not close the parent")
	}
}

func TestElectronBridgeWaitPreservesEmptyTargetBaseline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		known, ok := request["knownIDs"].([]any)
		if !ok || len(known) != 0 || request["condition"] != "newWindow" {
			t.Errorf("baseline lost: %+v", request)
		}
		writeElectronBridgeTestJSON(w, map[string]any{"tab": electronBridgeSnapshot{SessionID: "session", TabID: "tab"}, "result": map[string]any{"matched": true, "targets": []map[string]any{{"tabID": "tab", "windowID": "new-popup"}}}})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	known := []string{}
	result, err := service.Wait(context.Background(), "session", "tab", WaitInput{Condition: "newWindow", KnownIDs: &known})
	if err != nil || result.Result["matched"] != true || len(result.Result["targets"].([]any)) != 1 {
		t.Fatalf("new target result lost: %+v %v", result, err)
	}
}

func TestElectronBridgeDialogPreservesFalseAndEmptyPrompt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/browser/tabs/dialog" {
			t.Errorf("unexpected route %s", r.URL.Path)
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request["windowID"] != "popup" || request["dialogID"] != "dialog" || (request["accept"] == true && request["promptText"] != "") || (request["accept"] == false && request["promptText"] != nil) {
			t.Errorf("response lost: %+v", request)
		}
		writeElectronBridgeTestJSON(w, map[string]any{"tab": electronBridgeSnapshot{SessionID: "session", TabID: "tab"}, "result": map[string]any{"responded": true}})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, accept := range []bool{false, true} {
		text := ""
		input := DialogInput{WindowID: "popup", Action: "respond", DialogID: "dialog", Accept: &accept}
		if accept {
			input.PromptText = &text
		}
		result, err := service.Dialog(context.Background(), "session", "tab", input)
		if err != nil || result.Result["responded"] != true {
			t.Fatalf("dialog result lost: %+v %v", result, err)
		}
	}
}

func TestElectronBridgeFileTransfersPreserveScopeAndPaths(t *testing.T) {
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		requests = append(requests, request)
		if r.URL.Path == "/browser/tabs/upload" {
			writeElectronBridgeTestJSON(w, electronBridgeActionResponse{Result: map[string]any{"delivered": true}})
			return
		}
		if r.URL.Path != "/browser/downloads" {
			t.Errorf("unexpected route %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"downloads":[{"id":"download","sessionID":"session","tabID":"closed","windowID":"popup","state":"completed","filename":"result.txt","path":"/downloads/unique/result.txt","receivedBytes":12,"totalBytes":12}]}`))
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	uploaded, err := service.Upload(context.Background(), "session", "tab", UploadInput{WindowID: "popup", FrameID: "frame", Selector: "pudding-ref:file", Files: []string{"/snapshot/file.txt"}})
	if err != nil || uploaded.Action != "upload" || uploaded.Result["delivered"] != true {
		t.Fatalf("upload result lost: %+v %v", uploaded, err)
	}
	empty := []string{}
	popup := "popup"
	result, err := service.Downloads(context.Background(), "session", DownloadInput{Action: "wait", TabID: "closed", WindowID: &popup, KnownIDs: &empty})
	if err != nil || len(result.Downloads) != 1 || result.Downloads[0].Path != "/downloads/unique/result.txt" || result.Downloads[0].State != "completed" {
		t.Fatalf("download result lost: %+v %v", result, err)
	}
	if requests[0]["sessionID"] != "session" || requests[0]["tabID"] != "tab" || requests[0]["windowID"] != "popup" || requests[0]["frameID"] != "frame" || requests[0]["files"].([]any)[0] != "/snapshot/file.txt" {
		t.Fatalf("upload fields lost: %+v", requests[0])
	}
	if requests[1]["sessionID"] != "session" || requests[1]["tabID"] != "closed" || requests[1]["knownIDs"] == nil || len(requests[1]["knownIDs"].([]any)) != 0 {
		t.Fatalf("download baseline lost: %+v", requests[1])
	}
}

func TestElectronBridgeComplexInteractions(t *testing.T) {
	count, duration := 2, 500
	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		request["route"] = r.URL.Path
		requests = append(requests, request)
		writeElectronBridgeTestJSON(w, electronBridgeActionResponse{Result: map[string]any{"delivered": true}})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, err = service.Click(ctx, "session", "tab", ClickInput{FrameID: "frame", WindowID: "popup", Selector: "#row", Button: "left", ClickCount: &count, Modifiers: []string{"ControlOrMeta"}})
	if err != nil {
		t.Fatal(err)
	}
	empty := []string{}
	_, err = service.Select(ctx, "session", "tab", SelectInput{FrameID: "frame", WindowID: "popup", Selector: "#multi", Values: &empty})
	if err != nil {
		t.Fatal(err)
	}
	x, y := 20.0, 30.0
	_, err = service.Drag(ctx, "session", "tab", DragInput{FrameID: "frame", WindowID: "popup", Source: DragPoint{Selector: "pudding-ref:source"}, Target: DragPoint{X: &x, Y: &y, ObservationID: "observation"}, DurationMS: &duration})
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 3 {
		t.Fatal(requests)
	}
	for _, r := range requests {
		if r["sessionID"] != "session" || r["tabID"] != "tab" || r["frameID"] != "frame" || r["windowID"] != "popup" {
			t.Fatalf("scope lost: %+v", r)
		}
	}
	if requests[0]["clickCount"] != float64(2) || requests[0]["button"] != "left" || requests[0]["modifiers"].([]any)[0] != "ControlOrMeta" {
		t.Fatal(requests[0])
	}
	if values, ok := requests[1]["values"].([]any); !ok || len(values) != 0 {
		t.Fatalf("empty selection lost: %+v", requests[1])
	}
	if requests[2]["route"] != "/browser/tabs/drag" || requests[2]["target"].(map[string]any)["observationID"] != "observation" {
		t.Fatal(requests[2])
	}
}

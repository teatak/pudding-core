package computer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestElectronBridgeMapsBundleIDsAndRoutesSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer bridge-token" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["sessionID"] != "session_a" {
			t.Fatalf("sessionID = %#v", request["sessionID"])
		}
		writeJSON(w, map[string]any{
			"apps": []map[string]any{{"bundleID": "com.example.App", "name": "Example", "running": true, "active": true, "controllable": true}},
		})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	apps, err := service.ListApps(context.Background(), "session_a")
	if err != nil {
		t.Fatal(err)
	}
	if len(apps.Apps) != 1 || apps.Apps[0].AppID != "com.example.App" || !apps.Apps[0].Running || !apps.Apps[0].Controllable {
		t.Fatalf("unexpected apps: %#v", apps)
	}
}

func TestElectronBridgeActivityTurnIsRequestScoped(t *testing.T) {
	var turns []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turns = append(turns, r.Header.Get("X-Pudding-Turn-ID"))
		writeJSON(w, map[string]any{"apps": []any{}})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{WithActivityTurn(context.Background(), "turn-a"), WithActivityTurn(context.Background(), "turn-b"), context.Background()} {
		if _, err := service.ListApps(ctx, "session"); err != nil {
			t.Fatal(err)
		}
	}
	if len(turns) != 3 || turns[0] != "turn-a" || turns[1] != "turn-b" || turns[2] != "" {
		t.Fatalf("turn identity leaked across requests: %v", turns)
	}
}

func TestElectronBridgePreservesPointerProgressOnInterruption(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]any{
			"code": "computer_background_unavailable", "error": "target foreground changed", "outcome": "unknown",
			"pointerProgress": map[string]any{"eventsPosted": 1, "eventsPlanned": 4, "cleanupReleasePosted": true, "appActiveBefore": false, "appActiveAfter": true},
		})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := NewManager(service).Act(context.Background(), "session", "com.example.App", 7, pointerActions(backgroundGestures()[1]))
	if err != nil || result.Failure == nil || result.Failure.Outcome != "unknown" || result.CompletedCount != 0 {
		t.Fatalf("interrupted double click: %+v %v", result, err)
	}
	p := result.Failure.PointerProgress
	if p == nil || p.EventsPosted == nil || *p.EventsPosted != 1 || p.EventsPlanned == nil || *p.EventsPlanned != 4 ||
		!p.CleanupReleasePosted || p.AppActiveBefore == nil || *p.AppActiveBefore || p.AppActiveAfter == nil || !*p.AppActiveAfter {
		t.Fatalf("lost posting or foreground evidence: %+v", p)
	}
}

func TestElectronBridgePreservesActionOutcome(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		writeJSON(w, map[string]any{"error": "native outcome unknown", "code": "computer_action_failed", "retryable": false, "outcome": "unknown"})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Act(context.Background(), "session_a", "com.example.App", 42, "button", ActionPress, nil)
	assertOperationCode(t, err, "computer_action_failed")
	failure := ErrorFailure(err)
	if failure.Retryable || failure.Outcome != "unknown" {
		t.Fatalf("unexpected failure: %#v", failure)
	}
}

func TestElectronBridgePreservesLifecycleFailureStages(t *testing.T) {
	for _, code := range []string{"computer_launch_failed", "computer_activation_failed", "computer_window_raise_failed"} {
		t.Run(code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/computer/apps/use" {
					t.Errorf("unexpected route: %s", r.URL.Path)
				}
				w.WriteHeader(http.StatusConflict)
				writeJSON(w, map[string]any{"code": code, "error": "AXRaise returned -25206", "retryable": false, "outcome": "unknown"})
			}))
			defer server.Close()
			service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.UseApp(context.Background(), "session_a", "com.example.App", true, AppSelection{})
			failure := ErrorFailure(err)
			if failure.Code != code || failure.Message != "AXRaise returned -25206" || failure.Retryable || failure.Outcome != "unknown" {
				t.Fatalf("lost lifecycle failure: %#v", failure)
			}
		})
	}
}

func TestElectronBridgePreservesStructuredPermissionFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		writeJSON(w, map[string]any{
			"error": "Computer Use permission was not granted", "code": "computer_permission_denied",
			"permissions": []string{"accessibility", "screenRecording"}, "outcome": "not_started",
		})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Observe(context.Background(), "session_a", "com.example.App", 42, 20)
	failure := ErrorFailure(err)
	if failure.Code != "computer_permission_denied" || failure.Outcome != "not_started" || len(failure.Permissions) != 2 {
		t.Fatalf("unexpected permission failure: %#v", failure)
	}
}

func TestElectronBridgeRoutesApplicationLifecycle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["sessionID"] != "session_a" || request["appID"] != "com.example.App" {
			t.Fatalf("unexpected request: %#v", request)
		}
		switch r.URL.Path {
		case "/computer/apps/use":
			if request["foreground"] != true {
				t.Fatalf("foreground = %#v", request["foreground"])
			}
			writeJSON(w, map[string]any{"bundleID": "com.example.App", "name": "Example", "pid": 42, "newlyLaunched": true, "windowStatus": WindowStatusReady, "windows": []map[string]any{{"windowID": 7, "pid": 42, "bundleID": "com.example.App", "frame": map[string]float64{"x": 0, "y": 0, "width": 100, "height": 80}}}})
		case "/computer/apps/quit":
			if request["pid"] != float64(42) {
				t.Fatalf("pid = %#v", request["pid"])
			}
			writeJSON(w, map[string]any{"bundleID": "com.example.App", "pid": 42, "closed": true})
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	launched, err := service.UseApp(context.Background(), "session_a", "com.example.App", true, AppSelection{})
	if err != nil || launched.PID != 42 || !launched.NewlyLaunched || launched.ForegroundError != nil || len(launched.Windows) != 1 || launched.Windows[0].WindowID != 7 {
		t.Fatalf("unexpected launch: %#v err=%v", launched, err)
	}
	quit, err := service.QuitApp(context.Background(), "session_a", "com.example.App", 42)
	if err != nil || !quit.Closed {
		t.Fatalf("unexpected quit: %#v err=%v", quit, err)
	}
}

func TestElectronBridgePreservesLaunchBeforeForegroundFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     map[string]any
		code    string
		message string
		outcome string
	}{
		{name: "activation failed", raw: map[string]any{"code": "computer_activation_failed", "message": "could not activate", "outcome": "unknown", "retryable": false}, code: "computer_activation_failed", message: "could not activate", outcome: "unknown"},
		{name: "empty object", raw: map[string]any{}},
		{name: "invalid outcome", raw: map[string]any{"code": "computer_activation_failed", "message": "could not activate", "outcome": "invalid"}, code: "computer_activation_failed", message: "could not activate", outcome: "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, map[string]any{
					"bundleID": "com.example.App", "name": "Example", "pid": 42, "newlyLaunched": true,
					"windowStatus": WindowStatusNone, "windows": []any{}, "foregroundError": tc.raw,
				})
			}))
			defer server.Close()
			service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
			if err != nil {
				t.Fatal(err)
			}
			launched, err := service.UseApp(context.Background(), "session_a", "com.example.App", true, AppSelection{})
			if err != nil || launched.AppID != "com.example.App" || launched.PID != 42 || !launched.NewlyLaunched || launched.WindowStatus != WindowStatusNone || launched.WindowError != nil {
				t.Fatalf("foreground failure lost launch envelope: result=%+v err=%v", launched, err)
			}
			failure := launched.ForegroundError
			if failure == nil || failure.Code != tc.code || failure.Message != tc.message || failure.Outcome != tc.outcome || failure.Retryable {
				t.Fatalf("foreground failure was discarded or normalized before ownership: %+v", failure)
			}
		})
	}
}

func TestElectronBridgeMalformedForegroundFailureRetainsOwnership(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  any
	}{
		{name: "string", raw: "bad"},
		{name: "wrong field type", raw: map[string]any{"code": "computer_activation_failed", "message": "failed", "outcome": "unknown", "retryable": "false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var quits int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/computer/apps/use":
					writeJSON(w, map[string]any{"bundleID": "com.example.App", "name": "Example", "pid": 42, "newlyLaunched": true, "windowStatus": WindowStatusNone, "windows": []any{}, "foregroundError": tc.raw})
				case "/computer/apps/quit":
					var request struct {
						PID int32 `json:"pid"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.PID != 42 {
						t.Errorf("unexpected quit request: %+v, %v", request, err)
					}
					quits++
					writeJSON(w, map[string]any{"bundleID": "com.example.App", "pid": 42, "closed": true})
				default:
					t.Errorf("unexpected path: %s", r.URL.Path)
				}
			}))
			defer server.Close()
			service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
			if err != nil {
				t.Fatal(err)
			}
			manager := NewManager(service)
			_, err = manager.UseApp(context.Background(), "session_a", "com.example.App", true, AppSelection{})
			assertOperationCode(t, err, "computer_invalid_response")
			if failure := ErrorFailure(err); failure.Outcome != "unknown" || failure.Retryable {
				t.Fatalf("invalid failure permitted replay: %+v", failure)
			}
			if err := manager.ReleaseSession(context.Background(), "session_a"); err != nil {
				t.Fatal(err)
			}
			if quits != 1 {
				t.Fatalf("quit requests = %d, want 1", quits)
			}
		})
	}
}

func TestElectronBridgeNullForegroundFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"bundleID": "com.example.App", "name": "Example", "pid": 42, "newlyLaunched": true, "windowStatus": WindowStatusNone, "windows": []any{}, "foregroundError": nil})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.UseApp(context.Background(), "session_a", "com.example.App", true, AppSelection{})
	if err != nil || result.ForegroundError != nil || !result.NewlyLaunched || result.PID != 42 {
		t.Fatalf("unexpected null foreground failure: %+v, %v", result, err)
	}
}

func TestElectronBridgeRoutesAtomicObserveCapture(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/computer/observe-capture" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["sessionID"] != "session_a" || request["appID"] != "com.example.App" || request["windowID"] != float64(7) || request["maxElements"] != float64(50) {
			t.Fatalf("unexpected request: %#v", request)
		}
		writeJSON(w, map[string]any{
			"observation": map[string]any{"bundleID": "com.example.App", "windowID": 7, "pid": 42, "elements": []any{
				map[string]any{"elementID": "window", "index": 0}, map[string]any{"elementID": "field", "index": 1, "parentIndex": 0},
			}, "windows": []any{}},
			"capture": map[string]any{"windowID": 7, "output": "/tmp/window.png", "width": 100, "height": 80, "scaleFactor": 2},
		})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.ObserveCapture(context.Background(), "session_a", "com.example.App", 7, 50, "/tmp/window.png", true)
	if err != nil || result.Observation.PID != 42 || result.Capture == nil || result.Capture.Width != 100 {
		t.Fatalf("unexpected observe-capture: %#v err=%v", result, err)
	}
	elements := result.Observation.Elements
	if len(elements) != 2 || elements[0].Index == nil || *elements[0].Index != 0 || elements[0].ParentIndex != nil ||
		elements[1].Index == nil || *elements[1].Index != 1 || elements[1].ParentIndex == nil || *elements[1].ParentIndex != 0 {
		t.Fatalf("parent index did not survive the bridge: %#v", elements)
	}
}

func TestElectronBridgeReturnsFocusAfterPressAndClick(t *testing.T) {
	want := FocusState{WindowID: 9, WindowTitle: "Search", ElementID: "query", Role: "AXTextField"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Action, ElementID string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		writeJSON(w, map[string]any{"action": req.Action, "elementID": req.ElementID, "completed": true, "focusAfter": want})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	press, err := service.Act(context.Background(), "s", "com.example.App", 7, "button", ActionPress, nil)
	if err != nil || press.ElementID != "button" || press.FocusAfter == nil || *press.FocusAfter != want {
		t.Fatalf("press lost the focused target: %+v err=%v", press, err)
	}
	click, err := service.Pointer(context.Background(), "s", "com.example.App", 7, PointerInput{Action: ActionClick, X: 0.5, Y: 0.5})
	if err != nil || click.FocusAfter == nil || *click.FocusAfter != want {
		t.Fatalf("click lost the focused target: %+v err=%v", click, err)
	}
}

func TestElectronBridgeRoutesPointerAction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/computer/pointer" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request["action"] != ActionDrag || request["x"] != 0.12 || request["y"] != 0.34 || request["toX"] != 0.56 || request["toY"] != 0.78 {
			t.Fatalf("unexpected request: %#v", request)
		}
		writeJSON(w, map[string]any{"bundleID": "com.example.App", "elementID": "", "action": ActionDrag, "completed": true, "x": 0.12, "y": 0.34, "toX": 0.56, "toY": 0.78})
	}))
	defer server.Close()
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: server.URL, Token: "bridge-token"})
	if err != nil {
		t.Fatal(err)
	}
	toX, toY := 0.56, 0.78
	result, err := service.Pointer(context.Background(), "session_a", "com.example.App", 7, PointerInput{Action: ActionDrag, X: 0.12, Y: 0.34, ToX: &toX, ToY: &toY})
	if err != nil || result.Action != ActionDrag || result.X == nil || *result.X != 0.12 || result.ToX == nil || *result.ToX != 0.56 {
		t.Fatalf("unexpected pointer action: %#v err=%v", result, err)
	}
}

func TestElectronBridgeRejectsNonLoopbackURL(t *testing.T) {
	if _, err := NewElectronBridgeService(ElectronBridgeConfig{URL: "http://192.0.2.1:9000", Token: "token"}); err == nil {
		t.Fatal("expected non-loopback URL rejection")
	}
}

func TestElectronBridgeMarksActionTransportFailureUnknown(t *testing.T) {
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: "http://127.0.0.1:1", Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Act(context.Background(), "session_a", "com.example.App", 42, "button", ActionPress, nil)
	failure := ErrorFailure(err)
	if failure.Outcome != "unknown" || failure.Retryable {
		t.Fatalf("unexpected action transport failure: %#v", failure)
	}
}

func TestElectronBridgeMarksUseTransportFailureUnknown(t *testing.T) {
	service, err := NewElectronBridgeService(ElectronBridgeConfig{URL: "http://127.0.0.1:1", Token: "token"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.UseApp(context.Background(), "session_a", "com.example.App", false, AppSelection{})
	failure := ErrorFailure(err)
	if failure.Outcome != "unknown" || failure.Retryable {
		t.Fatalf("unexpected use transport failure: %#v", failure)
	}
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

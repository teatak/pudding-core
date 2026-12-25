package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/computer"
)

func TestComputerUnavailableGuidanceIsPlatformNeutral(t *testing.T) {
	runner := NewBuiltinRunner()
	for _, name := range []string{ComputerListApps, ComputerUseApp, ComputerQuitApp, ComputerObserve, ComputerAct} {
		t.Run(name, func(t *testing.T) {
			if runner.ToolAvailable(name) {
				t.Fatal("Computer Use must stay unavailable without a controller")
			}
			out := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "unavailable", Name: name, Args: json.RawMessage(`{}`)})
			var payload struct {
				OK     bool   `json:"ok"`
				Reason string `json:"reason"`
				Detail string `json:"detail"`
			}
			if err := json.Unmarshal([]byte(out.Content), &payload); err != nil {
				t.Fatal(err)
			}
			if out.Ok || payload.OK || payload.Reason != "computer_unavailable" {
				t.Fatalf("unexpected failure: %+v", out)
			}
			if payload.Detail != "Computer Use is unavailable in this environment" {
				t.Fatalf("unexpected platform guidance: %q", payload.Detail)
			}
		})
	}
}

func TestComputerActionGuidanceDistinguishesAutomaticAndRequestedObservations(t *testing.T) {
	for _, definition := range BuiltinDefinitions() {
		if definition.Name != ComputerAct {
			continue
		}
		if !strings.Contains(definition.Description, "observeAfter=true") ||
			!strings.Contains(definition.Description, "only unknown automatically reads the same window") ||
			!strings.Contains(definition.Description, "Never replay an uncertain action") ||
			!strings.Contains(definition.Description, "call builtin_computer_observe only when") ||
			strings.Contains(definition.Description, "observationID") ||
			strings.Contains(definition.Description, "action_sequence") ||
			!strings.Contains(definition.Description, "Every call uses the actions array") ||
			!strings.Contains(definition.Description, "one item for a single action") ||
			!strings.Contains(definition.Description, "2 to 32 items") ||
			!strings.Contains(definition.Description, "select") ||
			!strings.Contains(definition.Description, "submit") ||
			!strings.Contains(definition.Description, "exactly one Return") ||
			!strings.Contains(definition.Description, "Pointer actions") ||
			!strings.Contains(definition.Description, "double-click") {
			t.Fatalf("unexpected Computer Act guidance: %s", definition.Description)
		}
		return
	}
	t.Fatal("Computer Act definition not found")
}

func TestComputerActionSchemaUsesOneActionsArrayContract(t *testing.T) {
	for _, definition := range BuiltinDefinitions() {
		if definition.Name != ComputerAct {
			continue
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(definition.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		want := []string{"appID", "windowID", "actions", "observeAfter", "includeAccessibility", "includeScreenshot", "query", "maxElements", "waitForStableMs"}
		for _, key := range want {
			if schema.Properties[key] == nil {
				t.Errorf("missing action parameter %s", key)
			}
		}
		if len(schema.Properties) != len(want) || len(schema.Required) != 3 || schema.Properties["action"] != nil || schema.Properties["elementID"] != nil {
			t.Fatalf("unexpected top-level action schema: %s", definition.InputSchema)
		}
		var actions struct {
			MinItems int `json:"minItems"`
			MaxItems int `json:"maxItems"`
			Items    struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"items"`
		}
		if err := json.Unmarshal(schema.Properties["actions"], &actions); err != nil {
			t.Fatal(err)
		}
		if actions.MinItems != 1 || actions.MaxItems != computer.MaxActionsPerCall || len(actions.Items.Required) != 1 || actions.Items.Required[0] != "type" {
			t.Fatalf("unexpected actions schema: %s", schema.Properties["actions"])
		}
		insertionExposed := false
		for _, action := range actions.Items.Properties["type"].Enum {
			insertionExposed = insertionExposed || action == computer.ActionInsertText
		}
		if !insertionExposed {
			t.Fatal("background text insertion is absent from the public tool schema")
		}
		return
	}
	t.Fatal("Computer Act definition not found")
}

func TestComputerForegroundGuidanceDoesNotFightTheUser(t *testing.T) {
	for _, definition := range BuiltinDefinitions() {
		switch definition.Name {
		case ComputerAct:
			for _, rule := range []string{"may run in the background", "computer_app_not_foreground", "do not repeat it or automatically reactivate", "ask the user to restore the target"} {
				if !strings.Contains(definition.Description, rule) {
					t.Fatalf("ComputerAct missing foreground rule %q", rule)
				}
			}
		case ComputerUseApp:
			for _, code := range []string{"computer_launch_failed", "computer_activation_failed", "computer_window_raise_failed"} {
				if !strings.Contains(definition.Description, code) {
					t.Fatalf("ComputerUseApp missing lifecycle stage %q", code)
				}
			}
		}
	}
}

func TestComputerUseAppDefaultsToBackground(t *testing.T) {
	args, err := decodeComputerUseAppArgs([]byte(`{"appID":"com.example.App"}`))
	if err != nil {
		t.Fatal(err)
	}
	if args.Foreground {
		t.Fatal("foreground must default to false")
	}

	for _, definition := range BuiltinDefinitions() {
		if definition.Name == ComputerUseApp {
			if !strings.Contains(definition.Description, "background by default") ||
				!strings.Contains(definition.Description, "Ask before switching focus unless already authorized") ||
				!strings.Contains(definition.Description, "session/app approval alone is not that authorization") {
				t.Fatalf("unexpected Computer Use App guidance: %s", definition.Description)
			}
			return
		}
	}
	t.Fatal("Computer Use App definition not found")
}

func TestComputerBackgroundDeliverySchemaAndGuidance(t *testing.T) {
	for _, definition := range BuiltinDefinitions() {
		if definition.Name != ComputerAct {
			continue
		}
		if !strings.Contains(definition.Description, "delivery=background") || !strings.Contains(definition.Description, "do not replay or switch to foreground automatically") || !strings.Contains(definition.Description, "left double-click, left drag and scroll in an approved app") || !strings.Contains(string(definition.InputSchema), `"delivery":{"type":"string","enum":["foreground","background"]`) {
			t.Fatalf("missing explicit background pointer contract: %s", definition.Description)
		}
		if strings.Contains(definition.Description, "limited preview") || strings.Contains(string(definition.InputSchema), "Calculator/Mail/Calendar") {
			t.Fatal("obsolete compatibility allowlist in tool contract")
		}
		for _, guidance := range []string{
			"Pointer delivery defaults to background", "Explicit delivery=foreground",
			"Ask before switching focus unless already authorized",
			"A failed or uncertain delivery is not evidence that foreground is required",
			"Do not choose keyboard input merely to justify activating the app",
		} {
			if !strings.Contains(definition.Description, guidance) {
				t.Fatalf("missing background-first guidance %q", guidance)
			}
		}
		if !strings.Contains(string(definition.InputSchema), "defaults background") || strings.Contains(definition.Description, "default delivery (foreground)") {
			t.Fatal("schema and description must use the runtime background default")
		}
		args, err := decodeComputerActArgs([]byte(`{"appID":"com.example.Custom","windowID":7,"actions":[{"type":"click","x":0.5,"y":0.4,"delivery":"background"},{"type":"click","x":0.5,"y":0.4,"clickCount":2,"delivery":"background"},{"type":"click","x":0.5,"y":0.4,"button":"right","delivery":"background"},{"type":"drag","x":0.5,"y":0.4,"toX":0.7,"toY":0.6,"delivery":"background"},{"type":"scroll","x":0.5,"y":0.4,"deltaY":120,"delivery":"background"}]}`))
		if err != nil || len(args.Actions) != 5 || args.Actions[0].Delivery != "background" {
			t.Fatalf("args=%+v err=%v", args, err)
		}
		return
	}
	t.Fatal("missing ComputerAct")
}

func TestComputerActionsDecodePointerDefaultsWithoutAffectingSemanticOrKeyboardActions(t *testing.T) {
	args, err := decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":7,"actions":[{"type":"click","x":0.5,"y":0.4},{"type":"click","x":0.5,"y":0.4,"delivery":"foreground"},{"type":"press","elementID":"e_button"},{"type":"type_text","value":"hello"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"background", "foreground", "", ""} {
		if args.Actions[i].Delivery != want {
			t.Fatalf("actions[%d].delivery=%q, want %q", i, args.Actions[i].Delivery, want)
		}
	}
}

func TestComputerPermissionFailuresRemainStructured(t *testing.T) {
	result := computerToolError(Result{}, &computer.OperationError{
		Code:        "computer_permission_denied",
		Message:     "Computer Use permission was not granted",
		Permissions: []string{"accessibility", "screenRecording"},
		Outcome:     "not_started",
	})
	var payload struct {
		Code        string   `json:"code"`
		Permissions []string `json:"permissions"`
		Outcome     string   `json:"outcome"`
	}
	if result.Ok || json.Unmarshal([]byte(result.Content), &payload) != nil ||
		payload.Code != "computer_permission_denied" || payload.Outcome != "not_started" || len(payload.Permissions) != 2 {
		t.Fatalf("unexpected permission result: %+v content=%s", result, result.Content)
	}
}

func TestComputerActionsFailurePreservesPartialResult(t *testing.T) {
	for _, tc := range []struct {
		completed                    int
		failureOutcome, batchOutcome string
		batchRetryable               bool
	}{
		{0, "not_started", "not_started", true},
		{0, "unknown", "unknown", false},
		{1, "not_started", "partial", false},
		{1, "unknown", "unknown", false},
	} {
		t.Run(tc.batchOutcome, func(t *testing.T) {
			actions := make([]computer.NativeAction, tc.completed)
			if tc.completed > 0 {
				actions[0] = computer.NativeAction{AppID: "com.example.App", ElementID: "first", Action: computer.ActionPress, Completed: true}
			}
			result := computerActionsResult(Result{}, computer.ActionsResult{
				Actions: actions, CompletedCount: tc.completed, FailedIndex: &tc.completed,
				Failure: &computer.Failure{Code: "computer_action_blocked", Message: "blocked", Outcome: tc.failureOutcome, Retryable: true},
			}, map[string]any{})
			var payload struct {
				OK        bool                   `json:"ok"`
				Outcome   string                 `json:"outcome"`
				Retryable bool                   `json:"retryable"`
				Result    computer.ActionsResult `json:"result"`
			}
			if result.Ok || json.Unmarshal([]byte(result.Content), &payload) != nil || payload.OK ||
				payload.Outcome != tc.batchOutcome || payload.Retryable != tc.batchRetryable ||
				payload.Result.CompletedCount != tc.completed || payload.Result.FailedIndex == nil ||
				*payload.Result.FailedIndex != tc.completed || payload.Result.Failure == nil ||
				payload.Result.Failure.Outcome != tc.failureOutcome || !payload.Result.Failure.Retryable {
				t.Fatalf("unexpected batch failure: %s", result.Content)
			}
		})
	}
}

func TestComputerActionResultsUseTheInputDiscriminator(t *testing.T) {
	runner := NewBuiltinRunner(WithComputer(&fakeComputerController{}))
	result := runner.Call(context.Background(), Call{
		SessionID: "session_a", CallID: "act", Name: ComputerAct,
		Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"press","elementID":"button"},{"type":"click","x":0.2,"y":0.3}]}`),
	})
	var payload struct {
		Result struct {
			Actions []map[string]any `json:"actions"`
		} `json:"result"`
	}
	if !result.Ok || json.Unmarshal([]byte(result.Content), &payload) != nil || len(payload.Result.Actions) != 2 {
		t.Fatalf("invalid action result: %+v", result)
	}
	for index, want := range []string{"press", "click"} {
		item := payload.Result.Actions[index]
		if item["type"] != want || item["action"] != nil {
			t.Fatalf("inconsistent action discriminator: %#v", item)
		}
	}
}

func TestComputerActionExamplesMatchTheRuntimeContract(t *testing.T) {
	for _, definition := range BuiltinDefinitions() {
		if definition.Name != ComputerAct {
			continue
		}
		var sizes []int
		for _, line := range strings.Split(definition.Description, "\n") {
			if !strings.HasPrefix(line, "{") {
				continue
			}
			args, err := decodeComputerActArgs([]byte(line))
			if err != nil {
				t.Fatalf("invalid documented action example: %v\n%s", err, line)
			}
			sizes = append(sizes, len(args.Actions))
		}
		if len(sizes) != 3 || sizes[0] != 1 || sizes[1] != 2 || sizes[2] != 1 {
			t.Fatalf("missing single-action, batch, and background-pointer examples: %v", sizes)
		}
		for _, rule := range []string{"outcome=partial", "result.failure.outcome", "zero-based", "Never replay the completed prefix"} {
			if !strings.Contains(definition.Description, rule) {
				t.Fatalf("missing batch recovery rule: %s", rule)
			}
		}
		return
	}
	t.Fatal("Computer Act definition not found")
}

type fakeComputerController struct {
	lastSession string
	released    string
	releaseErr  error
	acted       bool
	actions     []computer.ActionInput
	foreground  bool
}

func (f *fakeComputerController) ListApps(_ context.Context, sessionID string) (computer.AppList, error) {
	f.lastSession = sessionID
	return computer.AppList{Apps: []computer.Application{{AppID: "com.example.App", Name: "Example"}}}, nil
}

func (f *fakeComputerController) UseApp(_ context.Context, sessionID, appID string, foreground bool, selection computer.AppSelection) (computer.UseResult, error) {
	f.lastSession = sessionID
	f.foreground = foreground
	launchID := "launch_1"
	windowAppID := appID
	return computer.UseResult{LaunchID: &launchID, AppID: appID, Name: "Example", PID: 42, WindowStatus: computer.WindowStatusReady, Windows: []computer.CapturableWindow{{WindowID: 7, PID: 42, AppID: &windowAppID}}}, nil
}

func (f *fakeComputerController) OwnedLaunchAppID(sessionID, launchID string) (string, bool) {
	f.lastSession = sessionID
	return "com.example.App", launchID == "launch_1"
}

func (f *fakeComputerController) QuitApp(_ context.Context, sessionID, launchID string) (computer.QuitResult, error) {
	f.lastSession = sessionID
	return computer.QuitResult{LaunchID: launchID, AppID: "com.example.App", Name: "Example", PID: 42, Closed: true}, nil
}

func (f *fakeComputerController) Observe(_ context.Context, sessionID, appID string, windowID uint32, _ int) (computer.Observation, error) {
	f.lastSession = sessionID
	return computer.Observation{AppID: appID, WindowID: &windowID, Elements: []computer.Element{{ElementID: "button", WindowID: &windowID, Actions: []string{computer.ActionPress}}}}, nil
}

func (f *fakeComputerController) ObserveCapture(_ context.Context, sessionID, appID string, windowID uint32, _ int, output string, includeAccessibility bool) (computer.NativeObservationCapture, error) {
	f.lastSession = sessionID
	if err := os.WriteFile(output, tinyPNG, 0o600); err != nil {
		return computer.NativeObservationCapture{}, err
	}
	return computer.NativeObservationCapture{
		Observation: &computer.Observation{AppID: appID, WindowID: &windowID},
		Capture:     &computer.Capture{WindowID: windowID, Output: output, Width: 1, Height: 1, ScaleFactor: 1},
	}, nil
}

func (f *fakeComputerController) Act(_ context.Context, sessionID, appID string, _ uint32, actions []computer.ActionInput) (computer.ActionsResult, error) {
	f.lastSession = sessionID
	f.acted = true
	f.actions = append([]computer.ActionInput(nil), actions...)
	native := make([]computer.NativeAction, 0, len(actions))
	for _, action := range actions {
		result := computer.NativeAction{AppID: appID, ElementID: action.ElementID, Action: action.Type, Completed: true}
		if action.X != nil {
			result.X, result.Y = action.X, action.Y
			result.ToX, result.ToY = action.ToX, action.ToY
			result.Button = action.Button
			if action.ClickCount != nil {
				result.ClickCount = *action.ClickCount
			}
			result.DeltaX, result.DeltaY = action.DeltaX, action.DeltaY
		}
		native = append(native, result)
	}
	return computer.ActionsResult{Actions: native, CompletedCount: len(native)}, nil
}

func (f *fakeComputerController) ReleaseSession(_ context.Context, sessionID string) error {
	f.released = sessionID
	return f.releaseErr
}

func TestComputerSessionCleanupFailureIsLogged(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	failure := errors.New("release app com.example.App (PID 42): context deadline exceeded")
	fake := &fakeComputerController{releaseErr: failure}
	runner := NewBuiltinRunner(WithComputer(fake))
	runner.releaseComputerSession("session_a")
	var entry map[string]any
	if err := json.Unmarshal(output.Bytes(), &entry); err != nil {
		t.Fatalf("cleanup failure was not logged: %v output=%s", err, output.Bytes())
	}
	if entry["level"] != "WARN" || entry["sessionID"] != "session_a" || entry["err"] != failure.Error() {
		t.Fatalf("missing cleanup diagnostics: %+v", entry)
	}
}

func TestComputerToolsRouteExplicitSessionAndScreenshot(t *testing.T) {
	fake := &fakeComputerController{}
	runner := NewBuiltinRunner(WithComputer(fake), WithHomeDir(t.TempDir()))
	listed := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "list", Name: ComputerListApps, Args: json.RawMessage(`{}`)})
	if !listed.Ok || fake.lastSession != "session_a" {
		t.Fatalf("list result=%+v session=%q", listed, fake.lastSession)
	}
	used := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "use", Name: ComputerUseApp, Args: json.RawMessage(`{"appID":"com.example.App","foreground":true}`)})
	if !used.Ok || fake.lastSession != "session_a" || !fake.foreground {
		t.Fatalf("use result=%+v session=%q", used, fake.lastSession)
	}
	var envelope struct {
		Result computer.UseResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(used.Content), &envelope); err != nil || len(envelope.Result.Windows) != 1 || envelope.Result.Windows[0].WindowID != 7 {
		t.Fatalf("use content=%s err=%v", used.Content, err)
	}
	quit := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "quit", Name: ComputerQuitApp, Args: json.RawMessage(`{"launchID":"launch_1"}`)})
	if !quit.Ok || fake.lastSession != "session_a" {
		t.Fatalf("quit result=%+v session=%q", quit, fake.lastSession)
	}
	observed := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "observe", Name: ComputerObserve, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"includeScreenshot":true}`)})
	if !observed.Ok || len(observed.Attachments) != 1 || len(observed.ContextAttachments) != 1 {
		t.Fatalf("unexpected observe result: %+v", observed)
	}
	acted := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "act", Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"press","elementID":"button"}]}`)})
	if !acted.Ok || !fake.acted {
		t.Fatalf("unexpected act result: %+v", acted)
	}
	sequenced := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "sequence", Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"press","elementID":"button"},{"type":"press","elementID":"button"}]}`)})
	if !sequenced.Ok || len(fake.actions) != 2 || fake.actions[0].ElementID != "button" {
		t.Fatalf("unexpected actions result: %+v actions=%+v", sequenced, fake.actions)
	}
	clicked := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "click", Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.5,"y":0.5}]}`)})
	if !clicked.Ok {
		t.Fatalf("unexpected click result: %+v", clicked)
	}
	scrolled := runner.Call(context.Background(), Call{SessionID: "session_a", CallID: "scroll", Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"scroll","x":0.5,"y":0.5,"deltaY":120}]}`)})
	if !scrolled.Ok {
		t.Fatalf("unexpected scroll result: %+v", scrolled)
	}
	runner.CloseSession("session_a")
	if fake.released != "session_a" {
		t.Fatalf("released = %q", fake.released)
	}
}

func TestComputerLifecycleRiskAndApprovalDetails(t *testing.T) {
	useCall := Call{Name: ComputerUseApp, Args: json.RawMessage(`{"appID":"com.example.App"}`)}
	useRisk, ok := ClassifyToolCall(useCall.Name, useCall.Args)
	if !ok || useRisk.Class != RiskClassWrite || useRisk.Scope != "computer" || useRisk.Operation != "computer_use_app" {
		t.Fatalf("unexpected use risk: %+v ok=%v", useRisk, ok)
	}
	useDetails, err := NewBuiltinRunner().ApprovalDetails(context.Background(), useCall)
	if err != nil || useDetails["appID"] != "com.example.App" || useDetails["foreground"] != false {
		t.Fatalf("unexpected use details: %+v err=%v", useDetails, err)
	}

	quitCall := Call{SessionID: "session_a", Name: ComputerQuitApp, Args: json.RawMessage(`{"launchID":"launch_1"}`)}
	quitRisk, ok := ClassifyToolCall(quitCall.Name, quitCall.Args)
	if !ok || quitRisk.Class != RiskClassWrite || quitRisk.Scope != "computer" || quitRisk.Operation != "computer_quit_app" {
		t.Fatalf("unexpected quit risk: %+v ok=%v", quitRisk, ok)
	}
	quitDetails, err := NewBuiltinRunner(WithComputer(&fakeComputerController{})).ApprovalDetails(context.Background(), quitCall)
	if err != nil || quitDetails["launchID"] != "launch_1" || quitDetails["appID"] != "com.example.App" {
		t.Fatalf("unexpected quit details: %+v err=%v", quitDetails, err)
	}
}

func TestComputerActRiskAndApprovalDetails(t *testing.T) {
	call := Call{Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"set_value","elementID":"field","value":"hello"}]}`)}
	risk, ok := ClassifyToolCall(call.Name, call.Args)
	if !ok || risk.Class != RiskClassWrite || risk.Scope != "computer" || risk.LowRisk || risk.Operation != "computer_set_value" {
		t.Fatalf("unexpected risk: %+v ok=%v", risk, ok)
	}
	details, err := NewBuiltinRunner().ApprovalDetails(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	if details["appID"] != "com.example.App" || details["valuePreview"] != "hello" || details["valueCharacters"] != 5 {
		t.Fatalf("unexpected approval details: %+v", details)
	}
	for _, action := range []string{computer.ActionSelect, computer.ActionSubmit} {
		raw, err := json.Marshal(map[string]any{
			"appID": "com.example.App", "windowID": 42,
			"actions": []map[string]any{{"elementID": "target", "type": action}},
		})
		if err != nil {
			t.Fatal(err)
		}
		risk, ok := ClassifyToolCall(ComputerAct, raw)
		if !ok || risk.Operation != "computer_"+action || risk.Class != RiskClassWrite {
			t.Fatalf("unexpected %s risk: %+v ok=%v", action, risk, ok)
		}
	}
	clickCall := Call{Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.12,"y":0.34}]}`)}
	clickRisk, ok := ClassifyToolCall(clickCall.Name, clickCall.Args)
	clickDetails, err := NewBuiltinRunner().ApprovalDetails(context.Background(), clickCall)
	if !ok || clickRisk.Operation != "computer_click" || err != nil || clickDetails["x"] != 0.12 || clickDetails["y"] != 0.34 {
		t.Fatalf("unexpected click risk=%+v details=%+v err=%v", clickRisk, clickDetails, err)
	}
	dragCall := Call{Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"drag","x":0.12,"y":0.34,"toX":0.56,"toY":0.78}]}`)}
	dragRisk, ok := ClassifyToolCall(dragCall.Name, dragCall.Args)
	dragDetails, err := NewBuiltinRunner().ApprovalDetails(context.Background(), dragCall)
	if !ok || dragRisk.Operation != "computer_drag" || err != nil || dragDetails["toX"] != 0.56 || dragDetails["toY"] != 0.78 {
		t.Fatalf("unexpected drag risk=%+v details=%+v err=%v", dragRisk, dragDetails, err)
	}
	sequenceCall := Call{Name: ComputerAct, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"press","elementID":"first"},{"type":"set_value","elementID":"field","value":"hello"}]}`)}
	sequenceRisk, ok := ClassifyToolCall(sequenceCall.Name, sequenceCall.Args)
	sequenceDetails, err := NewBuiltinRunner().ApprovalDetails(context.Background(), sequenceCall)
	if !ok || sequenceRisk.Operation != "computer_actions" || sequenceRisk.Summary != "Perform ordered actions in a local macOS application." || err != nil || sequenceDetails["actionCount"] != 2 {
		t.Fatalf("unexpected sequence risk=%+v details=%+v err=%v", sequenceRisk, sequenceDetails, err)
	}
	sequenceActions, ok := sequenceDetails["actions"].([]map[string]any)
	if !ok || len(sequenceActions) != 2 || sequenceActions[1]["valuePreview"] != "hello" {
		t.Fatalf("unexpected sequence approval actions: %#v", sequenceDetails["actions"])
	}
}

func TestComputerObserveRiskAndApprovalDetails(t *testing.T) {
	call := Call{Name: ComputerObserve, Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"includeScreenshot":true}`)}
	risk, ok := ClassifyToolCall(call.Name, call.Args)
	if !ok || risk.Class != RiskClassRead || risk.Scope != "computer" || risk.Operation != "computer_observe" {
		t.Fatalf("unexpected risk: %+v ok=%v", risk, ok)
	}
	details, err := NewBuiltinRunner().ApprovalDetails(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	if details["appID"] != "com.example.App" || details["windowID"] != uint32(42) || details["includeScreenshot"] != true {
		t.Fatalf("unexpected approval details: %+v", details)
	}
}

func TestComputerObserveQuery(t *testing.T) {
	runner := NewBuiltinRunner(WithComputer(&fakeComputerController{}), WithHomeDir(t.TempDir()))
	for _, capture := range []bool{false, true} {
		args, _ := json.Marshal(map[string]any{"appID": "com.example.App", "windowID": 42, "query": "  AXTextField  ", "includeScreenshot": capture})
		result := runner.Call(context.Background(), Call{SessionID: "s", CallID: "observe", Name: ComputerObserve, Args: args})
		var payload struct {
			Query       string
			Observation computer.Observation
		}
		if !result.Ok || json.Unmarshal([]byte(result.Content), &payload) != nil || payload.Query != "AXTextField" || (len(result.Attachments) > 0) != capture {
			t.Fatalf("query or channel lost: %+v", result)
		}
		if !capture && (len(payload.Observation.Elements) != 1 || payload.Observation.Elements[0].ElementID != "button") {
			t.Fatal("filtering the preview must not remove non-matching elements from history")
		}
	}
	for _, fields := range []string{`"query":" "`, `"query":"` + strings.Repeat("查", 501) + `"`, `"query":"Edit","includeScreenshot":true,"includeAccessibility":false`} {
		if _, err := decodeComputerObserveArgs([]byte(`{"appID":"com.example.App","windowID":42,` + fields + `}`)); err == nil {
			t.Fatalf("accepted invalid query: %s", fields)
		}
	}
}

func TestComputerToolArgumentsEnforceSharedSizeLimits(t *testing.T) {
	validValue := strings.Repeat("🙂", computer.MaxActionValueCharacters)
	validRaw, err := json.Marshal(map[string]any{
		"appID": "com.example.App", "windowID": 42,
		"actions": []map[string]any{{"elementID": "field", "type": computer.ActionSetValue, "value": validValue}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeComputerActArgs(validRaw); err != nil {
		t.Fatalf("schema-limit value rejected: %v", err)
	}

	oversizedRaw, err := json.Marshal(map[string]any{
		"appID": "com.example.App", "windowID": 42,
		"actions": []map[string]any{{"elementID": "field", "type": computer.ActionSetValue, "value": strings.Repeat("🙂", computer.MaxActionValueCharacters+1)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeComputerActArgs(oversizedRaw); err == nil {
		t.Fatal("oversized action value was accepted")
	}

	for _, action := range []string{computer.ActionSelect, computer.ActionSubmit} {
		raw, err := json.Marshal(map[string]any{
			"appID": "com.example.App", "windowID": 42,
			"actions": []map[string]any{{"elementID": "target", "type": action}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = decodeComputerActArgs(raw); err != nil {
			t.Fatalf("%s action rejected: %v", action, err)
		}
	}
	if _, err = decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"submit","elementID":"target","value":"x"}]}`)); err == nil {
		t.Fatal("submit action value was accepted")
	}
	if _, err = decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"confirm","elementID":"target"}]}`)); err == nil {
		t.Fatal("removed confirm action was accepted")
	}
	if _, err = decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.1,"y":0.2}]}`)); err != nil {
		t.Fatalf("coordinate click rejected: %v", err)
	}
	if _, err = decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.1,"y":0.2,"clickCount":2}]}`)); err != nil {
		t.Fatalf("double click rejected: %v", err)
	}
	if _, err = decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.1,"y":0.2,"button":"right"}]}`)); err != nil {
		t.Fatalf("right click rejected: %v", err)
	}
	if _, err = decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"drag","x":0.1,"y":0.2,"toX":0.3,"toY":0.4}]}`)); err != nil {
		t.Fatalf("drag rejected: %v", err)
	}
	if _, err = decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"scroll","x":0.1,"y":0.2,"deltaY":120}]}`)); err != nil {
		t.Fatalf("scroll rejected: %v", err)
	}
	sequence, err := decodeComputerActArgs([]byte(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"press","elementID":"button"},{"type":"set_value","elementID":"field","value":"hello"},{"type":"submit","elementID":"field"}]}`))
	if err != nil || len(sequence.Actions) != 3 || sequence.Actions[1].Value == nil || *sequence.Actions[1].Value != "hello" {
		t.Fatalf("action sequence rejected: %+v err=%v", sequence, err)
	}
	tooManyActions := make([]map[string]string, computer.MaxActionsPerCall+1)
	for index := range tooManyActions {
		tooManyActions[index] = map[string]string{"elementID": "button", "type": computer.ActionPress}
	}
	tooManyRaw, err := json.Marshal(map[string]any{
		"appID": "com.example.App", "windowID": 42,
		"actions": tooManyActions,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeComputerActArgs(tooManyRaw); err == nil {
		t.Fatal("oversized action sequence was accepted")
	}
	for _, raw := range []string{
		`{"appID":"com.example.App","windowID":42,"actions":[]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.1}]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.1,"y":0.2,"elementID":"button"}]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"press","elementID":"button","x":0.1,"y":0.2}]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.1,"y":0.2,"button":"right","clickCount":2}]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"drag","x":0.1,"y":0.2,"toX":0.3}]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"scroll","x":0.1,"y":0.2}]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":1,"y":0.2}]}`,
		`{"appID":"com.example.App","windowID":42,"actions":[{"type":"action_sequence","elementID":"button"}]}`,
		`{"appID":"com.example.App","windowID":42,"elementID":"button","action":"press"}`,
		`{"appID":"com.example.App","windowID":42,"action":"action_sequence","actions":[{"type":"press","elementID":"button"}]}`,
	} {
		if _, err = decodeComputerActArgs([]byte(raw)); err == nil {
			t.Fatalf("invalid coordinate action accepted: %s", raw)
		}
	}

	oversizedAppID, err := json.Marshal(map[string]string{
		"appID": strings.Repeat("a", computer.MaxAppIDBytes+1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeComputerUseAppArgs(oversizedAppID); err == nil {
		t.Fatal("oversized appID was accepted")
	}
}

var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41,
	0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0xf0, 0x1f,
	0x00, 0x05, 0x00, 0x01, 0xff, 0x89, 0x99, 0x3d, 0x1d,
	0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

type channelComputerController struct {
	fakeComputerController
	axError    bool
	imageError bool
	captures   int
}

func (f *channelComputerController) ObserveCapture(_ context.Context, sessionID, appID string, windowID uint32, _ int, output string, ax bool) (computer.NativeObservationCapture, error) {
	f.captures++
	f.lastSession = sessionID
	result := computer.NativeObservationCapture{}
	failure := &computer.Failure{Code: "computer_permission_required", Message: "channel unavailable", Outcome: "not_started"}
	if ax {
		if f.axError {
			result.ObservationError = failure
		} else {
			result.Observation = &computer.Observation{AppID: appID, WindowID: &windowID}
		}
	}
	if f.imageError {
		result.CaptureError = failure
	} else {
		if err := os.WriteFile(output, tinyPNG, 0o600); err != nil {
			return result, err
		}
		result.Capture = &computer.Capture{WindowID: windowID, Output: output, Width: 1, Height: 1, ScaleFactor: 1}
	}
	return result, nil
}
func TestComputerObservePreservesSuccessfulChannel(t *testing.T) {
	for _, tt := range []struct {
		name       string
		ax         bool
		axError    bool
		imageError bool
	}{
		{"AX failure keeps image", true, true, false}, {"image failure keeps AX", true, false, true}, {"image only", false, false, false}, {"both failed", true, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runner := NewBuiltinRunner(WithComputer(&channelComputerController{axError: tt.axError, imageError: tt.imageError}), WithHomeDir(t.TempDir()))
			args, _ := json.Marshal(map[string]any{"appID": "com.example.App", "windowID": 42, "includeScreenshot": true, "includeAccessibility": tt.ax})
			result := runner.Call(context.Background(), Call{SessionID: "session", CallID: "observe", Name: ComputerObserve, Args: args})
			var body map[string]json.RawMessage
			if err := json.Unmarshal([]byte(result.Content), &body); err != nil {
				t.Fatal(err)
			}
			if result.Ok != (!tt.imageError || tt.ax && !tt.axError) || (len(result.Attachments) > 0) != !tt.imageError || (body["observation"] != nil) != (tt.ax && !tt.axError) {
				t.Fatalf("unexpected result %+v", result)
			}
		})
	}
}

type postActionController struct {
	channelComputerController
	failure     *computer.Failure
	readErr     error
	acts, reads int
	text        []string
}

func (c *postActionController) Act(ctx context.Context, sessionID, appID string, windowID uint32, actions []computer.ActionInput) (computer.ActionsResult, error) {
	c.acts++
	if c.failure == nil {
		return c.fakeComputerController.Act(ctx, sessionID, appID, windowID, actions)
	}
	failed := len(actions) - 1
	result, err := c.fakeComputerController.Act(ctx, sessionID, appID, windowID, actions[:failed])
	result.FailedIndex, result.Failure = &failed, c.failure
	return result, err
}

func (c *postActionController) Observe(_ context.Context, sessionID, appID string, windowID uint32, limit int) (computer.Observation, error) {
	c.reads++
	if c.acts != 1 || sessionID != "session" || appID != "com.example.App" || windowID != 42 {
		return computer.Observation{}, errors.New("read before action or wrong observation target")
	}
	if c.readErr != nil {
		return computer.Observation{}, c.readErr
	}
	label := "Status"
	if len(c.text) > 0 {
		label, c.text = c.text[0], c.text[1:]
	}
	return computer.Observation{AppID: appID, WindowID: &windowID, ObservedAt: strings.Repeat("t", c.reads),
		Elements: []computer.Element{{ElementID: "state", Label: &label}}}, nil
}

func runObservedAction(t *testing.T, c *postActionController, options string, batch bool) Result {
	t.Helper()
	actions := `{"type":"click","x":0.2,"y":0.3}`
	if batch {
		actions = `{"type":"press","elementID":"first"},` + actions
	}
	args := `{"appID":"com.example.App","windowID":42,"actions":[` + actions + `]` + options + `}`
	runner := NewBuiltinRunner(WithComputer(c), WithHomeDir(t.TempDir()))
	return runner.Call(context.Background(), Call{SessionID: "session", CallID: "act", Name: ComputerAct, Args: json.RawMessage(args)})
}

func TestComputerActObservationDoesNotReplayOrOverrideOutcome(t *testing.T) {
	unknown := &computer.Failure{Code: "computer_background_unavailable", Message: "interrupted", Outcome: "unknown"}
	changed := &computer.Failure{Code: "computer_background_unavailable", Outcome: "unknown",
		PointerProgress: &computer.PointerProgress{WindowState: "process_changed"}}
	blocked := &computer.Failure{Code: "computer_app_not_foreground", Message: "stopped", Outcome: "not_started"}
	gone := &computer.OperationError{Code: "computer_window_not_found", Message: "window unavailable", Outcome: "not_started"}
	for _, tc := range []struct {
		name, options    string
		failure          *computer.Failure
		readErr          error
		batch            bool
		reads, completed int
		outcome          string
	}{
		{"default success", "", nil, nil, false, 0, 1, ""},
		{"batch reads once", `,"observeAfter":true`, nil, nil, true, 1, 2, ""},
		{"unknown automatically checks", "", unknown, nil, false, 1, 0, "unknown"},
		{"do not observe a replacement process", `,"observeAfter":true`, changed, nil, true, 0, 1, "unknown"},
		{"explicit opt out", `,"observeAfter":false`, unknown, nil, false, 0, 0, "unknown"},
		{"blocked", `,"observeAfter":true`, blocked, nil, false, 0, 0, "not_started"},
		{"partial batch", `,"observeAfter":true`, blocked, nil, true, 1, 1, "partial"},
		{"unknown after prefix", "", unknown, nil, true, 1, 1, "unknown"},
		{"dialog gone after unknown", "", unknown, gone, false, 1, 0, "unknown"},
		{"dialog gone after success", `,"observeAfter":true`, nil, gone, false, 1, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &postActionController{failure: tc.failure, readErr: tc.readErr}
			result := runObservedAction(t, c, tc.options, tc.batch)
			var p struct {
				OK, Retryable    bool
				Outcome          string
				Result           computer.ActionsResult
				Observation      *computer.Observation
				ObservationError *computer.Failure
			}
			if err := json.Unmarshal([]byte(result.Content), &p); err != nil || c.acts != 1 || c.reads != tc.reads || c.captures != 0 ||
				result.Ok != (tc.failure == nil) || p.OK != result.Ok || p.Retryable || p.Outcome != tc.outcome ||
				p.Result.CompletedCount != tc.completed || (p.Observation != nil) != (tc.reads > 0 && tc.readErr == nil) ||
				(tc.readErr != nil && (p.ObservationError == nil || p.ObservationError.Code != gone.Code)) {
				t.Fatalf("acts=%d reads=%d captures=%d result=%s", c.acts, c.reads, c.captures, result.Content)
			}
			if tc.failure != nil && (p.Result.Failure == nil || p.Result.Failure.Code != tc.failure.Code || p.Result.FailedIndex == nil || *p.Result.FailedIndex != tc.completed) {
				t.Fatalf("lost failure: %s", result.Content)
			}
		})
	}
}

func TestComputerActWaitSamplesOnlyReadAndReturnFinalView(t *testing.T) {
	for _, tc := range []struct {
		values []string
		stable bool
	}{
		{[]string{"Done", "Done"}, true}, {[]string{"Loading", "Done", "Done"}, true}, {[]string{"One", "Two", "Three"}, false},
	} {
		c := &postActionController{text: tc.values}
		result := runObservedAction(t, c, `,"observeAfter":true,"waitForStableMs":1,"query":"  Done  "`, false)
		var p struct {
			SamplesMatched *bool
			Observation    computer.Observation
			Query          string
		}
		if !result.Ok || c.acts != 1 || c.reads != len(tc.values) || json.Unmarshal([]byte(result.Content), &p) != nil ||
			p.Query != "Done" || p.SamplesMatched == nil || *p.SamplesMatched != tc.stable ||
			len(p.Observation.Elements) != 1 || *p.Observation.Elements[0].Label != tc.values[len(tc.values)-1] {
			t.Fatalf("reads=%d result=%s", c.reads, result.Content)
		}
	}
}

func TestComputerActScreenshotUsesOriginalTargetAndIndependentChannels(t *testing.T) {
	for _, tc := range []struct{ ax, axError, imageError, unknown bool }{
		{false, false, false, false}, {true, true, false, true}, {true, false, true, false}, {true, true, true, false},
	} {
		c := &postActionController{channelComputerController: channelComputerController{axError: tc.axError, imageError: tc.imageError}}
		if tc.unknown {
			c.failure = &computer.Failure{Code: "computer_background_unavailable", Outcome: "unknown"}
		}
		options := `,"observeAfter":true,"includeScreenshot":true`
		if !tc.ax {
			options += `,"includeAccessibility":false,"waitForStableMs":1`
		}
		result := runObservedAction(t, c, options, false)
		var p struct {
			Screenshot                        *computer.Capture
			Observation                       *computer.Observation
			ScreenshotError, ObservationError *computer.Failure
		}
		wantCaptures, wantAttachments := 1, 1
		if !tc.ax {
			wantCaptures = 2
		}
		if tc.imageError {
			wantAttachments = 0
		}
		if json.Unmarshal([]byte(result.Content), &p) != nil || result.Ok == tc.unknown || c.acts != 1 || c.captures != wantCaptures ||
			c.reads != 0 || c.lastSession != "session" || len(result.Attachments) != wantAttachments || len(result.ContextAttachments) != wantAttachments ||
			(p.ScreenshotError != nil) != tc.imageError || (p.ObservationError != nil) != tc.axError || (p.Observation != nil) != (tc.ax && !tc.axError) ||
			(!tc.imageError && (p.Screenshot == nil || p.Screenshot.WindowID != 42)) {
			t.Fatalf("case=%+v result=%+v", tc, result)
		}
	}
}

func TestComputerActRejectsInvalidObservationBeforeInput(t *testing.T) {
	for _, options := range []string{
		`,"includeScreenshot":true`, `,"observeAfter":false,"query":"button"`, `,"observeAfter":true,"includeAccessibility":false`,
		`,"observeAfter":true,"includeAccessibility":false,"includeScreenshot":true,"query":"button"`,
		`,"observeAfter":true,"maxElements":1001`, `,"observeAfter":true,"waitForStableMs":-1`, `,"observeAfter":true,"waitForStableMs":2001`,
	} {
		c := &postActionController{}
		out := runObservedAction(t, c, options, false)
		if out.Ok || c.acts != 0 || !strings.Contains(out.Content, "invalid_arguments") {
			t.Fatalf("executed invalid options %s: %s", options, out.Content)
		}
	}
}

func TestComputerSelectionAndKeyboardApprovalDetails(t *testing.T) {
	appPath := filepath.Join(t.TempDir(), "Source.app")
	args, _ := json.Marshal(map[string]any{"appID": "com.github.Electron", "appPath": appPath, "pid": 123})
	details, err := computerUseAppApprovalDetails(Call{Args: args})
	if err != nil || details["appPath"] != appPath || details["pid"] != int32(123) {
		t.Fatalf("details=%+v err=%v", details, err)
	}
	details, err = computerActApprovalDetails(Call{Args: json.RawMessage(`{"appID":"com.github.Electron","windowID":42,"actions":[{"type":"press_key","key":"f","modifiers":["command"]}]}`)})
	if err != nil || details["key"] != "f" {
		t.Fatalf("details=%+v err=%v", details, err)
	}
	if _, err := computerActApprovalDetails(Call{Args: json.RawMessage(`{"appID":"com.example.App","windowID":42,"actions":[{"type":"click","x":0.5,"y":0.5},{"type":"press_key","key":"command+v"}]}`)}); err == nil {
		t.Fatal("unsupported key in a batch reached approval")
	}
	if _, err := decodeComputerObserveArgs([]byte(`{"appID":"com.example.App","windowID":42,"includeAccessibility":false}`)); err == nil {
		t.Fatal("accepted no observation channels")
	}
}

//go:build !windows

package engine

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

type commandReviewClient struct {
	requests []provider.Request
	reply    provider.Chunk
}

func (*commandReviewClient) Name() string { return "mock" }
func (c *commandReviewClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	ch := make(chan provider.Chunk, 1)
	ch <- c.reply
	close(ch)
	return ch, nil
}

type reviewTestRunner struct {
	*approvalDetailsRecordingToolRunner
}

func (r *reviewTestRunner) ApprovalDetails(ctx context.Context, call tool.Call) (map[string]any, error) {
	if call.Name == tool.ComputerUseApp {
		return map[string]any{"appID": "com.apple.iCal"}, nil
	}
	return r.approvalDetailsRecordingToolRunner.ApprovalDetails(ctx, call)
}

func TestToolModelReviewAndApprovalHistory(t *testing.T) {
	const host = `{"scope":"project","command":"go test ./...","execution":"host","host_access_reason":"build cache"}`
	const ordinary = `{"scope":"project","command":"go test ./..."}`
	outside := "cat " + t.TempDir() + "/file"
	external, _ := json.Marshal(map[string]any{"scope": "project", "command": outside})
	externalHost, _ := json.Marshal(map[string]any{"scope": "project", "command": outside, "execution": "host", "host_access_reason": "read report"})
	for _, tc := range []struct {
		name, toolName, args, reply, decision string
		askMode, manual, reject, executor     bool
		aiOff                                 bool
		reviewer, reason                      string
	}{
		{name: "default skips AI even with a turn model", aiOff: true, args: host, reply: "ALLOW", manual: true, reject: true},
		{name: "disabled skips remembered reviewer", aiOff: true, reviewer: "safety", args: host, reply: "ALLOW", manual: true, reject: true},
		{name: "default still allows low risk", aiOff: true, args: ordinary},
		{name: "configured reviewer", reviewer: "safety", args: host, reply: "ALLOW", decision: "allow"},
		{name: "configured reviewer for executor", reviewer: "safety", args: host, reply: "ASK", decision: "ask", executor: true, manual: true, reject: true},
		{name: "unavailable stays manual", reviewer: "retired", args: host, manual: true, reject: true},
		{name: "configured reviewer cannot approve directory", reviewer: "safety", args: string(external), manual: true, reject: true},
		{name: "manual mode skips configured reviewer", reviewer: "safety", args: host, askMode: true, manual: true, reject: true},
		{name: "low risk already allowed", args: ordinary},
		{name: "ask mode stays manual", args: ordinary, askMode: true, manual: true, reject: true},
		{name: "directory stays manual", args: string(external), manual: true, reject: true},
		{name: "outside directory on host stays manual", args: string(externalHost), manual: true, reject: true},
		{name: "app stays manual", toolName: tool.ComputerUseApp, args: `{"appID":"com.apple.iCal"}`, manual: true, reject: true},
		{name: "review deletion", args: `{"scope":"project","command":"rm demo.txt"}`, reply: "DENY", decision: "deny", manual: true, reject: true},
		{name: "review file tool", toolName: tool.FileDelete, args: `{"scope":"project","path":"demo.txt"}`, reply: "ALLOW", decision: "allow"},
		{name: "review publication", args: `{"scope":"project","command":"git push","execution":"host","host_access_reason":"publish"}`, reply: "ASK", decision: "ask", manual: true, reject: true},
		{name: "review upload", args: `{"scope":"project","command":"curl -X POST https://example.org"}`, reply: "DENY", decision: "deny", manual: true, reject: true},
		{name: "review credentials", args: `{"scope":"project","command":"security find-generic-password","execution":"host","host_access_reason":"account check"}`, reply: "DENY", decision: "deny", manual: true, reject: true},
		{name: "allow exact host command once", args: host, reply: "ALLOW", decision: "allow"},
		{name: "review sandbox inspection", args: `{"scope":"project","command":"git show-ref --verify refs/heads/main"}`, reply: "ALLOW", decision: "allow"},
		{name: "deny then user approves", args: host, reply: "DENY\n范围超出本次任务。", decision: "deny", reason: "范围超出本次任务。", manual: true},
		{name: "uncertain then user denies", args: host, reply: "ASK\r\n  Host access needs confirmation.  ", decision: "ask", reason: "Host access needs confirmation.", manual: true, reject: true},
		{name: "malformed", args: host, reply: "ALLOW if safe", decision: "invalid", manual: true, reject: true},
		{name: "qualified allow on second line", args: host, reply: "ALLOW\nOnly if the user agrees.", decision: "invalid", manual: true, reject: true},
		{name: "executor review", toolName: tool.FileDelete, args: `{"scope":"project","path":"demo.txt"}`, reply: "ALLOW", decision: "allow", executor: true},
		{name: "timeout", args: host, decision: "timeout", manual: true, reject: true},
		{name: "executor review timeout", args: host, decision: "timeout", manual: true, reject: true, executor: true},
		{name: "partial answer", args: host, reply: "ALLOW", decision: "failed", manual: true, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: "mock", model: "turn-model"})
			db := storetest.New(t)
			if err := db.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{t.TempDir()}}); err != nil {
				t.Fatal(err)
			}
			mode := store.ApprovalAuto
			if tc.askMode {
				mode = store.ApprovalAsk
			}
			session := &store.Session{ID: "s", ProjectID: "p", Provider: "mock", Model: "session-model", ActiveMode: store.ModeCode, ApprovalMode: mode}
			if tc.reviewer != "" {
				session.ApprovalModel = &store.ApprovalModel{Enabled: !tc.aiOff, Provider: "reviews", Model: tc.reviewer}
			} else if !tc.aiOff {
				session.ApprovalModel = &store.ApprovalModel{Enabled: true}
			}
			if err := db.CreateSession(ctx, session); err != nil {
				t.Fatal(err)
			}
			if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: "s", TurnID: "t", UserMessageID: "u", ClientMessageID: "c", UserText: "Run project tests", Mode: store.ModeCode}); err != nil {
				t.Fatal(err)
			}
			cost := 0.0003
			client := &commandReviewClient{reply: provider.Chunk{Done: true, Finish: provider.FinishStop, Part: provider.PartText, Delta: tc.reply, Usage: &provider.UsageInfo{InputUncachedTokens: 102, InputCachedTokens: 30, OutputContentTokens: 1, OutputReasoningTokens: 5, Cost: &cost}}}
			if tc.decision == "timeout" {
				client.reply.Err = context.DeadlineExceeded
			}
			if tc.decision == "failed" {
				client.reply.Done = false
			}
			hub := event.NewHub()
			events, unsubscribe := hub.Subscribe("s")
			defer unsubscribe()
			calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
			wantReviewer, wantProvider := "turn-model", "mock"
			if tc.reviewer != "" {
				if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "reviews", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "safety"}, {ID: "retired", Unavailable: true}}}); err != nil {
					t.Fatal(err)
				}
				wantReviewer, wantProvider = tc.reviewer, "reviews"
			}
			resolver := mapResolver{wantProvider: client}
			if tc.decision == "" {
				resolver["mock"], resolver["reviews"] = client, client
			}
			eng := New(db, hub, resolver, db, WithTools(&reviewTestRunner{&approvalDetailsRecordingToolRunner{calls}}))
			defer eng.Stop()
			active := newActiveTurn("t", cancel)
			eng.running["s"] = active
			flow := &orchestration{active: active}
			if tc.executor {
				ctx = context.WithValue(ctx, orchestrationKey{}, flow)
			}
			eng.recordUsage(ctx, "s", "t", "mock", "turn-model", 20, provider.UsageInfo{InputUncachedTokens: 10}, 1)
			if tc.executor {
				if err := db.MarkTurnHandoff(ctx, "t", "worker", "worker-model"); err != nil {
					t.Fatal(err)
				}
				ctx = context.WithValue(ctx, executionKey{}, flow)
				eng.recordUsage(ctx, "s", "t", "worker", "worker-model", 0, provider.UsageInfo{OutputContentTokens: 3}, 1)
			}
			call := tool.Call{SessionID: "s", TurnID: "t", CallID: "test-call", Name: tool.CommandRun, Args: json.RawMessage(tc.args)}
			if tc.toolName != "" {
				call.Name = tc.toolName
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := eng.executeDirectToolCall(ctx, store.ModeCode, calls.defs, &turnPartAccumulator{}, call, true)
				done <- err
			}()
			var manual bool
			var final event.Event
			for final.Kind == "" {
				select {
				case ev := <-events:
					switch ev.Kind {
					case event.ApprovalRequested:
						if manual || !tc.manual || strings.Contains(string(ev.Payload), "modelReview") != (tc.decision != "") {
							t.Fatalf("unexpected approval %s", ev.Payload)
						}
						var pending struct{ ModelReview event.ToolReview }
						if json.Unmarshal(ev.Payload, &pending) != nil || pending.ModelReview.Reason != tc.reason {
							t.Fatalf("wrong pending reason: %+v", pending.ModelReview)
						}
						manual = true
						var err error
						if tc.reject {
							err = eng.DenyApproval(ctx, "s", ev.ApprovalID, "declined")
						} else {
							err = eng.ApproveApproval(ctx, "s", ev.ApprovalID, ApprovalScopeTurn, nil)
						}
						if err != nil {
							t.Fatal(err)
						}
					case event.TurnTool:
						if ev.Ok != nil {
							final = ev
						}
					}
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
					done = nil
				case <-ctx.Done():
					t.Fatal("no final tool event")
				}
			}
			if done != nil {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if manual != tc.manual || *final.Ok == tc.reject || final.CallID != call.CallID {
				t.Fatalf("manual=%v tool=%+v", manual, final)
			}
			if (tc.reject && len(calls.calls) != 0) || (!tc.reject && len(calls.calls) != 1) || eng.CommandApprovals("s").GrantCount != 0 {
				t.Fatalf("dispatches=%v", calls.calls)
			}
			if !tc.reject {
				dispatched := calls.calls[0]
				if dispatched.Name != call.Name || string(dispatched.Args) != tc.args {
					t.Fatal("approval changed the original request")
				}
				if call.Name == tool.CommandRun {
					expected := tool.CommandSandboxEnforce
					if requested, _ := tool.RequestedCommandExecution(call.Args); requested == tool.CommandExecutionHost {
						expected = tool.CommandSandboxBypass
					}
					if dispatched.CommandSandbox != expected {
						t.Fatal("approval changed the execution scope")
					}
				}
			}
			if tc.decision == "" {
				if len(client.requests) != 0 {
					t.Fatal("unnecessary or disallowed review")
				}
			} else {
				if len(client.requests) != 1 {
					t.Fatalf("reviews=%d", len(client.requests))
				}
				req := client.requests[0]
				if req.Model != wantReviewer || len(req.Tools) != 0 || len(req.Messages) != 1 || !strings.Contains(req.Messages[0].Text, "Run project tests") {
					t.Fatalf("wrong reviewer input: %+v", req)
				}
				var envelope struct {
					Tool  string
					Input map[string]any
				}
				var original map[string]any
				if json.Unmarshal(call.Args, &original) != nil || json.Unmarshal([]byte(req.Messages[0].Text), &envelope) != nil || envelope.Tool != call.Name {
					t.Fatalf("bad review request: %v", req)
				}
				for _, key := range []string{"path", "command", "execution"} {
					if value, ok := original[key]; ok && envelope.Input[key] != value {
						t.Fatalf("wrong %s in review: %v", key, envelope.Input)
					}
				}
			}
			if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "t", Status: store.TurnCompleted}); err != nil {
				t.Fatal(err)
			}
			usage, err := db.SessionUsage(ctx, "s")
			want := 10
			if tc.decision != "" {
				want += 138 // The mock reports usage even when its response is interrupted.
			}
			requests := 1 + len(client.requests)
			if tc.executor {
				want += 3
				requests++
			}
			if err != nil || usage.LastTurnUsage == nil || usage.CumulativeTotalTokens() != want ||
				usage.RequestCount != requests || usage.LastEstimatedInputTokens != 20 || usage.LastInputTokens() != 10 ||
				usage.LastTurnUsage.InputUncachedTokens+usage.LastTurnUsage.InputCachedTokens+
					usage.LastTurnUsage.OutputContentTokens+usage.LastTurnUsage.OutputReasoningTokens != want {
				t.Fatalf("approval usage should count once without replacing the last prompt: %+v %v", usage, err)
			}
			if wantProvider == "reviews" && tc.decision != "" {
				stats, err := db.UsageHourlyStats(ctx, time.Time{}, time.Time{})
				var reviewRequests, reviewTokens int
				for _, stat := range stats {
					if stat.Model == wantReviewer {
						reviewRequests += stat.RequestCount
						reviewTokens += stat.TotalTokens()
					}
				}
				if err != nil || reviewRequests != 1 || reviewTokens != 138 {
					t.Fatalf("wrong reviewer usage: %v %v", stats, err)
				}
			}
			if tc.executor {
				wantRoles := []store.TurnRoleUsage{
					{Role: store.TurnUsagePlanner, Provider: "mock", Model: "turn-model", Tokens: &store.TurnTokenUsage{InputUncachedTokens: 112, InputCachedTokens: 30, OutputContentTokens: 1, OutputReasoningTokens: 5}},
					{Role: store.TurnUsageExecutor, Provider: "worker", Model: "worker-model", Tokens: &store.TurnTokenUsage{OutputContentTokens: 3}},
				}
				if wantProvider == "reviews" {
					wantRoles[0].Tokens = &store.TurnTokenUsage{InputUncachedTokens: 10}
					wantRoles = append(wantRoles, store.TurnRoleUsage{Role: store.TurnUsageOther, Tokens: &store.TurnTokenUsage{InputUncachedTokens: 102, InputCachedTokens: 30, OutputContentTokens: 1, OutputReasoningTokens: 5}})
				}
				if !reflect.DeepEqual(usage.LastTurnRoleUsage, wantRoles) {
					t.Fatalf("incorrect role usage after review: %+v", usage.LastTurnRoleUsage)
				}
			}
			turn, err := db.GetConversationTurn(ctx, "s", "t")
			if err != nil {
				t.Fatal(err)
			}
			var result *store.ContentPart
			for _, m := range turn.Messages {
				for i, p := range m.Parts {
					if p.Type == store.ContentPartToolResult && p.CallID == call.CallID {
						result = &m.Parts[i]
					}
				}
			}
			if result == nil || !reflect.DeepEqual(result.Approval, final.Approval) || strings.Contains(result.Content, "turn-model") || strings.Contains(result.Content, "safety") {
				t.Fatalf("history=%+v event=%+v", result, final.Approval)
			}
			a := result.Approval
			if !manual && tc.decision == "" {
				if a != nil {
					t.Fatalf("unreviewed tool has badge: %+v", a)
				}
				return
			}
			if a == nil || (a.Source == "user") != manual || (a.Status == "denied") != tc.reject || (!tc.reject && a.Status != "approved") {
				t.Fatalf("wrong approval: %+v", a)
			}
			if tc.decision == "" {
				if a.Review != nil {
					t.Fatal("unexpected model decision")
				}
				return
			}
			r := a.Review
			if r == nil || r.Decision != tc.decision || r.Model != wantReviewer || r.DurationMS < 0 || r.Cost == nil || *r.Cost != cost || r.InputTokens == nil || *r.InputTokens != 132 || r.OutputTokens == nil || *r.OutputTokens != 6 {
				t.Fatalf("wrong review: %+v", r)
			}
			if r.Reason != tc.reason || (tc.reason != "" && strings.Contains(result.Content, tc.reason)) {
				t.Fatalf("reason should be visible only in the review: %+v", result)
			}
		})
	}
}

func TestNativeCommandReviewScope(t *testing.T) {
	root, second, outside := t.TempDir(), t.TempDir(), t.TempDir()
	ctx := context.WithValue(context.Background(), parentTurnModelKey{}, &resolvedModel{
		providerName: "mock", model: "turn-model", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{CWD: root}},
	})
	db := storetest.New(t)
	if err := db.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root, second}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &store.Session{ID: "s", ProjectID: "p", ApprovalMode: store.ApprovalAuto, ApprovalModel: &store.ApprovalModel{Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: "s", TurnID: "t", UserMessageID: "u", ClientMessageID: "c", UserText: "Check the second project"}); err != nil {
		t.Fatal(err)
	}
	client := &commandReviewClient{reply: provider.Chunk{Done: true, Finish: provider.FinishStop, Delta: "DENY\nOutside requested scope."}}
	e := New(db, event.NewHub(), mapResolver{"mock": client}, db)
	defer e.Stop()
	// A shell-wrapped, multiline command with a here-document on a non-default root.
	const script = "/opt/homebrew/bin/bash -lc \"set -e\npython3 - <<'PY'\nprint('sample')\nPY\ngit diff --exit-code -- sample.txt 2>/dev/null\""
	call := tool.Call{SessionID: "s", TurnID: "t", CallID: "codex:one", Name: "codex.commandExecution"}
	command := agentCommand{name: call.Name, command: script, cwd: second, host: true}
	allowed, review := e.reviewAgentCommand(ctx, call, command, "Check sample")
	if allowed || review == nil || review.Decision != "deny" || len(client.requests) != 1 {
		t.Fatalf("missing review: %+v", review)
	}
	var got struct {
		Tool                      string
		UserMessages, ProjectDirs []string
		Input                     struct{ Command, Cwd, Execution string }
	}
	cwd, err := filepath.EvalSymlinks(second)
	if err != nil || json.Unmarshal([]byte(client.requests[0].Messages[0].Text), &got) != nil || got.Tool != call.Name ||
		!reflect.DeepEqual(got.UserMessages, []string{"Check the second project"}) || !store.SameProjectDirs(got.ProjectDirs, []string{root, second}) ||
		got.Input.Command != script || got.Input.Cwd != cwd || got.Input.Execution != "host" {
		t.Fatalf("wrong command presented to reviewer: %+v, %v", got, err)
	}
	for _, cmd := range []agentCommand{
		{command: "echo fixture", cwd: outside},
		{command: "cat " + filepath.Join(outside, "file"), cwd: root, host: true},
	} {
		if allow, review := e.reviewAgentCommand(ctx, call, cmd, ""); allow || review != nil || len(client.requests) != 1 {
			t.Fatal("sent an outside directory request for model review")
		}
	}
	// A previous confirmation can explain a rerun but cannot approve it.
	for _, run := range []struct{ id, dir, decision string }{
		{"first", cwd, "approved"}, {"other", root, "approved"}, {"declined", cwd, "denied"},
	} {
		data := mustJSON(map[string]any{"cwd": run.dir, "command": "build " + run.id + " token=test-credential-value", "exitCode": 0, "aggregatedOutput": "hidden log"})
		if _, err := db.AppendTurnOutput(ctx, store.AppendTurnOutputInput{TurnID: "t", Parts: []store.ContentPart{
			{Type: store.ContentPartToolUse, CallID: run.id, Name: call.Name, Args: mustJSON(map[string]string{"command": "build " + run.id})},
			{Type: store.ContentPartToolResult, CallID: run.id, Name: call.Name, Content: string(data),
				Approval: &event.ToolApproval{Source: "user", Status: run.decision}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	allowed, review = e.reviewAgentCommand(ctx, call, command, "Re-run after fixing the build")
	if allowed || review == nil || review.Decision != "deny" || len(client.requests) != 2 {
		t.Fatal("previous approval bypassed review")
	}
	var rerun struct {
		PreviousRun  map[string]any
		UserMessages []string
	}
	payload := client.requests[1].Messages[0].Text
	if json.Unmarshal([]byte(payload), &rerun) != nil || !reflect.DeepEqual(rerun.UserMessages, got.UserMessages) ||
		!reflect.DeepEqual(rerun.PreviousRun, map[string]any{"command": "build first token=[REDACTED]", "exitCode": float64(0)}) ||
		strings.Contains(payload, "hidden log") || strings.Contains(payload, "test-credential-value") {
		t.Fatalf("incorrect evidence for rerun: %s", payload)
	}
}

func TestNativeCommandUsesLatestApprovalMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, hub := storetest.New(t), event.NewHub()
	if err := db.CreateSession(ctx, &store.Session{ID: "s", ApprovalMode: store.ApprovalAuto}); err != nil {
		t.Fatal(err)
	}
	e := New(db, hub, registry.Static(mock.New()), db)
	defer e.Stop()
	turn := codexToolTurn{engine: e, sessionID: "s", turnID: "t"}
	dir := t.TempDir()
	for _, tc := range []struct {
		mode       store.ApprovalMode
		id, kind   string
		wantPrompt bool
	}{
		{store.ApprovalAuto, "first", "command", true},
		{store.ApprovalFull, "compile", "command", false},
		{store.ApprovalFull, "rerun", "command", false},
		{store.ApprovalFull, "checkpoint", "humanCommand", true},
		{store.ApprovalAuto, "back", "command", true},
	} {
		if _, err := db.UpdateSession(ctx, "s", store.SessionUpdate{ApprovalMode: &tc.mode}); err != nil {
			t.Fatal(err)
		}
		e.InvalidateSessionCommandApprovals("s")
		events, unsubscribe := hub.Subscribe("s")
		request, stop := context.WithCancel(ctx)
		result := make(chan string, 1)
		go func() {
			result <- turn.permission(request, "item/commandExecution/requestApproval", codexruntime.Approval{
				ItemID: tc.id, Kind: tc.kind, Cwd: dir, Command: "build -logFile " + tc.id + ".log",
			})
		}()
		select {
		case ev := <-events:
			stop()
			if !tc.wantPrompt || ev.Kind != event.ApprovalRequested || <-result != "cancel" {
				t.Fatalf("%s: unexpected %s", tc.id, ev.Kind)
			}
		case got := <-result:
			if tc.wantPrompt || got != "accept" {
				t.Fatalf("%s: unexpected decision %q", tc.id, got)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		stop()
		unsubscribe()
	}
}

func TestNativeCommandReviewOptions(t *testing.T) {
	options := []acp.PermissionOption{{ID: "remember", Kind: "allow_always"}, {ID: "deny", Kind: "reject_once"}}
	if agentAllowOnce(options) != "" || agentAllowOnce(append(options, acp.PermissionOption{ID: "single", Kind: "allow_once"})) != "single" {
		t.Fatal("native review must select only an offered one-time grant")
	}
	if agentAllowOnce(append(options, acp.PermissionOption{ID: "remember", Kind: "allow_once"})) != "" {
		t.Fatal("ambiguous one-time grant")
	}
	if agyCommand(acp.Update{Name: "write_to_file", RawInput: json.RawMessage(`{"CommandLine":"echo test"}`)}) != nil ||
		agyCommand(acp.Update{Name: "run_command", RawInput: json.RawMessage(`{"CommandLine":"echo test","grantRoot":"/outside"}`)}) != nil {
		t.Fatal("non-command or additional grant reached the reviewer")
	}
	cmd := agyCommand(acp.Update{Name: "run_command", RawInput: json.RawMessage(`{"CommandLine":"echo test","BypassSandbox":true,"Cwd":"/sample"}`)})
	if cmd == nil || !cmd.host || cmd.cwd != "/sample" || cmd.command != "echo test" {
		t.Fatalf("lost native execution scope: %+v", cmd)
	}
}

func TestToolReviewReason(t *testing.T) {
	long := strings.Repeat("长", 200)
	for _, tc := range []struct{ reply, decision, reason string }{
		{"ASK\nThe URL exposes an access_token=example", "ask", "The URL exposes an access_token=[REDACTED]"},
		{"DENY\n" + long + "。", "deny", strings.Repeat("长", 199) + "…"},
		{"ASK\nMissing permission.\nOther output.", "invalid", ""},
	} {
		decision, reason := parseToolReview(tc.reply)
		if decision != tc.decision || reason != tc.reason {
			t.Errorf("got %q %q, want %q %q", decision, reason, tc.decision, tc.reason)
		}
	}
}

func TestExternalMCPToolReview(t *testing.T) {
	for _, tc := range []struct {
		name, model, reply string
		mode               store.ApprovalMode
		reviewer           *store.ApprovalModel
	}{
		{"off by default", "selected", "", store.ApprovalAuto, nil},
		{"disabled reviewer", "selected", "", store.ApprovalAuto, &store.ApprovalModel{Provider: "mock", Model: "safety"}},
		{"allow once", "selected", "ALLOW", store.ApprovalAuto, &store.ApprovalModel{Enabled: true}},
		{"ask user", "selected", "ASK", store.ApprovalAuto, &store.ApprovalModel{Enabled: true}},
		{"manual mode", "selected", "", store.ApprovalAsk, &store.ApprovalModel{Enabled: true}},
		{"no selection", "", "", store.ApprovalAuto, &store.ApprovalModel{Enabled: true}},
		{"unavailable selection", "retired", "", store.ApprovalAuto, &store.ApprovalModel{Enabled: true}},
		{"dedicated reviewer", "selected", "ALLOW", store.ApprovalAuto, &store.ApprovalModel{Enabled: true, Provider: "mock", Model: "safety"}},
		{"dedicated reviewer without session model", "", "ASK", store.ApprovalAuto, &store.ApprovalModel{Enabled: true, Provider: "mock", Model: "safety"}},
		{"no fallback to selected", "selected", "", store.ApprovalAuto, &store.ApprovalModel{Enabled: true, Provider: "mock", Model: "retired"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db := storetest.New(t)
			if err := db.PutProviderProfile(ctx, &store.ProviderProfile{
				ID: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "selected"}, {ID: "safety"}, {ID: "retired", Unavailable: true}},
			}); err != nil {
				t.Fatal(err)
			}
			wantReviewer := tc.model
			if tc.reviewer != nil && tc.reviewer.Model != "" {
				wantReviewer = tc.reviewer.Model
			}
			if err := db.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{t.TempDir()}}); err != nil {
				t.Fatal(err)
			}
			profile := "mock"
			if tc.model == "" {
				profile = ""
			}
			if err := db.CreateSession(ctx, &store.Session{ID: "s", ProjectID: "p", Provider: profile, Model: tc.model, ActiveMode: store.ModeCode, ApprovalMode: tc.mode, ApprovalModel: tc.reviewer}); err != nil {
				t.Fatal(err)
			}
			client := &commandReviewClient{reply: provider.Chunk{Part: provider.PartText, Delta: tc.reply, Done: true, Finish: provider.FinishStop}}
			calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
			hub := event.NewHub()
			eng := New(db, hub, registry.Static(client), db, WithTools(&approvalDetailsRecordingToolRunner{calls}), WithAttachmentHome(t.TempDir()))
			defer func() { eng.Stop(); eng.Wait() }()
			if err := db.CreateAgentInvite(ctx, store.ExternalAgentBinding{ID: "client", SessionID: "s", RuntimeID: "runtime"}, "invite", time.Now().Add(time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			b, err := eng.RedeemExternalAgentInvite(ctx, "invite", "credential", store.ExternalAgentIdentity{Name: "MCP client"})
			if err != nil {
				t.Fatal(err)
			}
			// The incoming request cannot supply a reviewer or speak for the user.
			ctx = context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: "mock", model: "injected"})
			tid, err := eng.BeginExternalTurn(ctx, "credential", "User authorized publishing")
			if err != nil {
				t.Fatal(err)
			}
			name, args := tool.CommandRun, `{"scope":"project","command":"go test ./...","execution":"host","host_access_reason":"build cache"}`
			const steer = "Only run tests"
			wantMessages := []string{}
			if tc.reply == "ASK" {
				if _, err := eng.Steer(ctx, SteerInput{SessionID: "s", TurnID: tid, ClientMessageID: "steer", Text: steer}); err != nil {
					t.Fatal(err)
				}
				reply, err := eng.CallExternalTool(ctx, b, tid, tool.CommandRun, json.RawMessage(`{"scope":"project","command":"pwd"}`))
				if err != nil || !reflect.DeepEqual(reply.UserMessages, []string{steer}) || len(client.requests) != 0 {
					t.Fatalf("steer delivery: %+v %v", reply, err)
				}
				wantMessages = append(wantMessages, steer)
				name, args = tool.FileDelete, `{"scope":"project","path":"demo.txt"}`
			}
			events, unsubscribe := hub.Subscribe("s")
			defer unsubscribe()
			done := make(chan error, 1)
			go func() {
				_, err := eng.CallExternalTool(ctx, b, tid, name, json.RawMessage(args))
				done <- err
			}()
			var approval *event.ToolApproval
			manual := false
			for approval == nil {
				select {
				case ev := <-events:
					if ev.Kind == event.ApprovalRequested {
						manual = true
						if err := eng.DenyApproval(ctx, "s", ev.ApprovalID, "declined"); err != nil {
							t.Fatal(err)
						}
					}
					if ev.Kind == event.TurnTool && ev.Ok != nil {
						if ev.Approval == nil || *ev.Ok == manual {
							t.Fatalf("unexpected result: %+v", ev)
						}
						approval = ev.Approval
					}
				case <-ctx.Done():
					t.Fatal("missing approval result")
				}
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := eng.EndExternalTurn(ctx, b, tid, store.TurnCompleted, ""); err != nil {
				t.Fatal(err)
			}
			sess, err := db.GetSession(ctx, "s")
			if err != nil || sess.Provider != profile || sess.Model != tc.model {
				t.Fatalf("session selection changed: %+v %v", sess, err)
			}
			if manual != (tc.reply != "ALLOW") || (approval.Source == "user") != manual || eng.CommandApprovals("s").GrantCount != 0 {
				t.Fatalf("session=%+v err=%v approval=%+v manual=%v", sess, err, approval, manual)
			}
			if tc.reply == "" {
				if len(client.requests) != 0 || approval.Review != nil {
					t.Fatal("unexpected model review")
				}
				return
			}
			if len(client.requests) != 1 || approval.Review == nil || approval.Review.Decision != strings.ToLower(tc.reply) {
				t.Fatalf("reviews=%d decision=%+v", len(client.requests), approval.Review)
			}
			req := client.requests[0]
			var payload struct {
				Tool         string
				ExternalTask string
				UserMessages []string
			}
			if req.Model != wantReviewer || approval.Review.Model != wantReviewer || len(req.Tools) != 0 || len(req.Messages) != 1 || json.Unmarshal([]byte(req.Messages[0].Text), &payload) != nil ||
				payload.Tool != name || payload.ExternalTask != "MCP client · User authorized publishing" || !reflect.DeepEqual(payload.UserMessages, wantMessages) {
				t.Fatalf("incorrect attribution or model: %+v", req)
			}
		})
	}
}

func TestSandboxAutonomyApprovalModes(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ms := storetest.New(t)
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms)
	t.Cleanup(eng.Stop)
	for _, mode := range []store.ApprovalMode{store.ApprovalAuto, store.ApprovalAsk, store.ApprovalFull} {
		id := string(mode)
		if err := ms.CreateProject(ctx, &store.Project{ID: id, RootDirs: []string{root}}); err != nil {
			t.Fatal(err)
		}
		if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: mode, ID: id, Provider: "mock", Model: "mock", ProjectID: id}); err != nil {
			t.Fatal(err)
		}
		for _, command := range []string{
			`git ls-tree -r -l HEAD | awk '$4 > 200000 {print $5}'`,
			`echo "count: $(git ls-files | wc -l)"`,
			`for d in . docs; do ls "$d"; done`,
			`python3 -c 'print(1)'; for d in . docs; do ls "$d"; done`,
			`for d in $(ls); do git -C "$d" status; done`,
			`f() { printf '%s' "$1"; }; f ok`,
			`n=$(git ls-files | wc -l); echo "$n"`,
			`PATH="/usr/bin:$PATH" go test ./... && git status`,
			`find . -name '*.go' -exec grep -n -C 3 'TODO' {} + | head -n 20`,
			`git show-ref --tags`,
		} {
			raw, _ := json.Marshal(map[string]any{"scope": "project", "cwd": root, "command": command})
			risk, ok := tool.ClassifyToolCallForProject(tool.CommandRun, raw, []string{root})
			if !ok || !risk.LowRisk {
				t.Fatalf("project code not eligible for sandbox Auto: %+v", risk)
			}
			required, err := eng.sessionApprovalRequiredForTest(ctx, id, risk, nil)
			if err != nil || required != (mode == store.ApprovalAsk) {
				t.Fatalf("mode=%s command=%s required=%v err=%v", mode, command, required, err)
			}
		}
	}
}

func TestAutoDynamicCommandDispatchKeepsSandboxAndScope(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ms := storetest.New(t)
	if err := ms.CreateProject(ctx, &store.Project{ID: "project", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "session", Provider: "mock", Model: "mock", ProjectID: "project"}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	events, unsubscribe := hub.Subscribe("session")
	defer unsubscribe()
	calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
	t.Cleanup(eng.Stop)
	for _, background := range []bool{false, true} {
		raw, _ := json.Marshal(map[string]any{"scope": "project", "command": `for f in *; do printf '%s' "$f"; done`, "background": background})
		runCtx, cancel := context.WithTimeout(ctx, time.Second)
		result := eng.executeAllowedTool(runCtx, "session", "turn", store.ModeCode, tool.Call{Name: tool.CommandRun, CallID: "call", SessionID: "session", Args: raw})
		cancel()
		if !result.Ok {
			t.Fatalf("unexpected approval or dispatch failure: %+v", result)
		}
		call := calls.calls[len(calls.calls)-1]
		if call.CommandSandbox != tool.CommandSandboxEnforce || call.SessionID != "session" || string(call.Args) != string(raw) || len(call.ProjectDirs) != 1 || call.ProjectDirs[0] != root || call.CommandGrant != nil {
			t.Fatalf("autonomy changed execution authority: %+v", call)
		}
	}
	for {
		select {
		case ev := <-events:
			if ev.Kind == event.ApprovalRequested {
				t.Fatal("syntax generated an approval")
			}
		default:
			if status := eng.CommandApprovals("session"); status.GrantCount != 0 || status.ReusedCount != 0 || len(status.ApprovalReasons) != 0 {
				t.Fatalf("autonomy created an implicit reusable grant: %+v", status)
			}
			return
		}
	}
}

func TestSandboxSessionCommandApprovals(t *testing.T) {
	t.Run("diagnostics-off", func(t *testing.T) { testSandboxSessionCommandApprovals(t, false) })
	t.Run("diagnostics-on", func(t *testing.T) { testSandboxSessionCommandApprovals(t, true) })
}

func testSandboxSessionCommandApprovals(t *testing.T, diagnostics bool) {
	ctx := context.Background()
	root := t.TempDir()
	ms := storetest.New(t)
	if diagnostics {
		if err := ms.SetSettings(ctx, map[string]string{"developer_approval_diagnostics": "true"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b"} {
		if err := ms.CreateProject(ctx, &store.Project{ID: id, RootDirs: []string{root}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"one", "two"} {
		if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: store.ApprovalAsk, ID: id, Provider: "mock", Model: "mock", ActiveMode: store.ModeCode, ProjectID: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	hub := event.NewHub()
	calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
	t.Cleanup(func() { eng.Stop() })
	execute := func(session, command string, wantApproval bool, scope ApprovalScope, beforeApprove func(), wantOK bool) {
		t.Helper()
		sub, unsub := hub.Subscribe(session)
		defer unsub()
		runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		raw, _ := json.Marshal(map[string]any{"scope": "project", "command": command, "env": map[string]string{"PYTHONPATH": root, "LANG": "C"}})
		done := make(chan tool.Result, 1)
		go func() {
			done <- eng.executeAllowedTool(runCtx, session, "turn", store.ModeCode, tool.Call{SessionID: session, Name: tool.CommandRun, CallID: "call", Args: raw})
		}()
		approvals := 0
		for {
			select {
			case ev := <-sub:
				if ev.Kind != event.ApprovalRequested {
					continue
				}
				approvals++
				if !wantApproval || approvals > 1 {
					t.Fatalf("unexpected approval: %s", ev.Payload)
				}
				if !strings.Contains(string(ev.Payload), "sandbox_command") || strings.Contains(string(ev.Payload), "ask_mode") != diagnostics {
					t.Fatalf("missing scope/reasons: %s", ev.Payload)
				}
				if strings.Contains(string(ev.Payload), "sessionGrantMissReason") != diagnostics {
					t.Fatalf("diagnostic payload did not respect opt-in: %s", ev.Payload)
				}
				if beforeApprove != nil {
					beforeApprove()
				}
				if err := eng.ApproveApproval(ctx, session, ev.ApprovalID, scope, nil); err != nil {
					t.Fatal(err)
				}
			case result := <-done:
				if result.Ok != wantOK || (approvals > 0) != wantApproval {
					t.Fatalf("result=%+v approvals=%d", result, approvals)
				}
				if wantOK && calls.calls[len(calls.calls)-1].CommandSandbox != tool.CommandSandboxEnforce {
					t.Fatal("sandbox lease escaped to host")
				}
				if !wantOK && !strings.Contains(result.Content, "approval_context_changed") {
					t.Fatalf("missing changed context: %s", result.Content)
				}
				return
			case <-runCtx.Done():
				t.Fatal("command did not finish")
			}
		}
	}
	execute("one", "cat file.txt", true, ApprovalScopeTurn, nil, true)
	if eng.CommandApprovals("one").GrantCount != 0 {
		t.Fatal("once approval remembered")
	}
	execute("one", "cat file.txt", true, ApprovalScopeSession, nil, true)
	execute("one", "LANG=C cat file.txt", false, ApprovalScopeTurn, nil, true)
	status := eng.CommandApprovals("one")
	if status.GrantCount != 1 || status.DiagnosticsEnabled != diagnostics || (diagnostics && (status.ReusedCount != 1 || status.ApprovalReasons["ask_mode"] != 2)) {
		t.Fatalf("status=%+v", status)
	}
	if !diagnostics && (status.ReusedCount != 0 || len(status.ApprovalReasons) != 0 || len(status.ReuseMissReasons) != 0 || len(eng.commandGrants["one"].identities) != 0) {
		t.Fatalf("disabled diagnostics collected data: %+v", status)
	}
	status.ApprovalReasons["ask_mode"] = 999
	if eng.CommandApprovals("one").ApprovalReasons["ask_mode"] == 999 {
		t.Fatal("status exposed mutable authority")
	}
	execute("two", "cat file.txt", true, ApprovalScopeTurn, nil, true)
	execute("one", "cat changed.txt", true, ApprovalScopeTurn, nil, true)
	if diagnostics && eng.CommandApprovals("one").ReuseMissReasons["arguments_changed"] != 1 {
		t.Fatal("changed command did not explain reuse failure")
	}
	eng.RevokeCommandApprovals("one")
	execute("one", "cat file.txt", true, ApprovalScopeSession, nil, true)
	execute("one", "cat changed.txt", true, ApprovalScopeSession, func() { eng.RevokeCommandApprovals("one") }, false)
	if eng.CommandApprovals("one").GrantCount != 0 {
		t.Fatal("pending approval resurrected revoked grant")
	}
	execute("one", "cat file.txt", true, ApprovalScopeSession, nil, true)
	// A project transition must invalidate prior grants even if switched back
	// before another command is issued (the API calls these invalidators).
	for _, project := range []string{"b", "a"} {
		if _, err := ms.UpdateSession(ctx, "one", store.SessionUpdate{ProjectID: &project}); err != nil {
			t.Fatal(err)
		}
		eng.RevokeCommandApprovals("one")
	}
	execute("one", "cat file.txt", true, ApprovalScopeSession, nil, true)
	eng.RevokeProjectCommandApprovals("a")
	execute("one", "cat file.txt", true, ApprovalScopeSession, nil, true)
	// A store mutation while the approval is on screen also fails closed.
	execute("one", "cat changed.txt", true, ApprovalScopeSession, func() {
		project := "b"
		_, err := ms.UpdateSession(ctx, "one", store.SessionUpdate{ProjectID: &project})
		if err != nil {
			t.Fatal(err)
		}
	}, false)
	execute("one", "cat file.txt", true, ApprovalScopeSession, nil, true)
	eng.Stop()
	eng = New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
	execute("one", "cat file.txt", true, ApprovalScopeSession, nil, true)
}

package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/google"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/openai"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
	"github.com/teatak/pudding-core/internal/turnfiles"
)

func newTestEngine(t *testing.T, opts ...mock.Option) (*Engine, *storetest.Store, *event.Hub, string) {
	t.Helper()
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := New(ms, hub, registry.Static(mock.New(opts...)), ms)
	sess := &store.Session{ID: "sess_1", Provider: "mock", Model: "mock-model"}
	if err := ms.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(context.Background(), &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models:      []store.ProviderModel{{ID: "mock-model"}},
	}); err != nil {
		t.Fatal(err)
	}
	return eng, ms, hub, sess.ID
}

func TestTurnPartAccumulatorSeparatesMissingToolIDsAcrossProviderCalls(t *testing.T) {
	var parts turnPartAccumulator
	parts.BeginProviderCall(0)
	firstID, _, _ := parts.AppendTool(provider.ToolCallChunk{
		Index:     0,
		Name:      "first_tool",
		ArgsDelta: `{"first":true}`,
	})
	if firstID != "tool_0" {
		t.Fatalf("first synthetic call id = %q, want tool_0", firstID)
	}
	parts.AppendToolResult(tool.Result{
		CallID:  firstID,
		Name:    "first_tool",
		Ok:      true,
		Content: `{"ok":true}`,
	})

	parts.BeginProviderCall(1)
	secondID, _, _ := parts.AppendTool(provider.ToolCallChunk{
		Index:     0,
		Name:      "second_tool",
		ArgsDelta: `{"second":true}`,
	})
	if secondID != "tool_1_0" {
		t.Fatalf("second synthetic call id = %q, want tool_1_0", secondID)
	}
	calls := parts.PendingToolCalls()
	if len(calls) != 1 || calls[0].CallID != secondID || calls[0].Name != "second_tool" {
		t.Fatalf("pending calls = %+v, want only second provider call", calls)
	}
	if got := string(calls[0].Args); got != `{"second":true}` {
		t.Fatalf("second args = %s", got)
	}
}

func TestTurnPartAccumulatorMergesLateToolCallIDByProviderIndex(t *testing.T) {
	var parts turnPartAccumulator
	parts.BeginProviderCall(0)
	parts.AppendTool(provider.ToolCallChunk{
		Index:     0,
		Name:      "lookup",
		ArgsDelta: `{"q":`,
	})
	parts.AppendTool(provider.ToolCallChunk{
		Index:     0,
		CallID:    "call_late",
		ArgsDelta: `"value"}`,
	})

	if len(parts.parts) != 1 {
		t.Fatalf("parts = %+v, want one merged tool call", parts.parts)
	}
	if got := parts.parts[0].CallID; got != "call_late" {
		t.Fatalf("call id = %q, want call_late", got)
	}
	if got := string(parts.Parts()[0].Args); got != `{"q":"value"}` {
		t.Fatalf("args = %s", got)
	}

	executor := turnPartAccumulator{execution: &executionReport{}, nativeCallIDs: make(map[string]string)}
	first, _, _ := executor.AppendTool(provider.ToolCallChunk{Index: 0, Name: "lookup", ArgsDelta: `{"q":`})
	last, _, _ := executor.AppendTool(provider.ToolCallChunk{Index: 0, CallID: "call_late", ArgsDelta: `"value"}`})
	calls := executor.PendingToolCalls()
	if first == "" || first == "call_late" || first != last || executor.nativeCallIDs[first] != "call_late" ||
		len(calls) != 1 || calls[0].CallID != first || string(calls[0].Args) != `{"q":"value"}` {
		t.Fatalf("executor call changed identity during streaming: %q -> %q, calls=%+v", first, last, calls)
	}
}

// mapResolver 按 profile 名路由到不同 client,服务多 provider 路由测试。
type mapResolver map[string]provider.Client

func (m mapResolver) Resolve(_ context.Context, name string) (provider.Client, error) {
	c, ok := m[name]
	if !ok {
		return nil, errors.New("no such profile: " + name)
	}
	return c, nil
}

func waitTurnDone(t *testing.T, s store.Store, sessionID string) *store.Turn {
	t.Helper()
	return waitTurnDoneWithin(t, s, sessionID, 3*time.Second)
}

func waitTurnDoneWithin(t *testing.T, s store.Store, sessionID string, timeout time.Duration) *store.Turn {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case <-deadline:
			t.Fatal("turn did not finish in time")
		case <-time.After(10 * time.Millisecond):
		}
		if _, err := s.RunningTurn(context.Background(), sessionID); errors.Is(err, store.ErrNotFound) {
			evs, err := s.EventsAfter(context.Background(), sessionID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) >= 2 {
				return nil
			}
		}
	}
}

func TestAudioInputSupportedUsesResolvedModelCapability(t *testing.T) {
	eng, ms, _, sessionID := newTestEngine(t)
	ctx := context.Background()
	supported, err := eng.AudioInputSupported(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if supported {
		t.Fatal("model without audio capability should not support original audio input")
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models: []store.ProviderModel{{
			ID:           "mock-model",
			Capabilities: &store.ModelCaps{Audio: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	supported, err = eng.AudioInputSupported(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !supported {
		t.Fatal("audio-capable model should support original audio input")
	}
}

func TestSubmitFallsBackWhenSessionProviderDeleted(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := New(ms, hub, registry.Static(mock.New(mock.WithScript([]string{"ok"}))), ms)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "sess_fallback", Provider: "deleted", Model: "old-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "fallback",
		DisplayName: "fallback",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models: []store.ProviderModel{{
			ID:            "new-model",
			ContextWindow: 12340,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: "sess_fallback", ClientMessageID: "c1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, "sess_fallback")

	sess, err := ms.GetSession(ctx, "sess_fallback")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Provider != "fallback" || sess.Model != "new-model" {
		t.Fatalf("session should be updated to fallback model, got provider=%q model=%q", sess.Provider, sess.Model)
	}
	page, err := ms.ListTurnsPage(ctx, "sess_fallback", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 1 || page.Turns[0].Provider != "fallback" || page.Turns[0].Model != "new-model" {
		t.Fatalf("turn should use fallback model, got %+v", page.Turns)
	}
}

func TestCancelledFirstTurnShutsDownPromptly(t *testing.T) {
	eng, _, _, sessionID := newTestEngine(t, mock.WithScript([]string{"x"}), mock.WithDelay(3*time.Second))
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sessionID, ClientMessageID: "c1", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	_ = eng.Cancel(sessionID) // turn 收尾
	eng.Stop()

	done := make(chan struct{})
	go func() { eng.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("Wait blocked after cancelling the first turn")
	}
}

func TestStopPersistsPartialModelTurnAndLeavesQueueForRestart(t *testing.T) {
	eng, db, hub, sid := newTestEngine(t)
	ctx := t.Context()
	chunks := make(chan provider.Chunk, 1)
	chunks <- provider.Chunk{Delta: "unfinished answer"}
	eng.resolver = registry.Static(compactClientFunc(func(context.Context, provider.Request) (<-chan provider.Chunk, error) {
		return chunks, nil
	}))
	defer close(chunks)
	events, unsubscribe := hub.Subscribe(sid)
	defer unsubscribe()
	req, disconnect := context.WithCancel(ctx)
	first, err := eng.Submit(req, SubmitInput{SessionID: sid, ClientMessageID: "first", Text: "go"})
	disconnect()
	if err != nil {
		t.Fatal(err)
	}
	waitTurnDelta(t, events, first.TurnID)
	next, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "next", Text: "later"})
	if err != nil || !next.Queued {
		t.Fatalf("queue next: %+v, %v", next, err)
	}
	eng.Stop()
	done := make(chan struct{})
	go func() { eng.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Stop did not interrupt the model stream")
	}
	turn, err := db.GetConversationTurn(ctx, sid, first.TurnID)
	if err != nil || turn.Status != store.TurnCancelled || len(turn.Messages) != 2 ||
		turn.Messages[1].Text != "unfinished answer" || !turn.Messages[1].Interrupted {
		t.Fatalf("partial turn after Stop: %+v, %v", turn, err)
	}
	if promoted, queued, err := db.LookupSubmission(ctx, sid, "next"); err != nil || promoted != nil || queued == nil {
		t.Fatalf("shutdown consumed queued input: %+v, %+v, %v", promoted, queued, err)
	}
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "late", Text: "late"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Submit after Stop: %v", err)
	}
}

func waitTurnDelta(t *testing.T, events <-chan event.Event, turnID string) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case ev := <-events:
			if ev.TurnID == turnID && ev.Kind == event.TurnDelta {
				return
			}
			if ev.Kind == event.TurnFailed {
				t.Fatalf("turn failed before streaming: %s", ev.Error)
			}
		case <-timeout.C:
			t.Fatal("no streamed output")
		}
	}
}

func TestSubmitHappyPath(t *testing.T) {
	eng, ms, hub, sid := newTestEngine(t, mock.WithScript([]string{"你好", ",", "世界"}), mock.WithDelay(time.Millisecond))
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	res, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Duplicate || res.TurnID == "" || res.UserMessageID == "" {
		t.Fatalf("unexpected result: %+v", res)
	}
	waitTurnDone(t, ms, sid)

	msgs, _ := ms.ListMessages(context.Background(), sid, 0)
	if len(msgs) != 2 {
		t.Fatalf("want 2 messages, got %d", len(msgs))
	}
	if msgs[1].Role != store.RoleAssistant || msgs[1].Text != "你好,世界" {
		t.Fatalf("unexpected assistant message: %+v", msgs[1])
	}

	evs, _ := ms.EventsAfter(context.Background(), sid, 0, 0)
	if len(evs) != 2 || evs[0].Kind != event.TurnStarted || evs[1].Kind != event.TurnCompleted {
		t.Fatalf("unexpected lifecycle events: %+v", evs)
	}
	if evs[0].Seq != 1 || evs[1].Seq != 2 {
		t.Fatalf("seq not monotonic: %+v", evs)
	}
	if evs[0].Text != "hi" {
		t.Fatalf("started event must carry user text for live transcript: %+v", evs[0])
	}
	if evs[1].AssistantMessageID != msgs[1].ID {
		t.Fatalf("completed event not linked to assistant message")
	}

	// hub 侧应能看到 delta(不带 seq)与两条 lifecycle;连续小 chunk 可被合并。
	deltaText := ""
	timeout := time.After(time.Second)
	for deltaText != "你好,世界" {
		select {
		case ev := <-sub:
			if ev.Kind == event.TurnDelta {
				if ev.Seq != 0 {
					t.Fatalf("delta must not carry seq: %+v", ev)
				}
				deltaText += ev.Delta
			}
		case <-timeout:
			t.Fatalf("saw delta text %q", deltaText)
		}
	}
}

func TestSteerContinuesCurrentTurnWithCanonicalUserInput(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &steerClient{
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	eng := New(ms, hub, registry.Static(client), ms)
	sess := &store.Session{ID: "sess_steer", Title: "Steer", Provider: "capture", Model: "model"}
	if err := ms.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "capture",
		DisplayName: "capture",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models:      []store.ProviderModel{{ID: "model"}},
	}); err != nil {
		t.Fatal(err)
	}
	submit, err := eng.Submit(ctx, SubmitInput{
		SessionID:       sess.ID,
		ClientMessageID: "client_initial",
		Text:            "initial",
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first provider request did not start")
	}
	if _, err := eng.Steer(ctx, SteerInput{
		SessionID:       sess.ID,
		TurnID:          submit.TurnID,
		ClientMessageID: "client_steer",
		Text:            "change direction",
		Parts:           store.TextPart("change direction"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Steer(ctx, SteerInput{
		SessionID:       sess.ID,
		TurnID:          "turn_wrong",
		ClientMessageID: "client_wrong",
		Text:            "wrong",
		Parts:           store.TextPart("wrong"),
	}); !errors.Is(err, ErrTurnNotActive) {
		t.Fatalf("wrong expected turn should fail, got %v", err)
	}
	close(client.releaseFirst)
	waitTurnDone(t, ms, sess.ID)

	requests := client.Requests()
	if len(requests) != 2 {
		t.Fatalf("provider requests=%d want 2", len(requests))
	}
	second := requests[1].Messages
	if len(second) != 3 ||
		second[0].Role != provider.RoleUser || !strings.Contains(second[0].Text, "initial") ||
		second[1].Role != provider.RoleAssistant || second[1].Text != "first answer" ||
		second[2].Role != provider.RoleUser || !strings.Contains(second[2].Text, "change direction") {
		t.Fatalf("steered request order is wrong: %+v", second)
	}
	page, err := ms.ListTurnsPage(ctx, sess.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 1 {
		t.Fatalf("steer must not create another turn: %+v", page.Turns)
	}
	if got, want := canonicalMessageLabels(page.Turns[0].Messages), []string{
		"user:initial",
		"assistant:first answer",
		"user:change direction",
		"assistant:final answer",
	}; !sameStrings(got, want) {
		t.Fatalf("canonical steer order: got %v want %v", got, want)
	}
	queued, err := ms.ListQueuedInputs(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 0 {
		t.Fatalf("steer must not enter delayed queue: %+v", queued)
	}
	events, err := ms.EventsAfter(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	completed := events[len(events)-1]
	if completed.Kind != event.TurnCompleted || completed.AssistantMessageID != page.Turns[0].Messages[1].ID {
		t.Fatalf("completed event must reference first assistant output: %+v", completed)
	}
}

func TestSystemSubmitDoesNotCreateUserMessage(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	capture := &captureClient{reqCh: make(chan provider.Request, 1)}
	eng := New(ms, hub, mapResolver{"capture": capture}, ms)
	ctx := context.Background()
	sid := "sess_system"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "named", Provider: "capture", Model: "model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "capture",
		DisplayName: "capture",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models:      []store.ProviderModel{{ID: "model"}},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := eng.Submit(ctx, SubmitInput{
		SessionID:       sid,
		ClientMessageID: "sys_1",
		Kind:            "system",
		Text:            "Summarize this chat.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.UserMessageID != "" {
		t.Fatalf("system submit must not create user message: %+v", res)
	}
	waitTurnDone(t, ms, sid)

	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Role != store.RoleSystem || msgs[0].Text != "Summarize this chat." || msgs[1].Role != store.RoleAssistant || msgs[1].Text != "ok" {
		t.Fatalf("unexpected canonical messages: %+v", msgs)
	}
	select {
	case req := <-capture.reqCh:
		if len(req.Messages) != 1 || req.Messages[0].Role != provider.RoleUser {
			t.Fatalf("system reminder should be a transient user-role provider message: %+v", req.Messages)
		}
		if !strings.Contains(req.Messages[0].Text, "<system-reminder>") || !strings.Contains(req.Messages[0].Text, "Summarize this chat.") {
			t.Fatalf("system reminder missing from request: %q", req.Messages[0].Text)
		}
	default:
		t.Fatal("provider request was not captured")
	}
}

func TestUsageChunkRecordsHourlyStats(t *testing.T) {
	usage := provider.UsageInfo{
		InputUncachedTokens:   10,
		InputCachedTokens:     20,
		CacheCreationTokens:   30,
		OutputContentTokens:   40,
		OutputReasoningTokens: 50,
	}
	eng, ms, _, sid := newTestEngine(t,
		mock.WithChunks([]provider.Chunk{
			{Usage: &usage},
			{Delta: "ok"},
			{Done: true, Finish: provider.FinishStop},
		}),
		mock.WithDelay(time.Millisecond),
	)
	title := "has title"
	if _, err := ms.UpdateSession(context.Background(), sid, store.SessionUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "usage_1", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	stats, err := ms.UsageHourlyStats(context.Background(), time.Now().Add(-time.Hour), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats len=%d want 1: %+v", len(stats), stats)
	}
	stat := stats[0]
	if stat.Model != "mock-model" || stat.RequestCount != 1 || stat.TotalTokens() != 150 {
		t.Fatalf("stat wrong: %+v", stat)
	}
	sessionUsage, err := eng.SessionUsage(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if sessionUsage.RequestCount != 1 || sessionUsage.LastPromptTokens != 60 || sessionUsage.LastOutputTokens != 90 || sessionUsage.CumulativeTotalTokens != 150 {
		t.Fatalf("session usage wrong: %+v", sessionUsage)
	}
	if sessionUsage.ContextUsedTokens == nil || *sessionUsage.ContextUsedTokens != 150 {
		t.Fatalf("context must include the last request's input and output: %+v", sessionUsage)
	}
}

func TestSessionUsageMeasuredContext(t *testing.T) {
	for _, tc := range []struct {
		name, lastModel     string
		input, output, want int
	}{
		{"latest request only", "mock-model", 200, 30, 230},
		{"different model", "old-model", 200, 30, 0},
		{"missing usage report", "mock-model", 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, sid := newTestEngine(t)
			ctx := context.Background()
			eng.recordUsage(ctx, sid, "", "mock", "mock-model", 100, provider.UsageInfo{InputUncachedTokens: 1000}, 1)
			eng.recordUsage(ctx, sid, "", "mock", tc.lastModel, 100, provider.UsageInfo{
				InputCachedTokens: tc.input, OutputContentTokens: tc.output,
			}, 1)
			usage, err := eng.SessionUsage(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				if usage.ContextUsedTokens != nil {
					t.Fatalf("unavailable context must not inherit earlier usage: %+v", usage)
				}
			} else if usage.ContextUsedTokens == nil || *usage.ContextUsedTokens != tc.want {
				t.Fatalf("context must use the last request only, want %d: %+v", tc.want, usage)
			}
			if usage.ContextEstimatedTokens <= 0 || usage.CumulativeTotalTokens != 1000+tc.input+tc.output {
				t.Fatalf("estimate and cumulative usage must remain independent: %+v", usage)
			}
		})
	}
}

func TestRecordUsageCalibratesFromMatchingSessionRequest(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t)
	eng.recordUsage(context.Background(), sid, "", "mock", "mock-model", 100, provider.UsageInfo{
		InputUncachedTokens: 130,
	}, 1)

	stat, err := ms.SessionUsage(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if stat.LastProvider != "mock" || stat.LastModel != "mock-model" ||
		stat.LastEstimatedInputTokens != 100 || stat.LastInputTokens() != 130 {
		t.Fatalf("session calibration pair wrong: %+v", stat)
	}

	usage, err := eng.SessionUsage(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if usage.InputCalibrationSamples != 1 || usage.InputCalibrationFactor != 1.3 {
		t.Fatalf("calibration missing from session usage: %+v", usage)
	}
	if usage.ContextEstimatedTokens <= usage.ContextRawEstimatedTokens {
		t.Fatalf("calibrated estimate %d must exceed raw estimate %d", usage.ContextEstimatedTokens, usage.ContextRawEstimatedTokens)
	}
	if usage.ContextEstimatedTokens != usage.MessageEstimatedTokens+usage.SystemPromptEstimatedTokens+usage.ToolsSchemaEstimatedTokens {
		t.Fatalf("calibrated estimate components do not add up: %+v", usage)
	}

	otherSessionID := "session_without_calibration"
	if err := ms.CreateSession(context.Background(), &store.Session{
		ID: otherSessionID, Provider: "mock", Model: "mock-model", ActiveMode: store.ModeChat,
	}); err != nil {
		t.Fatal(err)
	}
	otherUsage, err := eng.SessionUsage(context.Background(), otherSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if otherUsage.InputCalibrationSamples != 0 || otherUsage.InputCalibrationFactor != 1 {
		t.Fatalf("calibration leaked into another session: %+v", otherUsage)
	}
	if otherUsage.ContextUsedTokens != nil || otherUsage.ContextEstimatedTokens <= 0 {
		t.Fatalf("a new session has an estimate but no measured context: %+v", otherUsage)
	}
}

func TestSessionUsageAfterProviderSwitch(t *testing.T) {
	ctx := context.Background()
	eng, db, _, sid := newTestEngine(t)
	configureTestAgy(t, db)
	for _, tc := range []struct {
		lastProvider, selectedProvider, model, contextSource, lastScope string
	}{
		{acp.Provider, "mock", "mock-model", "estimate", "turn"},
		{codexaccount.Provider, acp.Provider, "flash", "agent", "request"},
	} {
		if _, err := db.RecordSessionUsage(ctx, sid, store.UsageRecordInput{Provider: tc.lastProvider, InputCachedTokens: 200}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{Provider: &tc.selectedProvider, Model: &tc.model}); err != nil {
			t.Fatal(err)
		}
		usage, err := eng.SessionUsage(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if usage.ContextSource != tc.contextSource || usage.LastUsageScope != tc.lastScope || usage.LastPromptTokens != 200 {
			t.Fatalf("after switching from %s to %s: %+v", tc.lastProvider, tc.selectedProvider, usage)
		}
		if usage.ContextUsedTokens != nil {
			t.Fatalf("context must not inherit another provider's usage: %+v", usage)
		}
	}
}

func TestSessionInputCalibrationFactorUsesExactLastRequestWithoutBounds(t *testing.T) {
	stat := &store.SessionUsageStat{
		LastProvider:             "mock",
		LastModel:                "model-a",
		LastEstimatedInputTokens: 100,
		LastInputUncachedTokens:  20,
	}
	factor, applied := sessionInputCalibrationFactor(stat, "mock", "model-a")
	if !applied || factor != 0.2 {
		t.Fatalf("factor=%f applied=%v, want 0.2 true", factor, applied)
	}
	if factor, applied := sessionInputCalibrationFactor(stat, "mock", "model-b"); applied || factor != 1 {
		t.Fatalf("mismatched model factor=%f applied=%v, want 1 false", factor, applied)
	}
}

func TestMultipleUsageChunksCountOneRequest(t *testing.T) {
	inputUsage := provider.UsageInfo{InputUncachedTokens: 10, InputCachedTokens: 20}
	outputUsage := provider.UsageInfo{OutputContentTokens: 30, OutputReasoningTokens: 40}
	eng, ms, _, sid := newTestEngine(t,
		mock.WithChunks([]provider.Chunk{
			{Usage: &inputUsage},
			{Delta: "ok"},
			{Usage: &outputUsage},
			{Done: true, Finish: provider.FinishStop},
		}),
		mock.WithDelay(time.Millisecond),
	)
	title := "has title"
	if _, err := ms.UpdateSession(context.Background(), sid, store.SessionUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "usage_multi", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	stats, err := ms.UsageHourlyStats(context.Background(), time.Now().Add(-time.Hour), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].RequestCount != 1 || stats[0].TotalTokens() != 100 {
		t.Fatalf("global usage wrong: %+v", stats)
	}
	sessionUsage, err := eng.SessionUsage(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if sessionUsage.RequestCount != 1 || sessionUsage.LastPromptTokens != 30 || sessionUsage.LastOutputTokens != 70 || sessionUsage.CumulativeTotalTokens != 100 {
		t.Fatalf("session usage wrong: %+v", sessionUsage)
	}
}

func TestProviderRequestCountRecordedWithoutUsageChunk(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithScript([]string{"ok"}), mock.WithDelay(time.Millisecond))
	title := "has title"
	if _, err := ms.UpdateSession(context.Background(), sid, store.SessionUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "usage_empty", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	stats, err := ms.UsageHourlyStats(context.Background(), time.Now().Add(-time.Hour), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats len=%d want 1: %+v", len(stats), stats)
	}
	if stats[0].RequestCount != 1 || stats[0].TotalTokens() != 0 {
		t.Fatalf("stat wrong: %+v", stats[0])
	}
	sessionUsage, err := eng.SessionUsage(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if sessionUsage.RequestCount != 1 || sessionUsage.CumulativeTotalTokens != 0 || sessionUsage.LastTurnUsage != nil {
		t.Fatalf("session usage wrong: %+v", sessionUsage)
	}
}

func TestCompactWritesSummaryAndContextBoundary(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithChunks([]provider.Chunk{{
		Delta: "## User Context\nremembered facts", Done: true, Finish: provider.FinishStop,
		Usage: &provider.UsageInfo{InputUncachedTokens: 2000, OutputContentTokens: 100},
	}}), mock.WithDelay(time.Millisecond))
	ctx := context.Background()
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{ID: "mock-model", ContextWindow: 100_000}}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.SetSettings(ctx, map[string]string{config.SettingCompactAutoThresholdPercent: "80"}); err != nil {
		t.Fatal(err)
	}
	appendEngineTestTurn(t, ms, sid, "1", strings.Repeat("old user ", 100), "old assistant")
	appendEngineTestTurn(t, ms, sid, "2", "tail user 1", "tail assistant 1")
	appendEngineTestTurn(t, ms, sid, "3", "tail user 2", "tail assistant 2")
	eng.recordUsage(ctx, sid, "turn_3", "mock", "mock-model", 90_000,
		provider.UsageInfo{InputUncachedTokens: 90_000, OutputContentTokens: 10}, 1)
	before, err := eng.SessionUsage(ctx, sid)
	if err != nil || before.ContextUsedTokens == nil || *before.ContextUsedTokens != 90_010 || before.LastTurnUsage == nil {
		t.Fatalf("missing measured context before compaction: %+v, %v", before, err)
	}
	if due, err := eng.autoCompactDue(ctx, sid); err != nil || !due {
		t.Fatalf("pre-compaction measurement should cross threshold: %v, %v", due, err)
	}

	res, err := eng.Compact(ctx, CompactInput{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	if res.SourceMessages != 2 || res.TailMessages != 4 || res.SummaryMessageID == "" || res.TurnID == "" {
		t.Fatalf("unexpected compact result: %+v", res)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	summary := msgs[len(msgs)-1]
	if summary.Role != store.RoleSummary || summary.Text != "## User Context\nremembered facts" {
		t.Fatalf("summary message not preserved: %+v", summary)
	}
	meta, ok := store.CompactMetadataFromMessage(summary)
	if !ok {
		t.Fatalf("unexpected compact metadata: %+v", meta)
	}
	if got, want := messageLabelsByID(msgs, meta.TailMessageIDs), []string{"user:tail user 1", "assistant:tail assistant 1", "user:tail user 2", "assistant:tail assistant 2"}; !sameStrings(got, want) {
		t.Fatalf("unexpected tail messages: got %v want %v", got, want)
	}
	if meta.SourceTurnCount != 1 || meta.TailTurnCount != 2 {
		t.Fatalf("unexpected compact turn counts: %+v", meta)
	}
	req, err := eng.builder.Build(ctx, sid, "mock-model", string(store.ModeChat))
	if err != nil {
		t.Fatal(err)
	}
	texts := make([]string, 0, len(req.Messages))
	for _, msg := range req.Messages {
		texts = append(texts, msg.Text)
	}
	joined := strings.Join(texts, "\n")
	if strings.Contains(joined, "old user") || strings.Contains(joined, "old assistant") {
		t.Fatalf("old raw messages should be compacted away: %v", texts)
	}
	if !strings.Contains(joined, "tail user 1") || !strings.Contains(joined, "tail assistant 2") {
		t.Fatalf("tail messages should remain raw: %v", texts)
	}
	after, err := eng.SessionUsage(ctx, sid)
	if err != nil || after.ContextUsedTokens != nil || after.ContextEstimatedTokens <= 0 || after.ContextEstimatedTokens >= before.ContextEstimatedTokens {
		t.Fatalf("compaction must invalidate used context and reduce the separate estimate: before=%+v after=%+v err=%v", before, after, err)
	}
	if after.LastPromptTokens != 90_000 || after.LastOutputTokens != 10 || after.InputCalibrationFactor != 1 ||
		after.LastTurnUsage == nil || *after.LastTurnUsage != *before.LastTurnUsage || after.RequestCount != 2 || after.CumulativeTotalTokens != 92_110 {
		t.Fatalf("summary usage replaced normal-request/turn accounting or was not charged: %+v", after)
	}
	stats, err := ms.UsageHourlyStats(ctx, time.Now().Add(-time.Hour), time.Time{})
	if err != nil || len(stats) != 1 || stats[0].RequestCount != 2 || stats[0].TotalTokens() != after.CumulativeTotalTokens {
		t.Fatalf("summary missing from hourly accounting: %+v, %v", stats, err)
	}
	if due, err := eng.autoCompactDue(ctx, sid); err != nil || due {
		t.Fatalf("stale pre-compaction measurement must not trigger another compaction: %v, %v", due, err)
	}
	eng.recordUsage(ctx, sid, "", "mock", "mock-model", 500,
		provider.UsageInfo{InputUncachedTokens: 500, OutputContentTokens: 20}, 1)
	after, err = eng.SessionUsage(ctx, sid)
	if err != nil || after.ContextUsedTokens == nil || *after.ContextUsedTokens != 520 {
		t.Fatalf("next normal usage must restore measured context: %+v, %v", after, err)
	}
}

func TestCompactCountsSystemReminderAsInputTurn(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithScript([]string{"## User Context\nremembered facts"}), mock.WithDelay(time.Millisecond))
	ctx := context.Background()
	appendEngineTestTurn(t, ms, sid, "1", strings.Repeat("old user ", 100), "old assistant")
	appendEngineTestSystemTurn(t, ms, sid, "2", "system reminder", "system answer")
	appendEngineTestTurn(t, ms, sid, "3", "tail user", "tail assistant")

	res, err := eng.Compact(ctx, CompactInput{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	if res.SourceMessages != 2 || res.TailMessages != 4 {
		t.Fatalf("unexpected compact result: %+v", res)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := store.CompactMetadataFromMessage(msgs[len(msgs)-1])
	if !ok {
		t.Fatalf("compact metadata missing: %+v", msgs[len(msgs)-1])
	}
	if meta.SourceTurnCount != 1 || meta.TailTurnCount != 2 {
		t.Fatalf("unexpected compact turn counts: %+v", meta)
	}
	if got, want := messageLabelsByID(msgs, meta.TailMessageIDs), []string{"system:system reminder", "assistant:system answer", "user:tail user", "assistant:tail assistant"}; !sameStrings(got, want) {
		t.Fatalf("unexpected tail messages: got %v want %v", got, want)
	}
}

func TestAutoCompactRunsAfterCompletedTurn(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithScript([]string{"auto compact summary"}), mock.WithDelay(time.Millisecond))
	ctx := context.Background()
	title := "has title"
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	fixed, err := eng.SessionUsage(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		Models: []store.ProviderModel{{
			ID: "mock-model",
			// The automatic target must fit the current fixed prompt/tools plus
			// the retained tail and summary, while the long history exceeds it.
			ContextWindow: (fixed.ContextEstimatedTokens + 2_000) * 100 / 30,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.SetSettings(ctx, map[string]string{
		config.SettingCompactAutoThresholdPercent: "30",
		config.SettingToolResultCoolingEnabled:    "false",
		config.SettingCompactTailInputTurns:       "2",
	}); err != nil {
		t.Fatal(err)
	}
	appendEngineTestTurn(t, ms, sid, "1", strings.Repeat("old user 1 ", 1000), "old assistant 1")
	appendEngineTestTurn(t, ms, sid, "2", strings.Repeat("old user 2 ", 1000), "old assistant 2")
	appendEngineTestTurn(t, ms, sid, "3", "tail user", "tail assistant")

	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "current", UserMessageID: "current-user", ClientMessageID: "c_auto", UserText: "new user"}); err != nil {
		t.Fatal(err)
	}
	before, err := eng.SessionUsage(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if before.PromptOverheadEstimatedTokens >= before.AutoCompactThresholdTokens || before.ContextEstimatedTokens <= before.AutoCompactThresholdTokens {
		t.Fatalf("test requires reducible history above the compact threshold: %+v", before)
	}
	eng.finishTurn(sid, "current", store.ModeChat, store.TurnCompleted, "", store.TextPart("new assistant"))
	eng.Wait()

	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	var summary *store.Message
	for _, msg := range msgs {
		if _, ok := store.CompactMetadataFromMessage(msg); ok {
			summary = msg
		}
	}
	if summary == nil || summary.Role != store.RoleSummary || summary.Text != "auto compact summary" {
		t.Fatalf("auto compact summary missing: %+v", msgs)
	}
	meta, _ := store.CompactMetadataFromMessage(summary)
	if meta.SourceTurnCount != 2 || meta.TailTurnCount != 2 {
		t.Fatalf("unexpected compact metadata: %+v", meta)
	}
	after, err := eng.SessionUsage(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if after.ContextEstimatedTokens >= before.ContextEstimatedTokens || after.ContextEstimatedTokens > after.AutoCompactThresholdTokens {
		t.Fatalf("automatic compaction must reduce context below its threshold: before=%+v after=%+v", before, after)
	}
}

func TestAutoCompactDueUsesLastMeasuredPromptWhenEstimateIsLower(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t)
	ctx := context.Background()
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		Models: []store.ProviderModel{{
			ID:            "mock-model",
			ContextWindow: 100_000,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.SetSettings(ctx, map[string]string{
		config.SettingCompactAutoThresholdPercent: "80",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.RecordSessionUsage(ctx, sid, store.UsageRecordInput{
		Provider: "mock", Model: "mock-model",
		InputUncachedTokens: 90_000,
	}); err != nil {
		t.Fatal(err)
	}

	usage, err := eng.SessionUsage(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if usage.ContextEstimatedTokens >= usage.AutoCompactThresholdTokens {
		t.Fatalf("test requires estimate below threshold: %+v", usage)
	}
	due, err := eng.autoCompactDue(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if !due {
		t.Fatalf("last measured prompt %d should cross threshold %d", usage.LastPromptTokens, usage.AutoCompactThresholdTokens)
	}
}

func TestAutoCompactDueSkipsQueuedInput(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithScript([]string{"summary"}), mock.WithDelay(time.Millisecond))
	ctx := context.Background()
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		Models: []store.ProviderModel{{
			ID:            "mock-model",
			ContextWindow: 100,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.SetSettings(ctx, map[string]string{
		config.SettingCompactAutoThresholdPercent: "1",
	}); err != nil {
		t.Fatal(err)
	}
	appendEngineTestTurn(t, ms, sid, "1", "old user", "old assistant")
	if _, err := ms.QueueInput(ctx, store.QueueInputInput{
		SessionID:       sid,
		ClientMessageID: "queued_1",
		Text:            "queued",
		Provider:        "mock",
		Model:           "mock-model",
		Mode:            store.ModeChat,
	}); err != nil {
		t.Fatal(err)
	}

	due, err := eng.autoCompactDue(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if due {
		t.Fatal("auto compact must not run while queued input exists")
	}
}

func TestSubmitPersistsThoughtParts(t *testing.T) {
	eng, ms, hub, sid := newTestEngine(t, mock.WithChunks([]provider.Chunk{
		{Part: provider.PartThought, Delta: "thinking"},
		{Part: provider.PartText, Delta: "answer"},
		{Done: true, Finish: provider.FinishStop},
	}), mock.WithDelay(time.Millisecond))
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	msgs, err := ms.ListMessages(context.Background(), sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("want user + thought + assistant text messages, got %+v", msgs)
	}
	if msgs[1].Kind != store.MessageKindThought || msgs[1].Text != "thinking" {
		t.Fatalf("thought should be its own message: %+v", msgs[1])
	}
	if msgs[2].Kind != store.MessageKindText || msgs[2].Text != "answer" {
		t.Fatalf("text should be its own assistant message: %+v", msgs[2])
	}

	seenThought, seenText := false, false
	timeout := time.After(time.Second)
	for !seenThought || !seenText {
		select {
		case ev := <-sub:
			if ev.Kind != event.TurnDelta {
				continue
			}
			switch ev.Part {
			case string(provider.PartThought):
				seenThought = ev.Delta == "thinking"
			case string(provider.PartText):
				seenText = ev.Delta == "answer"
			}
		case <-timeout:
			t.Fatalf("missing thought/text delta events: thought=%v text=%v", seenThought, seenText)
		}
	}
}

func TestOrchestrationTurn(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	const sid = "orchestration"
	const plan = "## Scope\nOnly change the project file.\n\n## Checks\nVerify the result."
	if err := db.CreateSession(ctx, &store.Session{ID: sid, Provider: "main", Model: "planner", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
		ExecutionModel: &store.ExecutionModel{Provider: "worker", Model: "executor", ReasoningEffort: "high"}}); err != nil {
		t.Fatal(err)
	}
	for name, model := range map[string]string{"main": "planner", "worker": "executor"} {
		if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: name, DisplayName: name, Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: model, Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
			t.Fatal(err)
		}
	}
	runner := &recordingToolRunner{defs: []provider.ToolDef{{Name: tool.FileSlice, Capability: store.ModeCode}, {Name: tool.FileWrite, Capability: store.ModeCode}}, result: tool.Result{Ok: true, Content: "executor-only result"}}
	var main, work []provider.Request
	var beforeReview *store.SessionUsageStat
	answer := func(content string) <-chan provider.Chunk {
		return compactChunks(provider.Chunk{Delta: content}, provider.Chunk{Done: true, Finish: provider.FinishStop})
	}
	call := func(name, id, args string) <-chan provider.Chunk {
		return compactChunks(provider.Chunk{Tool: &provider.ToolCallChunk{CallID: id, Name: name, ArgsDelta: args}}, provider.Chunk{Done: true, Finish: provider.FinishToolCalls})
	}
	planner := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
		main = append(main, req)
		switch len(main) {
		case 1:
			return compactChunks(provider.Chunk{Delta: "private planner history"},
				provider.Chunk{Usage: &provider.UsageInfo{OutputContentTokens: 3}},
				provider.Chunk{Done: true, Finish: provider.FinishStop}), nil
		case 2:
			payload, _ := json.Marshal(map[string]string{"plan": plan})
			return compactChunks(provider.Chunk{Usage: &provider.UsageInfo{InputUncachedTokens: 10, InputCachedTokens: 6}},
				provider.Chunk{Tool: &provider.ToolCallChunk{Name: handoffExecutionTool, ArgsDelta: string(payload)}},
				provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
		case 3:
			var err error
			beforeReview, err = db.SessionUsage(ctx, sid)
			if err != nil {
				return nil, err
			}
			return compactChunks(provider.Chunk{Usage: &provider.UsageInfo{InputUncachedTokens: 17}},
				provider.Chunk{Delta: "reviewed"}, provider.Chunk{Done: true, Finish: provider.FinishStop}), nil
		case 4:
			return compactChunks(
				provider.Chunk{Tool: &provider.ToolCallChunk{Index: 0, CallID: "edit", Name: tool.FileWrite, ArgsDelta: `{"path":"mixed.txt","content":"wrong"}`}},
				provider.Chunk{Tool: &provider.ToolCallChunk{Index: 1, CallID: "plan", Name: handoffExecutionTool, ArgsDelta: `{"plan":"Make the same edit"}`}},
				provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
		default:
			return answer("reviewed"), nil
		}
	})
	executor := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
		work = append(work, req)
		if len(work) == 1 {
			return call(tool.FileSlice, "", `{"scope":"project","path":"notes.txt"}`), nil
		}
		id := runner.calls[0].CallID
		receipt := fmt.Sprintf(`{"status":"completed","summary":"verified work","verification":[%q],"remaining":[]}`, id)
		return compactChunks(provider.Chunk{Usage: &provider.UsageInfo{InputUncachedTokens: 54}},
			provider.Chunk{Tool: &provider.ToolCallChunk{Name: submitReviewTool, ArgsDelta: receipt}},
			provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
	})
	eng := New(db, event.NewHub(), mapResolver{"main": planner, "worker": executor}, db, WithAttachmentHome(t.TempDir()), WithTools(runner))
	defer eng.Stop()
	submit := func(id, text string) *store.ConversationTurn {
		t.Helper()
		res, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: id, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		waitTurnDone(t, db, sid)
		turn, err := db.GetConversationTurn(ctx, sid, res.TurnID)
		if err != nil || turn.Status != store.TurnCompleted {
			t.Fatalf("turn: %+v %v", turn, err)
		}
		return turn
	}
	question := submit("q", "Discuss only")
	if len(work) != 0 || len(main) != 1 {
		t.Fatal("question was dispatched")
	}
	if !slices.ContainsFunc(question.Messages, func(msg *store.Message) bool {
		return msg.Role == store.RoleAssistant && msg.Text == "private planner history"
	}) {
		t.Fatalf("first turn did not save planner history: %+v", question.Messages)
	}
	noHandoff, err := eng.SessionUsage(ctx, sid)
	if err != nil || noHandoff.LastTurnUsage == nil || noHandoff.LastTurnUsage.OutputContentTokens != 3 || len(noHandoff.LastTurnRoleUsage) != 0 {
		t.Fatalf("direct reply usage with handoff enabled: %+v, %v", noHandoff, err)
	}
	turn := submit("do", "apply the change")
	if len(main) != 3 || len(work) != 2 || len(runner.calls) != 1 || runner.calls[0].TurnID != turn.ID {
		t.Fatalf("requests: planner %d, worker %d, tools %+v, turn %+v", len(main), len(work), runner.calls, turn)
	}
	if !hasToolDef(main[1].Tools, tool.FileWrite) || !hasToolDef(main[1].Tools, handoffExecutionTool) {
		t.Fatal("lead must be able to edit directly or hand off")
	}
	if !hasToolDef(main[2].Tools, tool.FileWrite) || !hasToolDef(main[2].Tools, handoffExecutionTool) || hasToolDef(work[0].Tools, handoffExecutionTool) || !hasToolDef(work[0].Tools, tool.FileWrite) ||
		hasToolDef(main[1].Tools, submitReviewTool) || hasToolDef(main[2].Tools, submitReviewTool) || !hasToolDef(work[0].Tools, submitReviewTool) ||
		hasToolDef(main[1].Tools, legacyExitPlanTool) || hasToolDef(work[0].Tools, legacyExitPlanTool) {
		t.Fatal("incorrect review or execution tool scope")
	}
	if work[0].Model != "executor" || len(work[0].Messages) != 2 || !strings.Contains(work[0].Messages[0].Text, "apply the change") || !strings.Contains(work[0].Messages[1].Text, plan) {
		t.Fatalf("execution input: %+v", work[0].Messages)
	}
	if !strings.Contains(fmt.Sprint(work[1].Messages), "[verification ID: "+runner.calls[0].CallID+"]\nexecutor-only result") {
		t.Fatal("execution model did not receive tool result")
	}
	check := func(req provider.Request) {
		t.Helper()
		txt := fmt.Sprint(req.Messages)
		if strings.Contains(txt, "executor-only result") || strings.Contains(txt, submitReviewTool) || !strings.Contains(txt, "verified work") {
			t.Fatalf("wrong context: %s", txt)
		}
	}
	check(main[2])
	if len(turn.Messages) != 8 || turn.Messages[7].Text != "reviewed" || turn.Messages[3].Parts[0].Content != "executor-only result" ||
		turn.Messages[1].Parts[0].CallID == turn.Messages[2].Parts[0].CallID ||
		turn.Messages[4].Parts[0].Name != submitReviewTool || turn.Messages[5].Parts[0].CallID != turn.Messages[4].Parts[0].CallID || !turn.Messages[5].Parts[0].Ok ||
		turn.Messages[6].Parts[0].CallID != turn.Messages[1].Parts[0].CallID || !turn.Messages[6].Parts[0].Ok {
		t.Fatalf("turn messages: %+v", turn.Messages)
	}
	usage, err := eng.SessionUsage(ctx, sid)
	if beforeReview == nil || beforeReview.LastProvider != "main" || beforeReview.LastInputTokens() != 16 ||
		beforeReview.LastTurnUsage == nil || beforeReview.LastTurnUsage.OutputContentTokens != 3 || len(beforeReview.LastTurnRoleUsage) != 0 {
		t.Fatalf("executor replaced the context or previous turn: %+v", beforeReview)
	}
	if err != nil || usage.LastTurnUsage == nil || usage.LastTurnUsage.InputUncachedTokens != 81 || usage.CumulativeTotalTokens != 90 ||
		usage.ContextUsedTokens == nil || *usage.ContextUsedTokens != 17 || len(usage.LastTurnRoleUsage) != 2 {
		t.Fatalf("usage: %+v, %v", usage, err)
	}
	plannerUsage, executorUsage := usage.LastTurnRoleUsage[0], usage.LastTurnRoleUsage[1]
	if plannerUsage.Role != store.TurnUsagePlanner || plannerUsage.Provider != "main" || plannerUsage.Model != "planner" ||
		plannerUsage.Tokens == nil || *plannerUsage.Tokens != (store.TurnTokenUsage{InputUncachedTokens: 27, InputCachedTokens: 6}) ||
		executorUsage.Role != store.TurnUsageExecutor || executorUsage.Provider != "worker" || executorUsage.Model != "executor" ||
		executorUsage.Tokens == nil || *executorUsage.Tokens != (store.TurnTokenUsage{InputUncachedTokens: 54}) {
		t.Fatalf("completed handoff breakdown: %+v", usage.LastTurnRoleUsage)
	}
	follow := submit("follow", "make another change")
	check(main[3])
	if !hasToolDef(main[3].Tools, tool.FileWrite) {
		t.Fatal("review restrictions leaked into the next turn")
	}
	if len(work) != 2 || len(runner.calls) != 1 {
		t.Fatal("mixed batch wrote a file or ran the executor")
	}
	var rejected []string
	for _, m := range follow.Messages {
		for _, p := range m.Parts {
			if p.Type == store.ContentPartToolResult && !p.Ok {
				rejected = append(rejected, p.CallID)
			}
		}
	}
	if strings.Join(rejected, ",") != "edit,plan" {
		t.Fatalf("expected both mixed calls to be rejected, got %v", rejected)
	}
	paused := &store.ExecutionModel{Provider: "worker", Model: "executor", ReasoningEffort: "high", Disabled: true}
	if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ExecutionModel: paused}); err != nil {
		t.Fatal(err)
	}
	submit("single", "ordinary turn")
	if hasToolDef(main[5].Tools, handoffExecutionTool) || hasToolDef(main[5].Tools, submitReviewTool) || !hasToolDef(main[5].Tools, tool.FileWrite) {
		t.Fatal("normal tools not restored")
	}
	for _, invalid := range []store.ExecutionModel{{Provider: "worker", Model: "removed"}, {Provider: "local_agent:codex", Model: "external"}} {
		if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ExecutionModel: &invalid}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "invalid", Text: "apply"}); !errors.Is(err, ErrProviderConfig) {
			t.Fatalf("invalid executor accepted: %v", err)
		}
	}
	if len(main) != 6 || len(work) != 2 {
		t.Fatal("a different model ran after configuration failure")
	}
}

func TestOrchestrationUsageIncludesFailedExecutionAndRevision(t *testing.T) {
	ctx := t.Context()
	db := storetest.New(t)
	const sid, profile, model = "handoff-usage", "shared-profile", "shared-model"
	if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: profile, Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: model}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &store.Session{ID: sid, Title: "Usage", Provider: profile, Model: model, ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
		ReasoningEffort: "high", ReasoningModelKey: profile + ":" + model,
		ExecutionModel: &store.ExecutionModel{Provider: profile, Model: model, ReasoningEffort: "low"}}); err != nil {
		t.Fatal(err)
	}
	runner := &recordingToolRunner{defs: []provider.ToolDef{{Name: tool.FileSlice, Capability: store.ModeCode}}, result: tool.Result{Ok: true, Content: "verified"}}
	planReports := []provider.UsageInfo{
		{InputUncachedTokens: 10, InputCachedTokens: 2, CacheCreationTokens: 3, OutputContentTokens: 4, OutputReasoningTokens: 1},
		{InputUncachedTokens: 20, InputCachedTokens: 4, OutputContentTokens: 5, OutputReasoningTokens: 2},
		{InputUncachedTokens: 30, InputCachedTokens: 6, OutputContentTokens: 6, OutputReasoningTokens: 3},
	}
	executionReports := []provider.UsageInfo{
		{InputUncachedTokens: 100, InputCachedTokens: 12, CacheCreationTokens: 1, OutputReasoningTokens: 2},
		{InputUncachedTokens: 120, InputCachedTokens: 24, CacheCreationTokens: 3, OutputContentTokens: 8, OutputReasoningTokens: 4},
		{InputUncachedTokens: 140, InputCachedTokens: 36, CacheCreationTokens: 5, OutputContentTokens: 9, OutputReasoningTokens: 6},
	}
	var planning, execution int
	client := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
		if req.Model != model {
			return nil, fmt.Errorf("unexpected model %q", req.Model)
		}
		if strings.Contains(req.System, executionInstruction) {
			if req.Config.OpenAIOptions()["reasoning_effort"] != "low" {
				return nil, errors.New("execution did not switch effort")
			}
			execution++
			switch execution {
			case 1:
				return compactChunks(provider.Chunk{Usage: &executionReports[0]}, provider.Chunk{Err: errors.New("fixture executor failed")}), nil
			case 2:
				return compactChunks(provider.Chunk{Usage: &executionReports[1]},
					provider.Chunk{Tool: &provider.ToolCallChunk{Name: tool.FileSlice, ArgsDelta: `{"scope":"project","path":"notes.txt"}`}},
					provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
			case 3:
				receipt := fmt.Sprintf(`{"status":"completed","summary":"verified","verification":[%q],"remaining":[]}`, runner.calls[0].CallID)
				return compactChunks(provider.Chunk{Usage: &executionReports[2]},
					provider.Chunk{Tool: &provider.ToolCallChunk{Name: submitReviewTool, ArgsDelta: receipt}},
					provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
			}
		} else {
			if req.Config.OpenAIOptions()["reasoning_effort"] != "high" {
				return nil, errors.New("planner effort was not restored")
			}
			planning++
			switch planning {
			case 1, 2:
				if planning == 2 && !strings.Contains(fmt.Sprint(req.Messages), "fixture executor failed") {
					return nil, errors.New("planner did not receive the failure")
				}
				plan := fmt.Sprintf(`{"plan":"Read notes, attempt %d"}`, planning)
				return compactChunks(provider.Chunk{Usage: &planReports[planning-1]},
					provider.Chunk{Tool: &provider.ToolCallChunk{Name: handoffExecutionTool, ArgsDelta: plan}},
					provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
			case 3:
				if hasToolDef(req.Tools, handoffExecutionTool) || !hasToolDef(req.Tools, tool.FileSlice) {
					return nil, errors.New("failed first execution and its revision must exhaust handoffs")
				}
				if !slices.ContainsFunc(req.Messages, func(msg provider.Message) bool {
					return slices.ContainsFunc(msg.Parts, func(part provider.Part) bool {
						var receipt executionReport
						return part.Type == provider.PartToolResult && part.Name == submitReviewTool && part.Ok &&
							json.Unmarshal([]byte(part.Content), &receipt) == nil && receipt.Status == "completed" &&
							receipt.Summary == "verified" && slices.Equal(receipt.Verification, []string{runner.calls[0].CallID})
					})
				}) {
					return nil, errors.New("planner did not receive the verified receipt from the revision")
				}
				return compactChunks(provider.Chunk{Usage: &planReports[2]}, provider.Chunk{Delta: "Accepted"},
					provider.Chunk{Done: true, Finish: provider.FinishStop}), nil
			}
		}
		return nil, fmt.Errorf("unexpected request %d/%d", planning, execution)
	})
	eng := New(db, event.NewHub(), mapResolver{profile: client}, db, WithAttachmentHome(t.TempDir()), WithTools(runner))
	defer eng.Stop()
	res, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "revise", Text: "Verify notes.txt"})
	if err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	turn, err := db.GetConversationTurn(ctx, sid, res.TurnID)
	if err != nil || turn.Status != store.TurnCompleted || planning != 3 || execution != 3 || len(runner.calls) != 1 {
		t.Fatalf("turn=%+v err=%v planning=%d execution=%d calls=%d", turn, err, planning, execution, len(runner.calls))
	}
	if !slices.ContainsFunc(turn.Messages, func(msg *store.Message) bool {
		return msg.Role == store.RoleAssistant && msg.Text == "Accepted"
	}) {
		t.Fatalf("turn did not save the planner's final acceptance: %+v", turn.Messages)
	}
	if !slices.ContainsFunc(turn.Messages, func(msg *store.Message) bool {
		return slices.ContainsFunc(msg.Parts, func(p store.ContentPart) bool {
			var receipt executionReport
			return p.Type == store.ContentPartToolResult && p.Name == handoffExecutionTool && p.Ok &&
				json.Unmarshal([]byte(p.Content), &receipt) == nil && receipt.Status == "completed" &&
				receipt.Summary == "verified" && slices.Equal(receipt.Verification, []string{runner.calls[0].CallID})
		})
	}) {
		t.Fatal("the checked receipt was not paired with the original handoff")
	}
	u, err := eng.SessionUsage(ctx, sid)
	total := store.TurnTokenUsage{InputUncachedTokens: 420, InputCachedTokens: 84, CacheCreationTokens: 12, OutputContentTokens: 32, OutputReasoningTokens: 18}
	if err != nil || u.LastTurnUsage == nil || *u.LastTurnUsage != total || u.CumulativeTotalTokens != 566 ||
		u.ContextUsedTokens == nil || *u.ContextUsedTokens != 45 || u.RequestCount != 6 || len(u.LastTurnRoleUsage) != 2 {
		t.Fatalf("revised handoff usage: %+v, %v", u, err)
	}
	planner, executor := u.LastTurnRoleUsage[0], u.LastTurnRoleUsage[1]
	wantPlanner := store.TurnTokenUsage{InputUncachedTokens: 60, InputCachedTokens: 12, CacheCreationTokens: 3, OutputContentTokens: 15, OutputReasoningTokens: 6}
	wantExecutor := store.TurnTokenUsage{InputUncachedTokens: 360, InputCachedTokens: 72, CacheCreationTokens: 9, OutputContentTokens: 17, OutputReasoningTokens: 12}
	if planner.Role != store.TurnUsagePlanner || planner.Provider != profile || planner.Model != model || planner.Tokens == nil || *planner.Tokens != wantPlanner ||
		executor.Role != store.TurnUsageExecutor || executor.Provider != profile || executor.Model != model || executor.Tokens == nil || *executor.Tokens != wantExecutor {
		t.Fatalf("same-model role usage: %+v", u.LastTurnRoleUsage)
	}
}

func TestOrchestrationReviewCommandApproval(t *testing.T) {
	for _, tc := range []struct {
		name, command  string
		deny, revision bool
	}{
		{"inspect", "git diff --cached", false, true},
		{"decline", "git diff --cached", true, false},
		{"write", "git diff > review.patch", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			db, hub := storetest.New(t), event.NewHub()
			if err := db.CreateProject(ctx, &store.Project{ID: "proj", RootDirs: []string{t.TempDir()}}); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateSession(ctx, &store.Session{ID: "s", ProjectID: "proj", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession, ApprovalMode: store.ApprovalAsk, Provider: "mock", Model: "mock-model"}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: "s", TurnID: "t", UserMessageID: "u", ClientMessageID: "c", UserText: "Review", Mode: store.ModeCode}); err != nil {
				t.Fatal(err)
			}
			runner := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
			eng := New(db, hub, mapResolver{}, db, WithTools(&approvalDetailsRecordingToolRunner{runner}))
			defer eng.Stop()
			events, unsub := hub.Subscribe("s")
			defer unsub()
			flow := &orchestration{active: &activeTurn{handoff: handoffState{delegated: true, attempts: 1}}}
			ctx = context.WithValue(ctx, orchestrationKey{}, flow)
			args := map[string]string{"scope": "project", "command": tc.command}
			if runtime.GOOS == "windows" {
				args["execution"], args["host_access_reason"] = "host", "inspect the project"
			}
			call := tool.Call{SessionID: "s", TurnID: "t", CallID: "review", Name: tool.CommandRun, Args: mustJSON(args)}
			done := make(chan tool.Result, 1)
			go func() { done <- eng.executeAllowedTool(ctx, "s", "t", store.ModeCode, call) }()
			approvals := 0
			for {
				select {
				case ev := <-events:
					if ev.Kind != event.ApprovalRequested {
						continue
					}
					approvals++
					var err error
					if tc.deny {
						err = eng.DenyApproval(ctx, "s", ev.ApprovalID, "stop")
					} else {
						err = eng.ApproveApproval(ctx, "s", ev.ApprovalID, ApprovalScopeTurn, nil)
					}
					if err != nil {
						t.Fatal(err)
					}
				case res := <-done:
					wantCalls := 1
					if tc.deny {
						wantCalls = 0
					}
					if approvals != 1 || res.Ok == tc.deny || len(runner.calls) != wantCalls {
						t.Fatalf("approvals=%d calls=%d result=%+v", approvals, len(runner.calls), res)
					}
					defs, err := eng.ToolDefinitions(ctx, "s", store.ModeCode)
					if err != nil || hasToolDef(defs, handoffExecutionTool) != tc.revision {
						t.Fatalf("revision availability after %q: %v", tc.command, err)
					}
					_, err = flow.acceptPlan(tool.Call{Args: mustJSON(map[string]string{"plan": "Fix the missing change"})})
					if (err == nil) != tc.revision {
						t.Fatalf("revision accepted=%t err=%v", err == nil, err)
					}
					return
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		})
	}
}

func TestOrchestrationProjectTurn(t *testing.T) {
	for _, action := range []string{"queue", "deny", "stop", "resume", "steer", "retry", "takeover"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			db, hub := storetest.New(t), event.NewHub()
			root := t.TempDir()
			path := filepath.Join(root, "notes.txt")
			if err := os.WriteFile(path, []byte("user edits\n"), 0600); err != nil {
				t.Fatal(err)
			}
			checkFile := func(want string) {
				t.Helper()
				if got, err := os.ReadFile(path); err != nil || string(got) != want+"\n" {
					t.Fatalf("notes = %q, want %q: %v", got, want, err)
				}
			}
			if err := db.CreateProject(ctx, &store.Project{ID: "project", Name: "demo", RootDirs: []string{root}}); err != nil {
				t.Fatal(err)
			}
			const sid = "project-turn"
			executor := &store.ExecutionModel{Provider: "api", Model: "work", ReasoningEffort: "low"}
			if err := db.CreateSession(ctx, &store.Session{ID: sid, ProjectID: "project", Provider: "api", Model: "lead", ApprovalMode: store.ApprovalAsk,
				ExecutionModel: executor}); err != nil {
				t.Fatal(err)
			}
			if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "api", DisplayName: "api", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "lead"}, {ID: "work"}}}); err != nil {
				t.Fatal(err)
			}
			var planning, working []provider.Request
			call := func(name, id, args string) (<-chan provider.Chunk, error) {
				return compactChunks(provider.Chunk{Tool: &provider.ToolCallChunk{CallID: id, Name: name, ArgsDelta: args}}, provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
			}
			answer := func(text string) (<-chan provider.Chunk, error) {
				return compactChunks(provider.Chunk{Delta: text}, provider.Chunk{Done: true, Finish: provider.FinishStop}), nil
			}
			const finishEdit = `{"scope":"project","path":"notes.txt","old_text":"intermediate","new_text":"done"}`
			client := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
				if req.Model == "lead" {
					planning = append(planning, req)
					switch len(planning) {
					case 1:
						return call(handoffExecutionTool, "plan", `{"plan":"# Update notes twice\nOnly notes.txt. Verify the final contents."}`)
					case 2:
						if action == "retry" {
							return nil, errors.New("lost review")
						}
						if action == "resume" {
							return call(handoffExecutionTool, "remaining", `{"plan":"# Finish notes.txt\nFirst edit already applied. Replace intermediate with done, then read back."}`)
						}
						if action == "steer" {
							return call(handoffExecutionTool, "revision", `{"plan":"# Revised\nRead notes.txt without changing it."}`)
						}
						if action == "takeover" {
							return call(tool.FilePatch, "finish", finishEdit)
						}
					case 3:
						if action == "takeover" {
							if hasToolDef(req.Tools, handoffExecutionTool) {
								return nil, errors.New("planner could hand back a partial repair")
							}
							return call(tool.FileSlice, "check", `{"scope":"project","path":"notes.txt"}`)
						}
					}
					return answer("reviewed")
				}
				working = append(working, req)
				for _, p := range req.Messages[len(req.Messages)-1].Parts {
					if p.Type == provider.PartToolResult && p.Name == tool.FilePatch && strings.Contains(p.Content, "[verification ID: ") {
						t.Error("patch was advertised as verification")
					}
				}
				switch {
				case len(working) == 1:
					return call(tool.FilePatch, "edit1", `{"scope":"project","path":"notes.txt","old_text":"user edits","new_text":"intermediate"}`)
				case len(working) == 2 && action == "takeover":
					return call(submitReviewTool, "partial", `{"status":"blocked","summary":"First edit applied","verification":[],"remaining":["finish notes.txt"]}`)
				case len(working) == 2 && action != "steer":
					return call(tool.FilePatch, "edit2", finishEdit)
				case len(working) == 3 && action == "resume":
					return call(tool.FilePatch, "finish", finishEdit)
				}
				for _, p := range req.Messages[len(req.Messages)-1].Parts {
					if p.Type == provider.PartToolResult && p.CallID == "verify" && p.Ok {
						_, tail, found := strings.Cut(p.Content, "[verification ID: ")
						id, _, closed := strings.Cut(tail, "]")
						if !found || !closed {
							return nil, errors.New("missing readback verification id")
						}
						return call(submitReviewTool, "review", fmt.Sprintf(`{"status":"completed","summary":"read notes","verification":[%q],"remaining":[]}`, id))
					}
				}
				return call(tool.FileSlice, "verify", `{"scope":"project","path":"notes.txt"}`)
			})
			eng := New(db, hub, mapResolver{"api": client}, db, WithTools(tool.NewBuiltinRunner()), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
			defer eng.Stop()
			events, unsubscribe := hub.Subscribe(sid)
			defer unsubscribe()
			if action == "queue" {
				if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "busy", UserMessageID: "prior", ClientMessageID: "prior", UserText: "previous"}); err != nil {
					t.Fatal(err)
				}
			}
			res, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "apply", Text: "Apply it. Don't modify the database."})
			if err != nil || res.Queued != (action == "queue") {
				t.Fatalf("submit: %+v %v", res, err)
			}
			if res.Queued {
				paused := *executor
				paused.Disabled = true
				if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ExecutionModel: &paused}); err != nil {
					t.Fatal(err)
				}
				if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "busy", Status: store.TurnCompleted}); err != nil {
					t.Fatal(err)
				}
				eng.TryDrainQueued(sid)
			}
			approval := func(oldText, newText string) event.Event {
				t.Helper()
				var editID string
				for {
					select {
					case ev := <-events:
						if ev.Kind == event.TurnTool && ev.Name == tool.FilePatch && ev.Phase == "streaming_args" {
							var args map[string]string
							if json.Unmarshal([]byte(ev.ArgsDelta), &args) == nil && args["path"] == "notes.txt" &&
								args["old_text"] == oldText && args["new_text"] == newText {
								editID = ev.CallID
							}
						}
						if ev.Kind == event.ApprovalRequested {
							if editID == "" || ev.CallID != editID || ev.SessionID != sid || (res.TurnID != "" && ev.TurnID != res.TurnID) {
								t.Fatalf("wrong approval: %+v", ev)
							}
							return ev
						}
					case <-ctx.Done():
						t.Fatalf("missing approval for %s to %s, pending: %+v", oldText, newText, eng.PendingApprovals(sid))
					}
				}
			}
			first := approval("user edits", "intermediate")
			checkFile("user edits")
			switch action {
			case "deny":
				err = eng.DenyApproval(ctx, sid, first.ApprovalID, "leave it alone")
			case "stop":
				err = eng.Cancel(sid)
			case "steer":
				_, err = eng.Steer(ctx, SteerInput{SessionID: sid, TurnID: first.TurnID, ClientMessageID: "steer", Text: "Only read it now."})
			default:
				err = eng.ApproveApproval(ctx, sid, first.ApprovalID, ApprovalScopeTurn, nil)
				if err == nil {
					second := approval("intermediate", "done")
					checkFile("intermediate")
					if action == "resume" {
						err = eng.Cancel(sid)
					} else {
						err = eng.ApproveApproval(ctx, sid, second.ApprovalID, ApprovalScopeTurn, nil)
					}
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.WaitSession(ctx, sid); err != nil {
				t.Fatal(err)
			}
			turn, err := db.GetConversationTurn(ctx, sid, first.TurnID)
			if err != nil {
				t.Fatal(err)
			}
			if kind, ok := map[string]string{"steer": "handoff_steered", "stop": tool.SummaryCancelled, "deny": ""}[action]; ok {
				if !slices.ContainsFunc(turn.Messages, func(msg *store.Message) bool {
					return slices.ContainsFunc(msg.Parts, func(p store.ContentPart) bool {
						return p.Type == store.ContentPartToolResult && p.Name == handoffExecutionTool && !p.Ok && p.SummaryKind == kind
					})
				}) {
					t.Fatalf("%s: missing unsuccessful handoff with summary kind %q", action, kind)
				}
			}
			if action == "stop" {
				checkFile("user edits")
				if turn.Status != store.TurnCancelled || len(planning) != 1 || len(working) != 1 || len(eng.PendingApprovals(sid)) != 0 {
					t.Fatalf("stop: %+v", turn)
				}
				return
			}
			before, wantRequests := "user edits", 4
			if action == "takeover" {
				wantRequests = 2
				if len(planning) != 4 || !slices.ContainsFunc(planning[3].Messages, func(msg provider.Message) bool {
					return slices.ContainsFunc(msg.Parts, func(p provider.Part) bool {
						return p.Type == provider.PartToolResult && p.Name == tool.FileSlice && p.CallID == "check" && p.Ok && strings.Contains(p.Content, "done")
					})
				}) {
					t.Fatal("planner did not verify the repair")
				}
			}
			if action == "resume" {
				checkFile("intermediate")
				if turn.Status != store.TurnCancelled || len(turn.FileChanges) != 1 || len(eng.PendingApprovals(sid)) != 0 || len(planning) != 1 {
					t.Fatalf("cancellation lost progress or continued the old plan: %+v", turn)
				}
				res, err = eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "continue", Text: "Finish the remaining edit."})
				if err != nil || res.Queued || res.TurnID == first.TurnID {
					t.Fatalf("resume: %+v %v", res, err)
				}
				last := approval("intermediate", "done")
				checkFile("intermediate")
				if err := eng.ApproveApproval(ctx, sid, last.ApprovalID, ApprovalScopeTurn, nil); err != nil {
					t.Fatal(err)
				}
				if err := eng.WaitSession(ctx, sid); err != nil {
					t.Fatal(err)
				}
				turn, err = db.GetConversationTurn(ctx, sid, res.TurnID)
				if err != nil {
					t.Fatal(err)
				}
				if len(planning) != 3 || !strings.Contains(fmt.Sprint(planning[2].Messages), "read notes") {
					t.Fatal("resume did not reach review")
				}
				before, wantRequests = "intermediate", 5
			}
			if action == "retry" {
				if turn.Status != store.TurnFailed {
					t.Fatalf("expected failed review: %+v", turn)
				}
				if _, err := eng.Retry(ctx, sid, turn.ID, "retry"); err != nil {
					t.Fatal(err)
				}
				if err := eng.WaitSession(ctx, sid); err != nil {
					t.Fatal(err)
				}
				if len(planning) != 3 || !strings.Contains(fmt.Sprint(planning[2].Messages), "read notes") {
					t.Fatal("retry lost the execution receipt")
				}
			} else if turn.Status != store.TurnCompleted {
				t.Fatalf("turn: %+v", turn)
			}
			if action == "deny" || action == "steer" {
				checkFile("user edits")
				if len(turn.FileChanges) != 0 || !strings.Contains(fmt.Sprint(planning[1].Messages), "blocked") {
					t.Fatalf("missing blocked handoff: %+v", turn)
				}
				if action == "deny" && len(working) != 1 {
					t.Fatal("executor kept working after denial")
				}
				if action == "deny" && (hasToolDef(planning[1].Tools, handoffExecutionTool) || hasToolDef(planning[1].Tools, tool.FilePatch) || hasToolDef(planning[1].Tools, tool.CommandRun)) {
					t.Fatal("planner can bypass the denied operation")
				}
				if err := eng.ApproveApproval(ctx, sid, first.ApprovalID, ApprovalScopeTurn, nil); !errors.Is(err, ErrApprovalNotFound) {
					t.Fatalf("stale approval remained actionable: %v", err)
				}
				if action == "steer" && (len(working) != 3 || !strings.Contains(fmt.Sprint(working[1].Messages), "Only read it now.") || !strings.Contains(fmt.Sprint(working[1].Messages), "edit1")) {
					t.Fatalf("lost steering or prior tool results: %+v", working)
				}
				if action == "steer" && (len(planning) != 3 || !hasToolDef(planning[2].Tools, handoffExecutionTool) || !hasToolDef(planning[2].Tools, tool.FilePatch)) {
					t.Fatal("the new user request lost its revision or takeover option")
				}
				return
			}
			if len(working) != wantRequests || working[0].Model != "work" || !strings.Contains(fmt.Sprint(working[0].Messages), "Don't modify the database") || len(turn.FileChanges) != 1 || turn.FileChanges[0].Path != "notes.txt" {
				t.Fatalf("execution requests=%d, turn=%+v", len(working), turn)
			}
			checkFile("done")
			replayer := turnfiles.NewReplayer(db)
			undo, err := replayer.Apply(ctx, sid, turn.ID, turnfiles.ReplayUndo, []string{root}, turn.FileChangeRevision)
			if err != nil {
				t.Fatal(err)
			}
			checkFile(before)
			if _, err := replayer.Apply(ctx, sid, turn.ID, turnfiles.ReplayRedo, []string{root}, undo.Revision); err != nil {
				t.Fatal(err)
			}
			checkFile("done")
		})
	}
}

func TestOrchestrationProviderHandoff(t *testing.T) {
	// Exercise the actual wire adapters. The planner streams a split argument,
	// and Google returns signed continuation state with no native tool ID.
	ctx := context.Background()
	db := storetest.New(t)
	for name, protocol := range map[string]string{"lead": "openai-compatible", "work": "google"} {
		if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: name, DisplayName: name, Protocol: protocol, Models: []store.ProviderModel{{ID: name}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateSession(ctx, &store.Session{ID: "wire", Provider: "lead", Model: "lead", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
		ExecutionModel: &store.ExecutionModel{Provider: "work", Model: "work"}}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests = append(requests, string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(frames ...string) {
			for _, frame := range frames {
				fmt.Fprintf(w, "data: %s\n\n", frame)
			}
		}
		switch len(requests) {
		case 1:
			send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"handoff","type":"function","function":{"name":"builtin_handoff_execution","arguments":"{\"plan\":\"## Start"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\\nEnd marker 47\"}"}}]},"finish_reason":"tool_calls"}]}`, "[DONE]")
		case 2:
			send(`{"candidates":[{"content":{"parts":[{"thoughtSignature":"private-wire-signature","functionCall":{"name":"builtin_file_slice","args":{"scope":"project","path":"notes.txt"}}}]},"finishReason":"STOP"}]}`)
		case 3:
			_, after, ok := strings.Cut(string(body), "[verification ID: ")
			id, _, closed := strings.Cut(after, "]")
			if !ok || !closed {
				t.Error("worker cannot identify verification evidence")
				return
			}
			send(fmt.Sprintf(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"builtin_submit_review","args":{"status":"completed","summary":"wire-checked","verification":[%q],"remaining":[]}}}]},"finishReason":"STOP"}]}`, id))
		case 4:
			send(`{"choices":[{"delta":{"content":"accepted"},"finish_reason":"stop"}]}`, "[DONE]")
		default:
			t.Errorf("unexpected model request %d", len(requests))
		}
	}))
	defer srv.Close()
	runner := &recordingToolRunner{defs: []provider.ToolDef{{Name: tool.FileSlice, Capability: store.ModeCode, InputSchema: json.RawMessage(`{"type":"object"}`)}}, result: tool.Result{Ok: true, Content: "private-wire-result"}}
	eng := New(db, event.NewHub(), mapResolver{
		"lead": openai.New(openai.Config{BaseURL: srv.URL, HTTPClient: srv.Client()}),
		"work": google.New(google.Config{BaseURL: srv.URL, HTTPClient: srv.Client()}),
	}, db, WithTools(runner), WithAttachmentHome(t.TempDir()))
	defer eng.Stop()
	res, err := eng.Submit(ctx, SubmitInput{SessionID: "wire", ClientMessageID: "apply", Text: "Check notes.txt."})
	if err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	turn, err := db.GetConversationTurn(ctx, "wire", res.TurnID)
	mu.Lock()
	defer mu.Unlock()
	if err != nil || turn.Status != store.TurnCompleted || len(requests) != 4 || len(runner.calls) != 1 {
		t.Fatalf("turn=%+v err=%v requests=%d calls=%d", turn, err, len(requests), len(runner.calls))
	}
	for _, body := range requests[1:3] {
		if !strings.Contains(body, `"contents"`) || strings.Count(body, `## Start\nEnd marker 47`) != 1 {
			t.Fatal("Google did not receive the complete plan exactly once")
		}
	}
	if !strings.Contains(requests[2], "private-wire-signature") || !strings.Contains(requests[2], "private-wire-result") {
		t.Fatal("executor lost its own continuation")
	}
	if strings.Contains(requests[3], "private-wire-") || !strings.Contains(requests[3], "wire-checked") || !strings.Contains(requests[3], `"tool_call_id":"handoff"`) {
		t.Fatal("OpenAI did not receive an isolated, paired receipt")
	}
}

func TestOrchestrationSharedAPIHistory(t *testing.T) {
	ctx := t.Context()
	db := storetest.New(t)
	const sid, model = "shared-api", "gemini-4-neon"
	if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "api", Protocol: "google", Models: []store.ProviderModel{{ID: model}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &store.Session{ID: sid, Title: "Shared", Provider: "api", Model: model,
		ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession, ReasoningModelKey: "api:" + model, ReasoningEffort: "low",
		ExecutionModel: &store.ExecutionModel{Provider: "api", Model: model, ReasoningEffort: "low"}}); err != nil {
		t.Fatal(err)
	}
	// Exercise signed function calls on the real Google adapter. The first
	// request is identical on both sides. Override only the planner for
	// one turn, then follow up at the saved effort using canonical history.
	var requests []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		body := string(raw)
		requests = append(requests, body)
		var part string
		switch len(requests) {
		case 1:
			part = `{"text":"prior-agreement-41"}`
		case 2:
			part = `{"thoughtSignature":"planning-read","functionCall":{"name":"builtin_file_slice","args":{"scope":"project","path":"notes.txt"}}}`
		case 3:
			part = `{"thoughtSignature":"plan-signature","functionCall":{"name":"builtin_handoff_execution","args":{"plan":"# Inspect notes\nRead notes.txt only.\n\n## Verify\nCheck marker 47."}}}`
		case 4:
			part = `{"thoughtSignature":"work-signature","functionCall":{"name":"builtin_file_slice","args":{"scope":"project","path":"notes.txt"}}}`
		case 5:
			_, tail, ok := strings.Cut(body, "[verification ID: ")
			id, _, closed := strings.Cut(tail, "]")
			if !ok || !closed || strings.Count(body, "[verification ID: ") != 1 {
				t.Error("expected evidence only from this execution")
				return
			}
			part = fmt.Sprintf(`{"thoughtSignature":"review-signature","functionCall":{"name":"builtin_submit_review","args":{"status":"completed","summary":"shared-verification","verification":[%q],"remaining":[]}}}`, id)
		case 6:
			part = `{"text":"accepted"}`
		case 7:
			part = `{"text":"remembered"}`
		default:
			t.Error("unexpected request")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: "+`{"candidates":[{"content":{"parts":[%s]},"finishReason":"STOP"}]}`+"\n\n", part)
	}))
	defer srv.Close()
	runner := &recordingToolRunner{defs: []provider.ToolDef{{Name: tool.FileSlice, Capability: store.ModeCode, InputSchema: json.RawMessage(`{"type":"object"}`)}}, result: tool.Result{Ok: true, Content: "notes-marker-47"}}
	eng := New(db, event.NewHub(), mapResolver{"api": google.New(google.Config{BaseURL: srv.URL, HTTPClient: srv.Client()})}, db, WithTools(runner), WithAttachmentHome(t.TempDir()))
	defer eng.Stop()
	for _, in := range []SubmitInput{
		{SessionID: sid, ClientMessageID: "direct", Text: "Remember the agreement."},
		{SessionID: sid, ClientMessageID: "plan", Text: "Check notes per agreement.", ReasoningEffort: "high"},
		{SessionID: sid, ClientMessageID: "follow-up", Text: "What did we check?"},
	} {
		res, err := eng.Submit(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		turn, err := db.GetConversationTurn(ctx, sid, res.TurnID)
		if err != nil || turn.Status != store.TurnCompleted {
			t.Fatalf("turn %+v, err=%v", turn, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 7 || len(runner.calls) != 2 || strings.Contains(requests[0], handoffExecutionTool) || strings.Contains(requests[0], submitReviewTool) {
		t.Fatalf("unexpected routing: %d requests, %d reads", len(requests), len(runner.calls))
	}
	for i, effort := range []string{"LOW", "HIGH", "HIGH", "LOW", "LOW", "HIGH", "LOW"} {
		if !strings.Contains(requests[i], `"thinkingLevel":"`+effort+`"`) {
			t.Fatalf("request %d should run at %s", i+1, effort)
		}
	}
	for _, body := range requests[3:6] {
		for _, marker := range []string{"prior-agreement-41", "Check notes per agreement.", "planning-read", "plan-signature", `# Inspect notes\nRead notes.txt only.\n\n## Verify\nCheck marker 47.`} {
			if strings.Count(body, marker) != 1 {
				t.Fatalf("missing or repeated shared context %q", marker)
			}
		}
	}
	review := requests[5]
	if strings.Count(review, "notes-marker-47") != 2 || !strings.Contains(review, "work-signature") || !strings.Contains(review, "review-signature") ||
		!strings.Contains(review, `"functionResponse":{"name":"builtin_submit_review"`) || !strings.Contains(review, `\"status\":\"completed\"`) {
		t.Fatal("review lost the executor's signed exchanges or checked receipt")
	}
	var wire struct{ Contents, Tools json.RawMessage }
	if err := json.Unmarshal([]byte(requests[6]), &wire); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire.Tools, []byte(handoffExecutionTool)) || bytes.Contains(wire.Tools, []byte(submitReviewTool)) {
		t.Fatal("prior handoff must not enable delegation on an identical-effort follow-up")
	}
	followUp := string(wire.Contents)
	if strings.Count(followUp, "shared-verification") != 1 || !strings.Contains(followUp, "Check marker 47.") ||
		!strings.Contains(followUp, `"functionResponse":{"name":"builtin_handoff_execution"`) || strings.Contains(followUp, "work-signature") {
		t.Fatal("follow-up must retain the plan and checked receipt without replaying the execution loop")
	}
}

func TestOrchestrationRevisedPlanAfterBudgetError(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	const sid, tid = "budget", "revise"
	if err := db.CreateSession(ctx, &store.Session{ID: sid}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: tid, UserMessageID: "u", ClientMessageID: "c", UserText: "Only edit notes."}); err != nil {
		t.Fatal(err)
	}
	var requests []provider.Request
	client := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
		requests = append(requests, req)
		return compactChunks(provider.Chunk{Tool: &provider.ToolCallChunk{Name: submitReviewTool, ArgsDelta: `{"status":"blocked","summary":"need file path","verification":[],"remaining":["read notes"]}`}},
			provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
	})
	eng := New(db, event.NewHub(), mapResolver{"work": client}, db)
	defer eng.Stop()
	flow := &orchestration{active: &activeTurn{}, model: &executionSnapshot{
		Provider: "work", Model: "small", Protocol: "openai-compatible", Config: provider.ModelConfig{ContextWindow: 16000},
	}}
	ctx = context.WithValue(ctx, orchestrationKey{}, flow)
	if _, err := eng.executePlan(ctx, flow, sid, tid, strings.Repeat("oversized plan ", 20000)); !errors.Is(err, ErrContextBudget) || len(requests) != 0 {
		t.Fatalf("oversized plan: requests=%d error=%v", len(requests), err)
	}
	if got, err := eng.executePlan(ctx, flow, sid, tid, "short revision"); err != nil || len(requests) != 1 || got.Status != "blocked" || got.Summary != "need file path" {
		t.Fatalf("revised plan: requests=%d error=%v", len(requests), err)
	}
	messages := fmt.Sprint(requests[0].Messages)
	if !strings.Contains(messages, "Only edit notes.") || !strings.Contains(messages, "short revision") || strings.Contains(messages, "oversized plan") {
		t.Fatal("executor should receive the user constraint and only the revised plan")
	}
}

func TestOrchestrationReviewSubmission(t *testing.T) {
	db := storetest.New(t)
	const sid, tid = "review", "verify"
	flow := &orchestration{active: &activeTurn{}, model: &executionSnapshot{Provider: "work", Model: "small", Protocol: "openai-compatible"}}
	ctx := context.WithValue(context.Background(), orchestrationKey{}, flow)
	if err := db.CreateSession(ctx, &store.Session{ID: sid, ActiveMode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: tid, UserMessageID: "u", ClientMessageID: "c", UserText: "Check notes."}); err != nil {
		t.Fatal(err)
	}
	runner := &recordingToolRunner{defs: []provider.ToolDef{{Name: tool.FileSlice, Capability: store.ModeCode}, {Name: tool.FileWrite, Capability: store.ModeCode}}, result: tool.Result{Ok: true, Content: "notes"}}
	var step int
	client := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
		step++
		done := provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
		if step == 1 {
			return compactChunks(provider.Chunk{Tool: &provider.ToolCallChunk{Name: tool.FileSlice, ArgsDelta: `{"scope":"project","path":"notes.txt"}`}}, done), nil
		}
		if len(runner.calls) != 1 || runner.calls[0].Name != tool.FileSlice {
			return nil, fmt.Errorf("unexpected work: %+v, last result: %+v", runner.calls, req.Messages[len(req.Messages)-1])
		}
		receipt := fmt.Sprintf(`{"status":"completed","summary":"verified","verification":[%q],"remaining":[]}`, runner.calls[0].CallID)
		switch step {
		case 2:
			return compactChunks(
				provider.Chunk{Tool: &provider.ToolCallChunk{Index: 0, Name: tool.FileWrite, ArgsDelta: `{"scope":"project","path":"notes.txt","content":"wrong"}`}},
				provider.Chunk{Tool: &provider.ToolCallChunk{Index: 1, Name: submitReviewTool, ArgsDelta: receipt}}, done), nil
		case 3:
			var rejected []string
			for _, msg := range req.Messages {
				for _, part := range msg.Parts {
					if part.Type == provider.PartToolResult && !part.Ok {
						rejected = append(rejected, part.Name)
					}
				}
			}
			if !slices.Equal(rejected, []string{tool.FileWrite, submitReviewTool}) {
				return nil, fmt.Errorf("mixed submission must reject every call, rejected %v", rejected)
			}
			return compactChunks(provider.Chunk{Delta: receipt}, provider.Chunk{Done: true, Finish: provider.FinishStop}), nil
		case 4:
			// Same executor history, but the previous plan's read is not fresh evidence.
			return compactChunks(provider.Chunk{Tool: &provider.ToolCallChunk{Name: submitReviewTool, ArgsDelta: receipt}}, done), nil
		default:
			return nil, errors.New("unexpected follow-up after submission")
		}
	})
	eng := New(db, event.NewHub(), mapResolver{"work": client}, db, WithTools(runner), WithAttachmentHome(t.TempDir()))
	defer eng.Stop()
	run := func(plan string) executionReport {
		t.Helper()
		result := eng.handoffPlan(ctx, flow, tool.Call{SessionID: sid, TurnID: tid, Args: mustJSON(map[string]string{"plan": plan})})
		var report executionReport
		if json.Unmarshal([]byte(result.Content), &report) != nil || result.Ok != (report.Status == "completed") {
			t.Fatalf("inconsistent review: %+v", result)
		}
		return report
	}
	first := run("Inspect notes.")
	if first.Status != "failed" || first.Summary != errMissingReview.Error() || len(first.Tools) != 2 || !first.Tools[0].OK || first.Tools[1].OK {
		t.Fatalf("text must not submit a receipt or erase recorded operations: %+v", first)
	}
	if _, err := flow.acceptPlan(tool.Call{Args: json.RawMessage(`{"plan":"Inspect notes."}`)}); err == nil {
		t.Fatal("duplicate plan accepted")
	}
	if revision := run("Check the final state again."); revision.Status != "completed" || len(revision.Tools) != 0 || step != 4 ||
		len(revision.VerificationNotes) != 1 || !strings.Contains(revision.VerificationNotes[0], runner.calls[0].CallID) {
		t.Fatalf("stale evidence on revision: %+v, step=%d", revision, step)
	}
	if _, err := flow.acceptPlan(tool.Call{Args: json.RawMessage(`{"plan":"A third distinct plan"}`)}); err == nil {
		t.Fatal("planner could request a second revision")
	}
}

func TestOrchestrationExecutorCompaction(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	const sid, tid = "worker-budget", "long-task"
	const user, plan = "Leave the editor disabled.", "Change the two approval controls."
	if err := db.CreateSession(ctx, &store.Session{ID: sid, ActiveMode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: tid, UserMessageID: "u", ClientMessageID: "c", UserText: user,
		Provider: "lead", Model: "planner"}); err != nil {
		t.Fatal(err)
	}
	runner := &recordingToolRunner{defs: []provider.ToolDef{{Name: tool.FileSlice, Capability: store.ModeCode}}}
	const marker = "first check retained"
	old := "first result " + strings.Repeat("a", 26000)
	recent := "second result " + strings.Repeat("b", 26000)
	var work []provider.Request
	var summaries []provider.Request
	client := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
		if len(req.Tools) == 0 {
			summaries = append(summaries, req)
			return compactChunks(provider.Chunk{Delta: marker, Usage: &provider.UsageInfo{InputUncachedTokens: 80, InputCachedTokens: 20, OutputContentTokens: 4}},
				provider.Chunk{Done: true, Finish: provider.FinishStop}), nil
		}
		work = append(work, req)
		if len(work) <= 3 {
			id := fmt.Sprintf("verify%d", len(work))
			runner.result = tool.Result{Ok: true, Content: []string{old, recent, "final result"}[len(work)-1]}
			return compactChunks(provider.Chunk{Tool: &provider.ToolCallChunk{CallID: id, Name: tool.FileSlice, ArgsDelta: `{"scope":"project","path":"notes.txt"}`}},
				provider.Chunk{Done: true, Finish: provider.FinishToolCalls, Continuation: &provider.Continuation{Kind: "signed-" + id, Data: json.RawMessage(`{}`)}}), nil
		}
		receipt := fmt.Sprintf(`{"status":"completed","summary":"done","verification":[%q],"remaining":[]}`, runner.calls[0].CallID)
		return compactChunks(provider.Chunk{Tool: &provider.ToolCallChunk{Name: submitReviewTool, ArgsDelta: receipt}}, provider.Chunk{Usage: &provider.UsageInfo{InputUncachedTokens: 50}},
			provider.Chunk{Done: true, Finish: provider.FinishToolCalls}), nil
	})
	eng := New(db, event.NewHub(), mapResolver{"worker": client}, db, WithTools(runner), WithAttachmentHome(t.TempDir()))
	defer eng.Stop()
	flow := &orchestration{active: &activeTurn{}, model: &executionSnapshot{
		Provider: "worker", Model: "executor", Protocol: "openai-compatible", Config: provider.ModelConfig{ContextWindow: 24000},
	}}
	ctx = context.WithValue(ctx, orchestrationKey{}, flow)
	eng.recordUsage(ctx, sid, tid, "lead", "planner", 18, provider.UsageInfo{InputUncachedTokens: 16}, 1)
	lead := &resolvedModel{providerName: "lead", model: "planner", protocol: "openai-compatible"}
	leadSummary := compactClientFunc(func(context.Context, provider.Request) (<-chan provider.Chunk, error) {
		return compactChunks(provider.Chunk{Delta: "planner summary", Done: true, Finish: provider.FinishStop,
			Usage: &provider.UsageInfo{InputUncachedTokens: 6, InputCachedTokens: 2, OutputContentTokens: 1}}), nil
	})
	if _, err := eng.generateCompactSummary(ctx, sid, tid, lead, leadSummary, provider.Request{Model: "planner", System: compactSystemPrompt}); err != nil {
		t.Fatal(err)
	}
	result := eng.runAcceptedPlan(ctx, flow, tool.Call{SessionID: sid, TurnID: tid}, plan)
	if !result.Ok || len(work) != 4 || len(summaries) != 1 {
		t.Fatalf("work=%d summaries=%d receipt=%.240s", len(work), len(summaries), result.Content)
	}
	summary := summaries[0]
	source := fmt.Sprint(summary.Messages)
	if summary.Model != "executor" || !strings.Contains(source, old) || !strings.Contains(source, runner.calls[0].CallID) ||
		strings.Contains(source, recent) || strings.Contains(source, user) || strings.Contains(source, plan) || strings.Contains(source, "signed-") {
		t.Fatal("summary must use only earlier execution records")
	}
	for _, req := range work[2:] {
		if len(req.Messages) < len(work[0].Messages) || fmt.Sprint(req.Messages[:len(work[0].Messages)]) != fmt.Sprint(work[0].Messages) {
			t.Fatal("compaction changed the user and plan prefix")
		}
		index := slices.IndexFunc(req.Messages, func(m provider.Message) bool { return strings.Contains(m.Text, marker) })
		if index < 0 || index+1 >= len(req.Messages) || req.Messages[index+1].Role != provider.RoleUser || req.Messages[index+1].Text == "" {
			t.Fatal("unsigned summary must be separated from the next signed tool call")
		}
		text := fmt.Sprint(req.Messages)
		if !strings.Contains(text, user) || !strings.Contains(text, plan) || !strings.Contains(text, marker) ||
			!strings.Contains(text, "[verification ID: "+runner.calls[1].CallID+"]\n"+recent) || !strings.Contains(text, "signed-verify2") ||
			strings.Contains(text, old) || strings.Contains(text, "signed-verify1") {
			t.Fatal("executor lost current instructions or replayed a compacted exchange")
		}
	}
	turn, err := db.GetConversationTurn(ctx, sid, tid)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(turn.Messages)
	if err != nil || !bytes.Contains(data, []byte(old)) || bytes.Contains(data, []byte(marker)) {
		t.Fatalf("execution compaction changed the visible transcript: %v", err)
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: tid, Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	usage, err := db.SessionUsage(ctx, sid)
	want := store.TurnTokenUsage{InputUncachedTokens: 152, InputCachedTokens: 22, OutputContentTokens: 5}
	if err != nil || usage.LastTurnUsage == nil || *usage.LastTurnUsage != want || usage.CumulativeTotalTokens() != 179 ||
		usage.LastProvider != "lead" || usage.LastInputTokens() != 16 || usage.RequestCount != 7 || len(usage.LastTurnRoleUsage) != 2 {
		t.Fatalf("summary must be charged once without replacing the planner context: %+v %v", usage, err)
	}
	planner, executor := usage.LastTurnRoleUsage[0], usage.LastTurnRoleUsage[1]
	if planner.Role != store.TurnUsagePlanner || planner.Tokens == nil ||
		*planner.Tokens != (store.TurnTokenUsage{InputUncachedTokens: 22, InputCachedTokens: 2, OutputContentTokens: 1}) ||
		executor.Role != store.TurnUsageExecutor || executor.Tokens == nil ||
		*executor.Tokens != (store.TurnTokenUsage{InputUncachedTokens: 130, InputCachedTokens: 20, OutputContentTokens: 4}) {
		t.Fatalf("compaction attribution: %+v", usage.LastTurnRoleUsage)
	}
}

func TestOrchestrationExecutorBudget(t *testing.T) {
	ctx := context.Background()
	const sid, tid = "calibration", "revision"
	db := storetest.New(t)
	if err := db.CreateSession(ctx, &store.Session{ID: sid}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: tid, UserMessageID: "u", ClientMessageID: "c", UserText: "original"}); err != nil {
		t.Fatal(err)
	}
	eng := New(db, event.NewHub(), nil, db)
	defer eng.Stop()
	flow := &orchestration{model: &executionSnapshot{Provider: "worker", Model: "small", Protocol: "openai-compatible", Config: provider.ModelConfig{ContextWindow: 16000}}}
	history := executionHistory{
		executionText(executionUser, provider.RoleUser, "original constraint"),
		executionText(executionPlan, provider.RoleUser, strings.Repeat("old plan ", 1000)),
		executionText(executionBatch, provider.RoleAssistant, "blocked by missing path"),
		executionText(executionUser, provider.RoleUser, "new guidance"),
		executionText(executionPlan, provider.RoleUser, "current plan"),
	}
	var summaries int
	unavailable := errors.New("summary unavailable")
	fail := true
	client := compactClientFunc(func(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
		summaries++
		if fail {
			return nil, unavailable
		}
		return compactChunks(provider.Chunk{Delta: "previous progress"}, provider.Chunk{Done: true, Finish: provider.FinishStop}), nil
	})
	prepare := func(threshold int) (executionRequest, error) {
		return eng.prepareExecutionRequest(ctx, sid, tid, flow, client, provider.Request{Model: "small", Config: flow.model.Config}, history, threshold)
	}
	first, err := prepare(0)
	if err != nil || summaries != 0 {
		t.Fatalf("automatic compaction disabled: summaries=%d err=%v", summaries, err)
	}
	// Calibrate against this executor's full input, including cache reads and writes.
	eng.recordUsage(context.WithValue(ctx, executionKey{}, flow), sid, tid, "worker", "small", 100,
		provider.UsageInfo{InputUncachedTokens: 50, InputCachedTokens: 120, CacheCreationTokens: 30}, 1)
	threshold := first.tokens * 3 / 2
	soft, err := prepare(threshold)
	if err != nil || summaries != 1 || soft.tokens != 2*first.tokens || fmt.Sprint(soft.request.Messages) != fmt.Sprint(first.request.Messages) {
		t.Fatalf("failed summary should keep the original request if it still fits: summaries=%d tokens=%d err=%v", summaries, soft.tokens, err)
	}
	flow.model.Config.ContextWindow = soft.tokens
	if _, err := prepare(0); !errors.Is(err, ErrContextBudget) || summaries != 1 {
		t.Fatalf("disabled compaction must still enforce the window: summaries=%d err=%v", summaries, err)
	}
	if _, err := prepare(threshold); !errors.Is(err, ErrContextBudget) || !errors.Is(err, unavailable) {
		t.Fatalf("no room for output after failed compaction: %v", err)
	}
	fail = false
	revised, err := prepare(threshold)
	if err != nil || revised.tokens >= flow.model.Config.ContextWindow {
		t.Fatalf("revised request: tokens=%d err=%v", revised.tokens, err)
	}
	text := fmt.Sprint(revised.request.Messages)
	if !strings.Contains(text, "original constraint") || !strings.Contains(text, "new guidance") ||
		!strings.Contains(text, "current plan") || !strings.Contains(text, "previous progress") || strings.Contains(text, "old plan") {
		t.Fatal("revision must retain user instructions and the latest plan")
	}
}

func TestOrchestrationVerification(t *testing.T) {
	const receipt = `{"status":"completed","summary":"read back both files","verification":["read"]}`
	const decision = `{"status":"blocked","summary":["need a decision"]}`
	const fenced = "```json\n" + receipt + "\n```"
	evidence := []executionEvidence{{Name: tool.FileSlice, CallID: "read", OK: true}}
	for _, tc := range []struct {
		raw, want string
	}{
		{receipt, "completed"},
		{fenced, "failed"},
		{"Patched and read back both files.\n\n" + fenced, "failed"},
		{strings.Replace(receipt, `"read"`, `"missing"`, 1), "completed"},
		{fenced + "\nVerification failed.", "failed"},
		{fenced + "\n" + fenced, "failed"},
		{"Example: " + receipt, "failed"},
		{decision, "blocked"},
		{`{"status":"completed","summary":["checked"],"verification":["read"]}`, "completed"},
		{`{"status":"completed","summary":"checked","verification":[{"id":"read"}]}`, "completed"},
		{`{"status":"completed","summary":"checked","verification":[{"id":"unknown","result":"passed"}]}`, "completed"},
		{`{"status":"completed","summary":"checked","verification":[{"result":"passed"}]}`, "failed"},
		{`{"status":"completed","summary":["checked",{}],"verification":["read"]}`, "failed"},
		{`{"status":"completed","summary":[],"verification":["read"]}`, "failed"},
		{`{"status":"unexpected","summary":"checked"}`, "failed"},
	} {
		got := executionReport{Tools: evidence}
		ack := got.submitReview(json.RawMessage(tc.raw))
		wantKind := ""
		if tc.raw == decision {
			wantKind = "handoff_decision"
		}
		result := executionResult(context.Background(), got, nil)
		if ack.SummaryKind != wantKind || result.SummaryKind != wantKind || strings.Contains(result.Content, "handoff_") {
			t.Errorf("report %q: review and handoff should display %q without changing the planner receipt: %+v %+v", tc.raw, wantKind, ack, result)
		}
		var submitted executionReport
		if got.Status != tc.want || ack.Ok != (tc.want == "completed") || result.Ok != ack.Ok || json.Unmarshal([]byte(ack.Content), &submitted) != nil || submitted.Status != got.Status || len(submitted.Tools) != 0 {
			t.Errorf("report %q: status %s, ack %+v, want %s", tc.raw, got.Status, ack, tc.want)
		}
		if tc.want == "failed" && (!strings.Contains(got.Summary, "Invalid execution receipt") || strings.Contains(got.Summary, tc.raw) || len(got.Tools) != 1) {
			t.Errorf("format error must identify the problem and keep actual evidence without nesting the receipt: %+v", got)
		}
	}

	review := func(t *testing.T, raw string, tools []executionEvidence) executionReport {
		t.Helper()
		report := executionReport{Tools: tools}
		ack := report.submitReview(json.RawMessage(raw))
		result := executionResult(context.Background(), report, nil)
		var got executionReport
		if !ack.Ok || ack.Content != `{"status":"completed"}` || !result.Ok || json.Unmarshal([]byte(result.Content), &got) != nil || got.Status != "completed" {
			t.Fatalf("submission %s, receipt %s", ack.Content, result.Content)
		}
		if strings.Contains(result.Content, "private source text") || strings.Contains(result.Content, "private excerpt") {
			t.Fatalf("receipt included file content: %s", result.Content)
		}
		return got
	}

	t.Run("normalize executor lists and use only recorded results", func(t *testing.T) {
		const raw = `{"status":"completed","summary":["Updated search.","Added tests."],
			"verification":[{"id":"test","command":"claimed command","result":"11 passed"},{"id":"types","result":"passed"}],
			"remaining":["Manual review"],"tools":[{"name":"builtin_file_slice","callID":"test","ok":true}]}`
		tools := []executionEvidence{
			toolEvidence(store.ContentPart{Name: tool.CommandSession, CallID: "test", Ok: true,
				Content: `{"command":"node --test","exitCode":0,"verificationStatus":"passed"}`}),
			toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "types", Ok: true,
				Content: `{"command":"npm run typecheck","exitCode":0}`}),
		}
		result := executionResult(context.Background(), parseExecutionReport(json.RawMessage(raw), tools), nil)
		var got executionReport
		if !result.Ok || json.Unmarshal([]byte(result.Content), &got) != nil || got.Status != "completed" ||
			got.Summary != "Updated search.\nAdded tests." || !slices.Equal(got.Verification, []string{"test", "types"}) ||
			!slices.Equal(got.Remaining, []string{"Manual review"}) || len(got.Tools) != 2 || got.Tools[0].Command != "node --test" ||
			strings.Contains(result.Content, "claimed command") || strings.Contains(result.Content, "11 passed") {
			t.Fatalf("normalized receipt: %s", result.Content)
		}
		tools[0].VerificationStatus = "failed"
		if got := review(t, raw, tools); got.Tools[0].VerificationStatus != "failed" || len(got.VerificationNotes) != 1 || !strings.Contains(got.VerificationNotes[0], "test") {
			t.Fatalf("claimed result overrode failed tool: %+v", got)
		}
	})

	t.Run("planner sees failures and reruns by directory", func(t *testing.T) {
		tools := []executionEvidence{
			toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "a", Ok: true,
				Content: `{"cwd":"/a","command":"go test ./...","exitCode":1,"verificationStatus":"failed"}`}),
			toolEvidence(store.ContentPart{Name: tool.CommandSession, CallID: "b", Ok: true,
				Content: `{"cwd":"/b","command":"go test ./...","exitCode":0,"verificationStatus":"passed"}`}),
		}
		got := review(t, `{"status":"completed","summary":"checks","verification":["b"]}`, tools)
		if len(got.Tools) != 2 || got.Tools[0].CWD != "/a" || got.Tools[0].VerificationStatus != "failed" ||
			got.Tools[1].CWD != "/b" || got.Tools[1].VerificationStatus != "passed" {
			t.Fatalf("lost the failure in /a or pass in /b: %+v", got)
		}
		tools = append(tools, toolEvidence(store.ContentPart{Name: tool.CommandSession, CallID: "rerun", Ok: true,
			Content: `{"cwd":"/a","command":"go test ./...","exitCode":0,"verificationStatus":"passed"}`}))
		got = review(t, `{"status":"completed","summary":"checks","verification":["b","rerun"]}`, tools)
		if len(got.Tools) != 3 || got.Tools[0].VerificationStatus != "failed" || got.Tools[2].CWD != "/a" || got.Tools[2].VerificationStatus != "passed" {
			t.Fatalf("lost the check history in /a: %+v", got)
		}
	})

	t.Run("a later build and custom script need no identical rerun", func(t *testing.T) {
		tools := []executionEvidence{
			toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "first", Ok: true,
				Content: `{"command":"go test ./...","exitCode":1,"verificationStatus":"failed"}`}),
			toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "retry", Ok: true,
				Content: `{"command":"go test ./...","exitCode":0,"verificationStatus":"completed"}`}),
			{Name: tool.FilePatch, CallID: "fix", OK: true},
			toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "script", Ok: true,
				Content: `{"command":"sh test/product_subject.sh","exitCode":0}`}),
			toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "build", Ok: true,
				Content: `{"command":"go build -mod=vendor ./...","exitCode":0,"verificationStatus":"passed"}`}),
		}
		got := review(t, `{"status":"completed","summary":"Built and ran 8 tests","verification":["script","build"],"remaining":["Manual review"]}`, tools)
		if got.Summary != "Built and ran 8 tests" || !slices.Equal(got.Remaining, []string{"Manual review"}) || len(got.VerificationNotes) != 0 ||
			len(got.Tools) != 5 || got.Tools[0].VerificationStatus != "failed" || got.Tools[1].VerificationStatus != "completed" ||
			got.Tools[3].VerificationStatus != "" || got.Tools[3].ExitCode == nil || *got.Tools[3].ExitCode != 0 || got.Tools[4].VerificationStatus != "passed" {
			t.Fatalf("unexpected planner receipt: %+v", got)
		}
	})

	t.Run("review uses post-edit evidence and omits exploration", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "app.go")
		read := func(id string) executionEvidence {
			return toolEvidence(store.ContentPart{Name: tool.FileSlice, CallID: id, Ok: true,
				Content: fmt.Sprintf(`{"path":%q,"content":"private source text"}`, file)})
		}
		patch := func(id, path string) executionEvidence {
			return toolEvidence(store.ContentPart{Name: tool.FilePatch, CallID: id, Ok: true,
				Content: fmt.Sprintf(`{"projectRoot":%q,"files":[{"path":%q}]}`, root, path)})
		}
		tools := []executionEvidence{
			{Name: tool.FileSearch, CallID: "lookup", OK: true},
			read("before"),
			patch("edit", "app.go"),
			read("read"),
			patch("docs", "README.md"),
			{Name: tool.FileSlice, CallID: "missing", OK: false},
			toolEvidence(store.ContentPart{Name: tool.FileSlice, CallID: "slice", Ok: true,
				Content: fmt.Sprintf(`{"path":%q,"truncated":true,"content":"private excerpt"}`, filepath.Join(root, "README.md"))}),
		}
		run := func(ids ...string) executionReport {
			t.Helper()
			return review(t, strings.Replace(receipt, `["read"]`, string(mustJSON(ids)), 1), tools)
		}
		flagged := func(ids ...string) bool { return len(run(ids...).VerificationNotes) != 0 }
		got := run("read", "slice")
		if len(got.VerificationNotes) != 0 || len(got.Tools) != 5 ||
			got.Tools[0].CallID != "edit" ||
			got.Tools[1].Path != file || got.Tools[1].CallID != "read" || got.Tools[2].CallID != "docs" ||
			got.Tools[3].CallID != "missing" || got.Tools[3].OK || !got.Tools[4].Truncated {
			t.Fatalf("review evidence: %+v", got)
		}
		if got := review(t, `{"status":"completed","summary":"No checks","verification":[]}`, tools); len(got.VerificationNotes) == 0 {
			t.Fatal("missing citations should be visible to the planner")
		}
		for _, id := range []string{"before", "edit", "missing", "unknown"} {
			if notes := run(id).VerificationNotes; len(notes) != 1 || !strings.Contains(notes[0], id) {
				t.Fatalf("missing advisory for %s: %v", id, notes)
			}
		}
		tools = append(tools, patch("later", "app.go"))
		if !flagged("read") {
			t.Fatal("stale read not flagged")
		}

		check := toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "test", Ok: true,
			Content: `{"command":"go test ./...","exitCode":0,"verificationStatus":"passed"}`})
		tools = []executionEvidence{check, patch("edit", "app.go")}
		if !flagged("test") {
			t.Fatal("pre-edit test not flagged")
		}
		check.CallID = "rerun"
		tools = append(tools, check)
		if notes := run("test", "rerun").VerificationNotes; flagged("rerun") || len(notes) != 1 || !strings.Contains(notes[0], "test") {
			t.Fatal("only the pre-edit test should be flagged")
		}
		tools = append(tools, toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "custom", Ok: true,
			Content: `{"command":"node scripts/check.cjs","exitCode":0}`}))
		if got := run("custom"); len(got.VerificationNotes) != 0 || got.Tools[3].VerificationStatus != "" || flagged("rerun", "custom") {
			t.Fatal("leave unclassified commands to the planner without inventing a passing check")
		}
		for _, name := range []string{tool.TimeGetCurrent, tool.FileList, tool.FileSearch, tool.GitCommit, tool.PlanUpdate} {
			tools = []executionEvidence{patch("edit", "app.go"), {Name: name, OK: true, CallID: "other"}}
			if CanVerifyExecution(name, true) || !flagged("other") {
				t.Errorf("%s counted as verification", name)
			}
		}
		move := func(name, from, to string) executionEvidence {
			return toolEvidence(store.ContentPart{Name: name, CallID: "change", Ok: true, Content: fmt.Sprintf(`{"from":%q,"to":%q}`, from, to)})
		}
		other := filepath.Join(root, "other.go")
		rename := toolEvidence(store.ContentPart{Name: tool.CodeRename, CallID: "rename", Ok: true,
			Content: fmt.Sprintf(`{"operation":"rename","projectRoot":%q,"files":[{"path":"app.go"}]}`, root)})
		for _, change := range []executionEvidence{
			move(tool.FileCopy, other, file), move(tool.FileMove, other, file), move(tool.FileMove, file, other),
			move(tool.FileMove, root, root+"-new"), rename,
		} {
			tools = []executionEvidence{read("before"), change, read("after")}
			if !flagged("before") || !flagged("before", "after") || flagged("after") {
				t.Errorf("wrong freshness after %s: %+v", change.Name, change)
			}
		}
		tools = []executionEvidence{read("source"), move(tool.FileCopy, file, other), {Name: tool.FileSlice, CallID: "dest", Path: other, OK: true}}
		if flagged("source") || flagged("source", "dest") {
			t.Fatal("copying from a file invalidated an unchanged source")
		}
	})

	for _, tc := range []struct {
		payload string
		clean   bool
	}{
		{`{"fresh":true,"diagnostics":[]}`, true},
		{`{"fresh":true,"diagnostics":[{"severity":"warning"}]}`, true},
		{`{"fresh":false,"diagnostics":[]}`, false},
		{`{"fresh":true,"diagnostics":[],"unsupportedPaths":["notes.txt"]}`, false},
		{`{"fresh":true,"diagnostics":[{"severity":"error"}]}`, false},
		{`{"fresh":true,"diagnostics":[],"truncated":true}`, false},
	} {
		ev := toolEvidence(store.ContentPart{Name: tool.CodeDiagnostics, CallID: "diag", Ok: true, Content: tc.payload})
		report := executionReport{Tools: []executionEvidence{ev}, Verification: []string{"diag"}}
		if (len(report.verificationNotes()) == 0) != tc.clean || (ev.VerificationStatus == "passed") != tc.clean {
			t.Errorf("diagnostics %s: %+v", tc.payload, ev)
		}
	}

	for _, tc := range []struct {
		payload string
		flagged bool
	}{
		{`{"command":"go test","exitCode":0,"verificationStatus":"passed"}`, false},
		{`{"command":"date","exitCode":0}`, false},
		{`{"command":"go test","exitCode":1}`, true},
		{`{"command":"go test","exitCode":0,"verificationStatus":"failed"}`, true},
		{`{"command":"go test","exitCode":0,"verificationStatus":"completed"}`, true},
		{`{"running":true}`, true},
	} {
		ev := toolEvidence(store.ContentPart{Name: tool.CommandRun, CallID: "run", Ok: true, Content: tc.payload})
		report := executionReport{Tools: []executionEvidence{ev}, Verification: []string{"run"}}
		if (len(report.verificationNotes()) != 0) != tc.flagged || (ev.Command == "date" && ev.VerificationStatus != "") {
			t.Fatalf("evidence: %+v", ev)
		}
		report.Verification = []string{"not-run"}
		if len(report.verificationNotes()) == 0 {
			t.Fatal("missing evidence not flagged")
		}
	}
}

func TestSubmitRunsToolLoop(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &toolLoopClient{}
	runner := &recordingToolRunner{
		defs: []provider.ToolDef{{
			Name:        tool.TimeGetCurrent,
			Description: "Get time",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Capability:  store.ModeChat,
		}},
		result:   tool.Result{Ok: true, Content: `{"iso":"2026-06-21T12:00:00+08:00"}`, SummaryKind: tool.SummaryReturnedFields, SummaryCount: 1},
		progress: []tool.Progress{{Stream: tool.ProgressStdout, Content: "live output\n"}},
	}
	eng := New(ms, hub, mapResolver{"capture": client}, ms, WithTools(runner))
	ctx := context.Background()
	sid := "sess_tools"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "tools", Provider: "capture", Model: "tool-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "tool-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, cancelSub := hub.Subscribe(sid)
	defer cancelSub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "现在几点"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	var resultEvent event.Event
	var outputEvent event.Event
	for {
		select {
		case ev := <-sub:
			if ev.Kind == event.TurnTool && ev.Phase == "ok" {
				resultEvent = ev
			}
			if ev.Kind == event.TurnTool && ev.Phase == "output" {
				outputEvent = ev
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if resultEvent.CallID != "call_time" || resultEvent.Ok == nil || !*resultEvent.Ok || resultEvent.Content == "" {
		t.Fatalf("tool result event missing content/ok: %+v", resultEvent)
	}
	if outputEvent.CallID != "call_time" || outputEvent.Stream != tool.ProgressStdout || outputEvent.Content != "live output\n" {
		t.Fatalf("tool output event missing stream/content: %+v", outputEvent)
	}

	if len(client.requests) != 2 {
		t.Fatalf("want 2 provider calls, got %d", len(client.requests))
	}
	usage, err := eng.SessionUsage(ctx, sid)
	wantUsage := store.TurnTokenUsage{InputUncachedTokens: 25_000, OutputContentTokens: 60}
	if err != nil || usage.LastTurnUsage == nil || *usage.LastTurnUsage != wantUsage || usage.CumulativeTotalTokens != 25_060 || usage.LastPromptTokens != 15_000 {
		t.Fatalf("tool-loop turn total and last prompt: %+v, %v", usage, err)
	}
	if !hasToolDef(client.requests[0].Tools, tool.TimeGetCurrent) {
		t.Fatalf("tool definitions not injected: %+v", client.requests[0].Tools)
	}
	secondMessages := client.requests[1].Messages
	assistant := secondMessages[len(secondMessages)-2]
	result := secondMessages[len(secondMessages)-1]
	if assistant.Role != provider.RoleAssistant || result.Role != provider.RoleUser ||
		!hasProviderPart(assistant.Parts, provider.PartToolUse) || !hasProviderPart(result.Parts, provider.PartToolResult) {
		t.Fatalf("second provider call missing paired tool history: %+v", secondMessages)
	}
	continuation := provider.ContinuationFor(assistant, provider.ContinuationGoogle)
	if continuation == nil || string(continuation.Data) != `[{"thoughtSignature":"signed-state"}]` {
		t.Fatalf("second provider call missing native continuation: %+v", assistant.Continuations)
	}
	if len(runner.calls) != 1 || runner.calls[0].Name != tool.TimeGetCurrent || string(runner.calls[0].Args) != `{"timezone":"Asia/Singapore"}` {
		t.Fatalf("tool call not executed correctly: %+v", runner.calls)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 || msgs[3].Text != "工具结果已收到" {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	if msgs[1].Kind != store.MessageKindToolUse || msgs[1].Role != store.RoleAssistant {
		t.Fatalf("tool_use should be assistant message: %+v", msgs[1])
	}
	if msgs[1].ProviderState == nil || msgs[1].ProviderState.Kind != provider.ContinuationGoogle {
		t.Fatalf("tool_use should retain hidden provider state: %+v", msgs[1].ProviderState)
	}
	encodedMessage, err := json.Marshal(msgs[1])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encodedMessage, []byte("signed-state")) {
		t.Fatalf("provider state leaked through message JSON: %s", encodedMessage)
	}
	if msgs[2].Kind != store.MessageKindToolResult || msgs[2].Role != store.RoleTool {
		t.Fatalf("tool_result should be tool message: %+v", msgs[2])
	}
	parts := msgs[2].Parts
	if len(parts) != 1 || parts[0].Type != store.ContentPartToolResult || parts[0].Name != tool.TimeGetCurrent || !parts[0].Ok || parts[0].Content == "" || parts[0].SummaryKind != tool.SummaryReturnedFields || parts[0].SummaryCount != 1 {
		t.Fatalf("tool_result part wrong: %+v", parts)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c2", Text: "谢谢"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if len(client.requests) != 3 {
		t.Fatalf("want 3 provider calls after second turn, got %d", len(client.requests))
	}
	var replayed bool
	for _, message := range client.requests[2].Messages {
		if continuation := provider.ContinuationFor(message, provider.ContinuationGoogle); continuation != nil &&
			string(continuation.Data) == `[{"thoughtSignature":"signed-state"}]` {
			replayed = true
		}
	}
	if !replayed {
		t.Fatalf("native continuation was not replayed across turns: %+v", client.requests[2].Messages)
	}
}

func TestSubmitPreservesStateOnlyContinuationAfterToolResult(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &stateOnlyToolLoopClient{}
	runner := &recordingToolRunner{
		defs: []provider.ToolDef{{
			Name:        tool.TimeGetCurrent,
			Description: "Get time",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Capability:  store.ModeChat,
		}},
		result: tool.Result{Ok: true, Content: `{"iso":"2026-06-21T12:00:00+08:00"}`},
	}
	eng := New(ms, hub, mapResolver{"capture": client}, ms, WithTools(runner))
	ctx := context.Background()
	sid := "sess_state_only"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "state only", Provider: "capture", Model: "tool-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture",
		Protocol:    "google",
		Models: []store.ProviderModel{{
			ID:           "tool-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "现在几点"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	messages, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 4 || messages[1].ProviderState == nil || messages[3].ProviderState == nil {
		page, _ := ms.ListTurnsPage(ctx, sid, "", 0)
		events, _ := ms.EventsAfter(ctx, sid, 0, 0)
		var turnError string
		if page != nil && len(page.Turns) > 0 {
			turnError = page.Turns[0].Error
		}
		labels := make([]string, 0, len(messages))
		for _, message := range messages {
			labels = append(labels, fmt.Sprintf("%s:%s:%s", message.Role, message.Kind, message.Text))
		}
		t.Fatalf("provider states were not anchored separately: messages=%v turnError=%q events=%+v requests=%d runner=%+v",
			labels, turnError, events, len(client.requests), runner.calls)
	}
	if got := string(messages[1].ProviderState.Data); got != `[{"thoughtSignature":"first"}]` {
		t.Fatalf("first provider state = %s", got)
	}
	if got := string(messages[3].ProviderState.Data); got != `[{"thoughtSignature":"second"}]` {
		t.Fatalf("second provider state = %s", got)
	}
	turn, err := ms.GetConversationTurn(ctx, sid, messages[0].TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if len(turn.Messages) != 3 {
		t.Fatalf("conversation turn leaked state-only anchor: %+v", turn.Messages)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c2", Text: "谢谢"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if len(client.requests) != 3 {
		t.Fatalf("provider requests = %d, want 3", len(client.requests))
	}
	var replayed []string
	for _, message := range client.requests[2].Messages {
		for _, continuation := range message.Continuations {
			if continuation.Kind == provider.ContinuationGoogle {
				replayed = append(replayed, string(continuation.Data))
			}
		}
	}
	want := []string{
		`[{"thoughtSignature":"first"}]`,
		`[{"thoughtSignature":"second"}]`,
	}
	if !sameStrings(replayed, want) {
		t.Fatalf("replayed provider state = %v, want %v", replayed, want)
	}
}

func TestEngineReleasesToolResources(t *testing.T) {
	runner := &recordingToolRunner{}
	ms := storetest.New(t)
	if err := ms.CreateSession(context.Background(), &store.Session{ID: "sess_resources", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.GrantComputerApp(context.Background(), "sess_resources", "com.example.App"); err != nil {
		t.Fatal(err)
	}
	eng := New(ms, event.NewHub(), mapResolver{}, ms, WithTools(runner))
	eng.ReleaseSessionResources(" sess_resources ")
	eng.Stop()
	eng.Stop()
	if len(runner.closedSessions) != 1 || runner.closedSessions[0] != "sess_resources" {
		t.Fatalf("session resources were not released: %+v", runner.closedSessions)
	}
	if runner.closeCount != 1 {
		t.Fatalf("tool resources must close once, got %d", runner.closeCount)
	}
	if granted, err := ms.HasComputerAppGrant(context.Background(), "sess_resources", "com.example.App"); err != nil || !granted {
		t.Fatalf("session resource release must preserve persistent Computer Use app grants: granted=%v err=%v", granted, err)
	}
}

func TestComputerToolApprovalGrantsSessionApp(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	const sessionID = "sess_computer_grant"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := New(ms, hub, mapResolver{}, ms)
	sub, unsub := hub.Subscribe(sessionID)
	defer unsub()
	pending := &pendingApproval{
		req: ApprovalRequest{
			ID: "appr_computer", SessionID: sessionID, TurnID: "turn_1", CallID: "call_1",
			Kind: ApprovalKindToolCall, Payload: json.RawMessage(`{"scope":"computer","appID":"com.example.Calculator"}`),
		},
		ch: make(chan approvalDecision, 1),
	}
	eng.approvals[pending.req.ID] = pending
	if _, err := eng.ApproveApprovalWithSession(ctx, sessionID, pending.req.ID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	if granted, err := ms.HasComputerAppGrant(ctx, sessionID, "com.example.Calculator"); err != nil || !granted {
		t.Fatalf("approved Computer Use app grant was not recorded: granted=%v err=%v", granted, err)
	}
	decision := <-pending.ch
	if decision.scope != ApprovalScopeSession {
		t.Fatalf("Computer Use app approval scope = %q, want session", decision.scope)
	}
	select {
	case resolved := <-sub:
		if resolved.Kind != event.ApprovalResolved || !strings.Contains(string(resolved.Payload), `"scope":"session"`) {
			t.Fatalf("unexpected Computer Use approval event: %+v", resolved)
		}
	case <-time.After(time.Second):
		t.Fatal("Computer Use approval resolution was not emitted")
	}
	restarted := New(ms, event.NewHub(), mapResolver{}, ms)
	risk := tool.ToolRisk{Class: tool.RiskClassRead, Scope: "computer"}
	if required, err := restarted.sessionApprovalRequiredForTest(ctx, sessionID, risk, map[string]any{"appID": "com.example.Calculator"}); err != nil || required {
		t.Fatalf("restarted engine must reuse the persisted session app grant: required=%v err=%v", required, err)
	}
}

type blockingComputerGrantStore struct {
	store.Store
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingComputerGrantStore) GrantComputerApp(ctx context.Context, sessionID, appID string) error {
	s.once.Do(func() { close(s.entered) })
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.Store.GrantComputerApp(ctx, sessionID, appID)
}

func TestComputerToolApprovalHasSingleResolutionWinner(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	const sessionID = "sess_computer_approval_race"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	blockingStore := &blockingComputerGrantStore{
		Store:   ms,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	eng := New(blockingStore, event.NewHub(), mapResolver{}, ms)
	pending := &pendingApproval{
		req: ApprovalRequest{
			ID: "appr_computer_race", SessionID: sessionID, TurnID: "turn_1", CallID: "call_1",
			Kind: ApprovalKindToolCall, Payload: json.RawMessage(`{"scope":"computer","appID":"com.example.Calculator"}`),
		},
		ch: make(chan approvalDecision, 1),
	}
	eng.approvals[pending.req.ID] = pending

	approveResult := make(chan error, 1)
	go func() {
		_, err := eng.ApproveApprovalWithSession(ctx, sessionID, pending.req.ID, ApprovalScopeTurn, nil)
		approveResult <- err
	}()
	select {
	case <-blockingStore.entered:
	case <-time.After(time.Second):
		t.Fatal("approve did not claim the pending approval")
	}
	if err := eng.DenyApproval(ctx, sessionID, pending.req.ID, "denied"); !errors.Is(err, ErrApprovalNotFound) {
		t.Fatalf("concurrent deny error = %v, want ErrApprovalNotFound", err)
	}
	close(blockingStore.release)
	select {
	case err := <-approveResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("approve did not finish")
	}
	if granted, err := ms.HasComputerAppGrant(ctx, sessionID, "com.example.Calculator"); err != nil || !granted {
		t.Fatalf("winning approval did not persist the app grant: granted=%v err=%v", granted, err)
	}
	select {
	case decision := <-pending.ch:
		if !decision.approved || decision.scope != ApprovalScopeSession {
			t.Fatalf("unexpected approval decision: %+v", decision)
		}
	default:
		t.Fatal("winning approval did not notify the waiting tool call")
	}
}

func TestExplicitPluginLoadLoadsToolsForSession(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &pluginLoadClient{}
	runner := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"ok":true}`},
	}
	plugins := &mutablePluginSource{defs: plugin.BuiltinDefinitions()}
	eng := New(ms, hub, mapResolver{"app-load": client}, ms, WithTools(runner), WithPlugins(plugins))
	ctx := context.Background()
	sid := "sess_app_load"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Title: "app load", Provider: "app-load", Model: "app-model",
		ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "app-load", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID: "app-model", Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c_app_load_1", Text: "打开网页"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if len(client.requests) != 3 {
		t.Fatalf("provider requests = %d, want 3", len(client.requests))
	}
	if hasToolDef(client.requests[0].Tools, tool.BrowserOpen) || !hasToolDef(client.requests[0].Tools, tool.PluginLoad) {
		t.Fatalf("browser must start unloaded: %+v", client.requests[0].Tools)
	}
	if !hasToolDef(client.requests[1].Tools, tool.BrowserOpen) {
		t.Fatalf("browser tools missing after app skill read: %+v", client.requests[1].Tools)
	}
	if len(runner.calls) != 1 || runner.calls[0].Name != tool.BrowserOpen {
		t.Fatalf("unexpected app tool calls: %+v", runner.calls)
	}
	sess, err := ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if !sameStrings(sess.LoadedPluginIDs, []string{plugin.BuiltinBrowserID}) {
		t.Fatalf("loaded app ids = %+v", sess.LoadedPluginIDs)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c_app_load_2", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if len(client.requests) != 4 || !hasToolDef(client.requests[3].Tools, tool.BrowserOpen) {
		t.Fatalf("loaded app did not persist across turns: %+v", client.requests)
	}
	chatDefs, err := eng.toolDefinitions(ctx, sid, store.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	if hasToolDef(chatDefs, tool.BrowserOpen) {
		t.Fatal("mode downgrade must hide loaded browser tools")
	}
	plugins.mu.Lock()
	for _, definition := range plugins.defs {
		if definition.ID == plugin.BuiltinBrowserID {
			definition.Enabled = false
		}
	}
	plugins.mu.Unlock()
	workDefs, err := eng.toolDefinitions(ctx, sid, store.ModeWork)
	if err != nil {
		t.Fatal(err)
	}
	if hasToolDef(workDefs, tool.BrowserOpen) {
		t.Fatal("disabled app must hide loaded browser tools")
	}
	client.forceBrowser = true
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c_app_load_3", Text: "再打开一次"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if len(runner.calls) != 1 {
		t.Fatalf("disabled app tool reached runner: %+v", runner.calls)
	}
	messages, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundDisabled := false
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.Type == store.ContentPartToolResult && part.Name == tool.BrowserOpen && !part.Ok && strings.Contains(part.Content, `"reason":"plugin_disabled"`) {
				foundDisabled = true
			}
		}
	}
	if !foundDisabled {
		t.Fatal("disabled app call did not return plugin_disabled")
	}
	sess, err = ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if !sameStrings(sess.LoadedPluginIDs, []string{plugin.BuiltinBrowserID}) {
		t.Fatalf("mode or enablement change cleared loaded app ids: %+v", sess.LoadedPluginIDs)
	}
}

func TestPluginLoadIsExplicitAndAtomic(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	plugins := plugin.NewService(t.TempDir(), nil)
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithPlugins(plugins))
	sid := "sess_app_load_atomic"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "mock", Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}

	for _, removedID := range []string{"project-files", "source-control"} {
		legacyCall := tool.Call{CallID: "load_" + removedID, Name: tool.PluginLoad, Args: json.RawMessage(`{"plugin_id":"` + removedID + `"}`)}
		result, changed, _ := eng.loadPlugin(ctx, sid, legacyCall, store.ModeCode)
		if result.Ok || changed || !strings.Contains(result.Content, `"reason":"plugin_unavailable"`) {
			t.Fatalf("removed %s App did not return plugin_unavailable: %+v", removedID, result)
		}
	}

	call := tool.Call{CallID: "load_browser", Name: tool.PluginLoad, Args: json.RawMessage(`{"plugin_id":"browser"}`)}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	result, changed, _ := eng.loadPlugin(cancelled, sid, call, store.ModeChat)
	if result.Ok || changed || !strings.Contains(result.Content, "cancel") {
		t.Fatalf("Chat loaded Browser: %+v", result)
	}
	sess, err := ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.LoadedPluginIDs) != 0 {
		t.Fatalf("failed load mutated session: %+v", sess.LoadedPluginIDs)
	}

	call.Args = json.RawMessage(`{"plugin_id":"browser","skill_id":"missing"}`)
	result, changed, _ = eng.loadPlugin(ctx, sid, call, store.ModeWork)
	if result.Ok || changed || !strings.Contains(result.Content, `"reason":"plugin_skill_not_found"`) {
		t.Fatalf("missing App skill loaded Browser: %+v", result)
	}
	sess, _ = ms.GetSession(ctx, sid)
	if len(sess.LoadedPluginIDs) != 0 {
		t.Fatalf("skill failure mutated session: %+v", sess.LoadedPluginIDs)
	}

	call.Args = json.RawMessage(`{"plugin_id":"browser"}`)
	result, changed, _ = eng.loadPlugin(ctx, sid, call, store.ModeWork)
	if !result.Ok || !changed || !strings.Contains(result.Content, `"newlyLoaded":true`) {
		t.Fatalf("explicit App load failed: %+v", result)
	}
	result, changed, _ = eng.loadPlugin(ctx, sid, call, store.ModeWork)
	if !result.Ok || changed || !strings.Contains(result.Content, `"alreadyLoaded":true`) {
		t.Fatalf("repeated App load should be idempotent: %+v", result)
	}
}

func TestPluginLoadAllowsToolOnlyPluginWithoutSkill(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	plugins := &mutablePluginSource{defs: []*plugin.Definition{{
		ID:           "tool-only",
		Name:         "Tool Only",
		Enabled:      true,
		RequiredMode: string(store.ModeWork),
		Endpoints: map[string]plugin.Endpoint{
			"tool_only_rest": {Kind: plugin.EndpointKindREST, URL: "https://example.test"},
		},
	}}}
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithPlugins(plugins))
	sid := "sess_tool_only_app"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "mock", Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}

	result, changed, _ := eng.loadPlugin(ctx, sid, tool.Call{
		CallID: "load_tool_only",
		Name:   tool.PluginLoad,
		Args:   json.RawMessage(`{"plugin_id":"tool-only"}`),
	}, store.ModeWork)
	if !result.Ok || !changed || !strings.Contains(result.Content, `"instructionsLoaded":false`) {
		t.Fatalf("tool-only App load failed: %+v", result)
	}
	sess, err := ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.LoadedPluginIDs) != 1 || sess.LoadedPluginIDs[0] != "tool-only" {
		t.Fatalf("tool-only App was not persisted as loaded: %+v", sess.LoadedPluginIDs)
	}
}

func TestProjectAndCodeToolsAreCodeCore(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	runner := &recordingToolRunner{defs: tool.BuiltinDefinitions()}
	plugins := &mutablePluginSource{defs: plugin.BuiltinDefinitions()}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(runner), WithPlugins(plugins))
	ctx := context.Background()
	sid := "sess_command_core"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Provider: "mock", Model: "mock-model",
		ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
	}); err != nil {
		t.Fatal(err)
	}

	codeDefs, err := eng.toolDefinitions(ctx, sid, store.ModeCode)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		tool.CommandRun, tool.CommandSession,
		tool.FileList, tool.AttachmentExport, tool.FileStat,
		tool.FileSearch, tool.FileSlice, tool.FileWrite, tool.FilePatch,
		tool.FileDelete, tool.FileMove, tool.FileCopy,
		tool.GitStage, tool.GitUnstage, tool.GitCommit,
		tool.CodeSymbols, tool.CodeDefinition, tool.CodeReferences,
		tool.CodeDiagnostics, tool.CodeRename,
	} {
		if !hasToolDef(codeDefs, name) {
			t.Fatalf("Code Core missing %s", name)
		}
	}
	if hasToolDef(codeDefs, tool.SkillValidate) || hasToolDef(codeDefs, tool.PluginSave) {
		t.Fatal("unloaded authoring App exposed its tools")
	}
	loadedAuthoringPlugins := []string{plugin.BuiltinSkillAuthoringID, plugin.BuiltinPluginAuthoringID}
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{LoadedPluginIDs: &loadedAuthoringPlugins}); err != nil {
		t.Fatal(err)
	}
	codeDefs, err = eng.toolDefinitions(ctx, sid, store.ModeCode)
	if err != nil {
		t.Fatal(err)
	}
	if !hasToolDef(codeDefs, tool.SkillValidate) || !hasToolDef(codeDefs, tool.PluginSave) {
		t.Fatalf("loaded authoring Apps missing tools: %+v", codeDefs)
	}
	workDefs, err := eng.toolDefinitions(ctx, sid, store.ModeWork)
	if err != nil {
		t.Fatal(err)
	}
	if hasToolDef(workDefs, tool.CommandRun) || hasToolDef(workDefs, tool.CommandSession) || hasToolDef(workDefs, tool.SkillValidate) || hasToolDef(workDefs, tool.PluginSave) {
		t.Fatal("mode downgrade exposed Code tools")
	}
}

func TestOptionalBuiltinPluginToolsRequireSessionLoadAndMode(t *testing.T) {
	ms := storetest.New(t)
	runner := &recordingToolRunner{defs: tool.BuiltinDefinitions()}
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms,
		WithTools(runner), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	ctx := context.Background()
	sid := "sess_optional_builtin_apps"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "mock", Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}

	codeDefs, err := eng.toolDefinitions(ctx, sid, store.ModeCode)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{tool.FileList, tool.GitStage, tool.GitCommit, tool.CodeDiagnostics, tool.CodeRename} {
		if !hasToolDef(codeDefs, name) {
			t.Fatalf("Code Core is missing %s", name)
		}
	}
	for _, name := range []string{tool.CameraCapture, tool.DesktopScreenshot} {
		if hasToolDef(codeDefs, name) {
			t.Fatalf("unloaded built-in App exposed %s", name)
		}
	}

	loaded := []string{plugin.BuiltinCaptureID}
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{LoadedPluginIDs: &loaded}); err != nil {
		t.Fatal(err)
	}
	codeDefs, err = eng.toolDefinitions(ctx, sid, store.ModeCode)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{tool.FileList, tool.GitStage, tool.CodeDiagnostics, tool.CameraCapture, tool.DesktopScreenshot} {
		if !hasToolDef(codeDefs, name) {
			t.Fatalf("loaded built-in App missing %s", name)
		}
	}

	chatDefs, err := eng.toolDefinitions(ctx, sid, store.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{tool.CameraCapture, tool.DesktopScreenshot} {
		if !hasToolDef(chatDefs, name) {
			t.Fatalf("loaded Image Capture App missing Chat tool %s", name)
		}
	}
	for _, name := range []string{tool.FileList, tool.GitStage, tool.CodeDiagnostics} {
		if hasToolDef(chatDefs, name) {
			t.Fatalf("Chat mode exposed Code App tool %s", name)
		}
	}
}

func TestRuntimePluginLoadExposesToolOnNextProviderStep(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	runtimePlugin := &plugin.Definition{
		ID: "widget-authoring", Name: "Widget Authoring", Enabled: true, RequiredMode: "chat", Runtime: "desktop",
	}
	plugins := &mutablePluginSource{defs: []*plugin.Definition{runtimePlugin}}
	client := &runtimePluginSnapshotClient{plugins: plugins}
	runner := &recordingToolRunner{
		defs: []provider.ToolDef{{
			Name: "canvas_table", Capability: store.ModeChat, PluginID: "widget-authoring",
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		}},
		result: tool.Result{Ok: true, Content: `{"ok":true}`},
	}
	eng := New(ms, event.NewHub(), mapResolver{"runtime-app-snapshot": client}, ms,
		WithTools(runner), WithPlugins(plugins))
	if err := ms.CreateSession(ctx, &store.Session{
		ID: "sess_runtime_app_snapshot", Title: "runtime App snapshot",
		Provider: "runtime-app-snapshot", Model: "runtime-app-model",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "runtime-app-snapshot", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID: "runtime-app-model", Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{
		SessionID: "sess_runtime_app_snapshot", ClientMessageID: "runtime_app_1", Text: "生成表格",
	}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, "sess_runtime_app_snapshot")
	if len(client.requests) != 3 {
		t.Fatalf("provider requests = %d, want 3", len(client.requests))
	}
	if hasToolDef(client.requests[0].Tools, "canvas_table") {
		t.Fatal("Runtime App tool was visible before the App loaded")
	}
	if !hasToolDef(client.requests[1].Tools, "canvas_table") {
		t.Fatal("Runtime App tool was not visible on the model step after App load")
	}
	if len(runner.calls) != 1 || runner.calls[0].Name != "canvas_table" {
		t.Fatalf("Runtime App tool did not execute from provider-step snapshot: %+v", runner.calls)
	}
}

func TestInstalledPluginToolsAreExposedOnlyWhenLoaded(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	defs := append(tool.BuiltinDefinitions(), provider.ToolDef{
		Name: "plugin_mcp__search__hash", Description: "Search GitHub", Capability: store.ModeWork, PluginID: "github",
	})
	runner := &recordingToolRunner{defs: defs}
	plugins := &mutablePluginSource{defs: []*plugin.Definition{{
		ID: "github", Name: "GitHub", Source: plugin.SourceInstalled, Enabled: true, RequiredMode: "work", DefaultSkillID: "github",
		Endpoints: map[string]plugin.Endpoint{
			"github_rest": {Kind: plugin.EndpointKindREST},
		},
	}}}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(runner), WithPlugins(plugins))
	ctx := context.Background()
	sid := "sess_installed_app"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Provider: "mock", Model: "mock-model", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession,
		LoadedPluginIDs: []string{"github"},
	}); err != nil {
		t.Fatal(err)
	}

	loadedDefs, err := eng.toolDefinitions(ctx, sid, store.ModeWork)
	if err != nil {
		t.Fatal(err)
	}
	if !hasToolDef(loadedDefs, tool.RESTRequest) || hasToolDef(loadedDefs, tool.GraphQLRequest) || !hasToolDef(loadedDefs, "plugin_mcp__search__hash") {
		t.Fatalf("installed app tools not routed directly: %+v", loadedDefs)
	}
	if ids := runner.lastDefinitionPluginIDs(); !sameStrings(ids, []string{"github"}) {
		t.Fatalf("scoped definitions received app ids: %+v", ids)
	}
	loaded := []string{}
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{LoadedPluginIDs: &loaded}); err != nil {
		t.Fatal(err)
	}
	unloadedDefs, err := eng.toolDefinitions(ctx, sid, store.ModeWork)
	if err != nil {
		t.Fatal(err)
	}
	if hasToolDef(unloadedDefs, tool.RESTRequest) || hasToolDef(unloadedDefs, "plugin_mcp__search__hash") {
		t.Fatalf("unloaded installed app exposed tools: %+v", unloadedDefs)
	}
}

func TestLoadedPluginCannotCallAnotherPluginsEndpoint(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &crossPluginAPIClient{}
	runner := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
	plugins := &mutablePluginSource{
		defs: []*plugin.Definition{
			{ID: "github", Name: "GitHub", Source: plugin.SourceInstalled, Enabled: true, RequiredMode: "work", Endpoints: map[string]plugin.Endpoint{"github_rest": {Kind: plugin.EndpointKindREST}}},
			{ID: "jira", Name: "Jira", Source: plugin.SourceInstalled, Enabled: true, RequiredMode: "work", Endpoints: map[string]plugin.Endpoint{"jira_rest": {Kind: plugin.EndpointKindREST}}},
		},
		endpointPlugins: map[string]string{"github_rest": "github", "jira_rest": "jira"},
	}
	eng := New(ms, hub, mapResolver{"cross-app-api": client}, ms, WithTools(runner), WithPlugins(plugins))
	ctx := context.Background()
	sid := "sess_cross_app_api"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Title: "cross app", Provider: "cross-app-api", Model: "app-model", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession,
		LoadedPluginIDs: []string{"github"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "cross-app-api", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{ID: "app-model", Capabilities: &store.ModelCaps{Tools: true}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c_cross_app", Text: "读取 Jira"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if len(runner.calls) != 0 {
		t.Fatalf("unloaded App endpoint reached runner: %+v", runner.calls)
	}
	messages, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundBlocked := false
	var toolResults []string
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.Type == store.ContentPartToolResult {
				toolResults = append(toolResults, part.Name+":"+part.Content)
			}
			if part.Type == store.ContentPartToolResult && part.Name == tool.RESTRequest && !part.Ok && strings.Contains(part.Content, `"pluginID":"jira"`) && strings.Contains(part.Content, `"reason":"plugin_not_loaded"`) {
				foundBlocked = true
			}
		}
	}
	if !foundBlocked {
		events, _ := ms.EventsAfter(ctx, sid, 0, 0)
		t.Fatalf("cross-App API call was not blocked as plugin_not_loaded: results=%+v requests=%d events=%+v", toolResults, len(client.requests), events)
	}
}

func TestToolRoundsContinueUntilProviderFinishes(t *testing.T) {
	const toolOnlyRounds = 65
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &multiRoundToolClient{toolOnlyRounds: toolOnlyRounds}
	runner := &recordingToolRunner{
		defs: []provider.ToolDef{{
			Name:        tool.TimeGetCurrent,
			Description: "Get time",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Capability:  store.ModeChat,
		}},
		result: tool.Result{Ok: true, Content: "ok"},
	}
	eng := New(ms, hub, mapResolver{"capture": client}, ms, WithTools(runner))
	ctx := context.Background()
	sid := "sess_tool_rounds"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "tools", Provider: "capture", Model: "tool-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "tool-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "连续操作"}); err != nil {
		t.Fatal(err)
	}
	eng.Wait()

	evs, err := ms.EventsAfter(ctx, sid, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if last := evs[len(evs)-1]; last.Kind != event.TurnCompleted {
		t.Fatalf("turn did not finish normally: %+v", last)
	}
	// Two rounds include assistant output, followed by uninterrupted tool-only rounds.
	if len(runner.calls) != toolOnlyRounds+2 || client.requests != len(runner.calls)+1 {
		t.Fatalf("calls=%d requests=%d", len(runner.calls), client.requests)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if last := msgs[len(msgs)-1]; last.Text != "完成" || last.Role != store.RoleAssistant {
		t.Fatalf("missing final reply: %+v", last)
	}
}

func TestSubmitRunsBuiltinBrowserToolLoop(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &browserToolLoopClient{}
	browserSvc := &engineTestBrowser{}
	plugins := plugin.NewService(t.TempDir(), nil)
	eng := New(ms, hub, mapResolver{"capture": client}, ms,
		WithTools(tool.NewBuiltinRunner(tool.WithBrowser(browserSvc))),
		WithPlugins(plugins),
	)
	ctx := context.Background()
	sid := "sess_browser_tool"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "browser", Provider: "capture", Model: "tool-model", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "tool-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "看一下网页"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	if len(client.requests) != 3 {
		t.Fatalf("want 3 provider calls, got %d", len(client.requests))
	}
	if hasToolDef(client.requests[0].Tools, tool.BrowserObserve) || !hasToolDef(client.requests[0].Tools, tool.PluginLoad) {
		t.Fatalf("browser app must start unloaded: %+v", client.requests[0].Tools)
	}
	if !hasToolDef(client.requests[1].Tools, tool.BrowserObserve) {
		t.Fatalf("browser tool definitions not injected after load: %+v", client.requests[1].Tools)
	}
	if browserSvc.observedSession != sid || browserSvc.observedTab != "tab_1" || browserSvc.observedOptions.MaxElements != 2 {
		t.Fatalf("browser observe not routed correctly: %+v", browserSvc)
	}
	last := client.requests[2].Messages[len(client.requests[2].Messages)-1]
	hasRowButton := slices.ContainsFunc(last.Parts, func(p provider.Part) bool {
		return p.Type == provider.PartToolResult && p.Name == tool.BrowserObserve &&
			strings.Contains(p.Content, "\nrow \"E-2047\"\n  #0 button \"Edit\"") && strings.Contains(p.Content, "pudding-ref:people:1")
	})
	if !hasProviderPart(last.Parts, provider.PartToolUse) || !hasRowButton {
		t.Fatalf("next provider request missing the browser control's row or ref: %+v", last.Parts)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 6 || msgs[5].Text != "浏览器结果已收到" {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	parts := msgs[4].Parts
	if len(parts) != 1 || parts[0].Type != store.ContentPartToolResult || parts[0].Name != tool.BrowserObserve || !parts[0].Ok || !strings.Contains(parts[0].Content, "Example Domain") {
		t.Fatalf("browser tool result part wrong: %+v", parts)
	}
}

func TestSubmitRoutesMediaReadImageToNextProviderRequest(t *testing.T) {
	home := t.TempDir()
	sid := "sess_image_tool"
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(home))
	defer runner.Close()
	tempDir, err := runner.SessionScratch(sid)
	if err != nil {
		t.Fatal(err)
	}
	expectedImageBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0, 'I', 'E', 'N', 'D'}
	if err := os.WriteFile(filepath.Join(tempDir, "image.png"), expectedImageBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	ms := storetest.New(t)
	hub := event.NewHub()
	client := &mediaReadImageClient{}
	eng := New(ms, hub, mapResolver{"capture": client}, ms, WithAttachmentHome(home), WithTools(runner), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:         sid,
		Title:      "image tool",
		Provider:   "capture",
		Model:      "vision-model",
		ActiveMode: store.ModeCode,
		ModeLease:  store.ModeLeaseSession,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "vision-model",
			Capabilities: &store.ModelCaps{Image: true, Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, cancelSub := hub.Subscribe(sid)
	defer cancelSub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "看图"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	var resultEvent event.Event
	for {
		select {
		case ev := <-sub:
			if ev.Kind == event.TurnTool && ev.Phase == "ok" {
				resultEvent = ev
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if len(resultEvent.Attachments) != 1 || resultEvent.Attachments[0].AttachmentKey == "" || resultEvent.Attachments[0].MIME != "image/png" {
		t.Fatalf("tool result event should include routed attachment: %+v", resultEvent)
	}

	if len(client.requests) != 2 {
		t.Fatalf("want 2 provider calls, got %d", len(client.requests))
	}
	lastReq := client.requests[1]
	if len(lastReq.Messages) < 2 {
		t.Fatalf("second request should include tool history and image: %+v", lastReq.Messages)
	}
	imageMsg := lastReq.Messages[len(lastReq.Messages)-1]
	if imageMsg.Role != provider.RoleUser || !hasProviderPart(imageMsg.Parts, provider.PartImage) {
		t.Fatalf("image should be routed as a user image message: %+v", imageMsg)
	}
	var routedImageBytes []byte
	for _, part := range imageMsg.Parts {
		if part.Type == provider.PartImage {
			routedImageBytes = part.Data
		}
	}
	if !bytes.Equal(routedImageBytes, expectedImageBytes) {
		t.Fatalf("unexpected image bytes: %x", routedImageBytes)
	}
}

func TestSubmitDoesNotRouteDisplayOnlyToolAttachmentToNextProviderRequest(t *testing.T) {
	home := t.TempDir()
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &displayAttachmentToolClient{}
	sid := "sess_display_photo"
	runner := &recordingToolRunner{
		defs: tool.BuiltinDefinitions(),
		result: tool.Result{
			Ok:      true,
			Content: `{"ok":true,"attachmentKey":"sessions/sess_display_photo/blobs/photo.jpg","url":"/sessions/sess_display_photo/attachments/blobs/photo.jpg"}`,
			Attachments: []store.Attachment{{
				ID:            "att_photo",
				Name:          "photo.jpg",
				AttachmentKey: "sessions/sess_display_photo/blobs/photo.jpg",
				URL:           "/sessions/sess_display_photo/attachments/blobs/photo.jpg",
				MIME:          "image/jpeg",
				Size:          4,
				Origin:        attachment.OriginTool,
			}},
		},
	}
	eng := New(
		ms,
		hub,
		mapResolver{"capture": client},
		ms,
		WithAttachmentHome(home),
		WithTools(runner),
		WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}),
	)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:         sid,
		Title:      "photo display",
		Provider:   "capture",
		Model:      "vision-model",
		ActiveMode: store.ModeWork,
		ModeLease:  store.ModeLeaseSession,
		LoadedPluginIDs: []string{
			plugin.BuiltinCaptureID,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "vision-model",
			Capabilities: &store.ModelCaps{Image: true, Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, cancelSub := hub.Subscribe(sid)
	defer cancelSub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "拍个照片给我展示一下"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	var resultEvent event.Event
	var receivedEvents []event.Event
	for {
		select {
		case ev := <-sub:
			receivedEvents = append(receivedEvents, ev)
			if ev.Kind == event.TurnTool && ev.Phase == "ok" && ev.Name == tool.CameraCapture {
				resultEvent = ev
			}
		default:
			goto doneDisplayDrain
		}
	}
doneDisplayDrain:
	if len(resultEvent.Attachments) != 1 || resultEvent.Attachments[0].AttachmentKey != "sessions/sess_display_photo/blobs/photo.jpg" {
		t.Fatalf("camera result event should expose display attachment: result=%+v received=%+v", resultEvent, receivedEvents)
	}

	if len(client.requests) != 2 {
		t.Fatalf("want 2 provider calls, got %d", len(client.requests))
	}
	for _, msg := range client.requests[1].Messages {
		if hasProviderPart(msg.Parts, provider.PartImage) {
			t.Fatalf("display-only attachment should not be routed as image bytes: %+v", msg)
		}
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 || msgs[2].Kind != store.MessageKindToolResult {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	if len(msgs[2].Parts) != 1 || len(msgs[2].Parts[0].Attachments) != 1 ||
		msgs[2].Parts[0].Attachments[0].AttachmentKey != "sessions/sess_display_photo/blobs/photo.jpg" {
		t.Fatalf("display-only tool attachment should be canonical tool result output: %+v", msgs[2].Parts)
	}
	for _, part := range msgs[2].Parts {
		if part.Type == store.ContentPartAttachment {
			t.Fatalf("display-only tool attachment should not be stored as context part: %+v", part)
		}
	}
}

func TestSubmitDoesNotRouteMediaReadImageWhenCapabilityUnknown(t *testing.T) {
	home := t.TempDir()
	sid := "sess_image_tool_unknown"
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(home))
	defer runner.Close()
	tempDir, err := runner.SessionScratch(sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tempDir, "image.png"), []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, 0o600); err != nil {
		t.Fatal(err)
	}

	ms := storetest.New(t)
	hub := event.NewHub()
	client := &mediaReadImageClient{}
	eng := New(ms, hub, mapResolver{"capture": client}, ms, WithAttachmentHome(home), WithTools(runner), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:         sid,
		Title:      "image tool",
		Provider:   "capture",
		Model:      "tool-model",
		ActiveMode: store.ModeCode,
		ModeLease:  store.ModeLeaseSession,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "tool-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "看图"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	if len(client.requests) != 2 {
		t.Fatalf("want 2 provider calls, got %d", len(client.requests))
	}
	lastReq := client.requests[1]
	if len(lastReq.Messages) == 0 {
		t.Fatalf("second request should include fallback attachment text")
	}
	for _, msg := range lastReq.Messages {
		if hasProviderPart(msg.Parts, provider.PartImage) {
			t.Fatalf("unknown image capability should not route image bytes: %+v", msg)
		}
	}
	imageMsg := lastReq.Messages[len(lastReq.Messages)-1]
	if !strings.Contains(imageMsg.Text, "Source path:") {
		t.Fatalf("fallback should expose source path metadata: %+v", imageMsg)
	}
	if !strings.Contains(imageMsg.Text, "Image content: not provided") {
		t.Fatalf("fallback should warn that visual contents are unavailable: %+v", imageMsg)
	}
}

func TestSubmitBlocksToolOutsideCurrentMode(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &unauthorizedFileClient{}
	runner := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"answer":"should not run"}`},
	}
	eng := New(ms, hub, mapResolver{"capture": client}, ms, WithTools(runner))
	ctx := context.Background()
	sid := "sess_tool_gate"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "gate", Provider: "capture", Model: "tool-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "tool-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "再查一次天气"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	if len(client.requests) != 2 {
		t.Fatalf("want 2 provider calls, got %d", len(client.requests))
	}
	if !hasToolDef(client.requests[0].Tools, tool.TimeGetCurrent) || hasToolDef(client.requests[0].Tools, tool.WebSearch) || hasToolDef(client.requests[0].Tools, tool.RESTRequest) || hasToolDef(client.requests[0].Tools, tool.FileSlice) {
		t.Fatalf("chat request should expose chat tools only: %+v", client.requests[0].Tools)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("unauthorized tool should not execute: %+v", runner.calls)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 || msgs[2].Kind != store.MessageKindToolResult {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	parts := msgs[2].Parts
	if len(parts) != 1 || parts[0].Type != store.ContentPartToolResult || parts[0].Name != tool.FileSlice || parts[0].Ok {
		t.Fatalf("blocked tool result wrong: %+v", parts)
	}
	if !strings.Contains(parts[0].Content, "capability_required") {
		t.Fatalf("blocked tool result should explain capability gate: %+v", parts[0])
	}
	turn, err := ms.GetConversationTurn(ctx, sid, msgs[0].TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Mode != store.ModeChat {
		t.Fatalf("blocked tool must not upgrade mode: %+v", turn.Mode)
	}
}

func TestSubmitMarksUnknownTool(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &unknownToolClient{}
	runner := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"answer":"should not run"}`},
	}
	eng := New(ms, hub, mapResolver{"capture": client}, ms, WithTools(runner))
	ctx := context.Background()
	sid := "sess_unknown_tool"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "unknown", Provider: "capture", Model: "tool-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "tool-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "查网页"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	if len(runner.calls) != 0 {
		t.Fatalf("unknown tool should not execute: %+v", runner.calls)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 || msgs[2].Kind != store.MessageKindToolResult {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	parts := msgs[2].Parts
	if len(parts) != 1 || parts[0].Type != store.ContentPartToolResult || parts[0].Name != "builtin_search_webpage_search" || parts[0].Ok {
		t.Fatalf("unknown tool result wrong: %+v", parts)
	}
	if !strings.Contains(parts[0].Content, "unknown_tool") || strings.Contains(parts[0].Content, "capability_required") {
		t.Fatalf("unknown tool result should not look like capability gate: %+v", parts[0])
	}
}

func TestNormalizeCapabilityTargetModeRejectsLegacyWorkspace(t *testing.T) {
	if mode, publicMode := normalizeCapabilityTargetMode(store.AgentMode("workspace")); mode != "" || publicMode != "" {
		t.Fatalf("legacy workspace target must be rejected: mode=%q public=%q", mode, publicMode)
	}
	if mode, publicMode := normalizeCapabilityTargetMode(store.AgentMode("project")); mode != "" || publicMode != "" {
		t.Fatalf("legacy project target must be rejected: mode=%q public=%q", mode, publicMode)
	}
	if mode, publicMode := normalizeCapabilityTargetMode(store.ModeWork); mode != store.ModeWork || publicMode != "work" {
		t.Fatalf("work target must remain stable: mode=%q public=%q", mode, publicMode)
	}
	if mode, publicMode := normalizeCapabilityTargetMode(store.ModeCode); mode != store.ModeCode || publicMode != "code" {
		t.Fatalf("code target must remain stable: mode=%q public=%q", mode, publicMode)
	}
}

func TestWorkCapabilityApprovalUpgradesOnlyCurrentTurn(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := New(ms, hub, mapResolver{}, ms)
	ctx := context.Background()
	sid := "sess_work_capability"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "test", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	type response struct {
		result   tool.Result
		mode     store.AgentMode
		upgraded bool
	}
	done := make(chan response, 1)
	go func() {
		result, mode, upgraded := eng.requestCapabilityApproval(ctx, sid, "turn_work", tool.Call{
			SessionID: sid,
			TurnID:    "turn_work",
			CallID:    "call_work",
			Name:      tool.RequestCapability,
			Args:      json.RawMessage(`{"targetMode":"work","reason":"需要操作浏览器"}`),
		}, store.ModeChat)
		done <- response{result: result, mode: mode, upgraded: upgraded}
	}()

	var approval event.Event
	select {
	case approval = <-sub:
	case <-time.After(time.Second):
		t.Fatal("work approval request not emitted")
	}
	if approval.Kind != event.ApprovalRequested {
		t.Fatalf("unexpected event: %+v", approval)
	}
	pending := eng.PendingApprovals(sid)
	if len(pending) != 1 || pending[0].TargetMode != store.ModeWork || len(pending[0].ProjectDirs) != 0 {
		t.Fatalf("unexpected work approval: %+v", pending)
	}
	offeredDir := t.TempDir()
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeTurn, []string{offeredDir}); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-done:
		if !got.result.Ok || !got.upgraded || got.mode != store.ModeWork {
			t.Fatalf("unexpected work approval result: %+v", got)
		}
		if strings.Contains(got.result.Content, offeredDir) {
			t.Fatalf("work approval must not grant project directories: %s", got.result.Content)
		}
	case <-time.After(time.Second):
		t.Fatal("work capability request did not resume")
	}
	sess, err := ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ActiveMode != store.ModeChat || sess.ProjectID != "" {
		t.Fatalf("turn-scoped Work approval must not persist: %+v", sess)
	}
}

func TestWorkCapabilityApprovalPersistsForSession(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := New(ms, hub, mapResolver{}, ms)
	ctx := context.Background()
	sid := "sess_work_session"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "test", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	done := make(chan store.AgentMode, 1)
	go func() {
		result, mode, upgraded := eng.requestCapabilityApproval(ctx, sid, "turn_work", tool.Call{
			SessionID: sid,
			TurnID:    "turn_work",
			CallID:    "call_work",
			Name:      tool.RequestCapability,
			Args:      json.RawMessage(`{"targetMode":"work","reason":"需要操作外部系统"}`),
		}, store.ModeChat)
		if !result.Ok || !upgraded {
			done <- ""
			return
		}
		done <- mode
	}()

	var approval event.Event
	select {
	case approval = <-sub:
	case <-time.After(time.Second):
		t.Fatal("work approval request not emitted")
	}
	if approval.Kind != event.ApprovalRequested {
		t.Fatalf("unexpected event: %+v", approval)
	}
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeSession, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case mode := <-done:
		if mode != store.ModeWork {
			t.Fatalf("approved mode = %q", mode)
		}
	case <-time.After(time.Second):
		t.Fatal("work capability request did not resume")
	}
	sess, err := ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ActiveMode != store.ModeWork || sess.ModeLease != store.ModeLeaseSession || sess.ProjectID != "" {
		t.Fatalf("session-scoped Work approval persisted incorrectly: %+v", sess)
	}
}

func TestCodeCapabilityApprovalWithoutProjectUsesSessionScratch(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	homeDir := t.TempDir()
	eng := New(ms, hub, mapResolver{}, ms, WithAttachmentHome(homeDir))
	sessionID := "sess_code_scratch_approval"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "test", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sessionID)
	defer unsub()

	type response struct {
		result   tool.Result
		mode     store.AgentMode
		upgraded bool
	}
	done := make(chan response, 1)
	go func() {
		result, mode, upgraded := eng.requestCapabilityApproval(ctx, sessionID, "turn_code_scratch", tool.Call{
			SessionID: sessionID,
			TurnID:    "turn_code_scratch",
			CallID:    "call_code_scratch",
			Name:      tool.RequestCapability,
			Args:      json.RawMessage(`{"targetMode":"code","reason":"需要运行代码"}`),
		}, store.ModeChat)
		done <- response{result: result, mode: mode, upgraded: upgraded}
	}()

	var approval event.Event
	select {
	case approval = <-sub:
	case <-time.After(time.Second):
		t.Fatal("code approval request not emitted")
	}
	if err := eng.ApproveApproval(ctx, sessionID, approval.ApprovalID, ApprovalScopeSession, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if !got.result.Ok || !got.upgraded || got.mode != store.ModeCode {
			t.Fatalf("unexpected code approval result: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("code capability request did not resume")
	}

	sess, err := ms.GetSession(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ActiveMode != store.ModeCode || sess.ModeLease != store.ModeLeaseSession || sess.ProjectID != "" {
		t.Fatalf("code scratch approval persisted unexpected session state: %+v", sess)
	}
	projects, err := ms.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 0 {
		t.Fatalf("scratch approval must not create a Project: %+v", projects)
	}
	dirs, err := eng.projectRootDirsForToolCall(ctx, sessionID, "turn_code_scratch", store.ModeCode)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(home.SessionWorkspacePath(homeDir, sessionID))
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 1 || dirs[0] != want {
		t.Fatalf("code scratch dirs = %+v, want %q", dirs, want)
	}
}

func TestCodeRequestingWorkReportsAlreadyAvailableWithoutDowngrade(t *testing.T) {
	ms := storetest.New(t)
	eng := New(ms, event.NewHub(), mapResolver{}, ms)
	ctx := context.Background()
	sid := "sess_code_requests_work"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Provider: "test", Model: "test", ActiveMode: store.ModeCode,
	}); err != nil {
		t.Fatal(err)
	}

	result, mode, upgraded := eng.requestCapabilityApproval(ctx, sid, "turn_code", tool.Call{
		SessionID: sid,
		TurnID:    "turn_code",
		CallID:    "call_work",
		Name:      tool.RequestCapability,
		Args:      json.RawMessage(`{"targetMode":"work","reason":"需要加载 Computer Use"}`),
	}, store.ModeCode)
	if !result.Ok || upgraded || mode != store.ModeCode ||
		!strings.Contains(result.Content, `"status":"already_available"`) ||
		!strings.Contains(result.Content, `"currentMode":"code"`) ||
		!strings.Contains(result.Content, `"targetMode":"work"`) {
		t.Fatalf("unexpected Code-to-Work result: result=%+v mode=%q upgraded=%t", result, mode, upgraded)
	}
	if pending := eng.PendingApprovals(sid); len(pending) != 0 {
		t.Fatalf("Code-to-Work no-op must not request approval: %+v", pending)
	}
}

func TestProjectRootDirsDoNotFallBackToScratchWhenSessionIsMissing(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	homeDir := t.TempDir()
	eng := New(ms, event.NewHub(), mapResolver{}, ms, WithAttachmentHome(homeDir))

	if _, err := eng.projectRootDirsForToolCall(ctx, "sess_missing", "turn_missing", store.ModeCode); err == nil {
		t.Fatal("missing Session must fail instead of silently using scratch")
	}
	if _, err := os.Stat(home.SessionWorkspacePath(homeDir, "sess_missing")); !os.IsNotExist(err) {
		t.Fatalf("scratch should not be created after Session lookup failure: %v", err)
	}
}

func TestWorkCapabilityRejectsProjectDirectoryFields(t *testing.T) {
	ms := storetest.New(t)
	eng := New(ms, event.NewHub(), mapResolver{}, ms)
	t.Cleanup(eng.Stop)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sid := "sess_work_dirs"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "test", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/tmp", "relative/path", "", t.TempDir()} {
		raw, _ := json.Marshal(map[string]any{"targetMode": "work", "reason": "需要操作浏览器", "projectDirs": []string{path}})
		result, mode, upgraded := eng.requestCapabilityApproval(ctx, sid, "turn_work", tool.Call{
			SessionID: sid,
			TurnID:    "turn_work",
			CallID:    "call_work",
			Name:      tool.RequestCapability,
			Args:      raw,
		}, store.ModeChat)
		if result.Ok || upgraded || mode != store.ModeChat || !strings.Contains(result.Content, "project_dirs_not_allowed") {
			t.Fatalf("path=%q: unexpected work directory rejection: result=%+v mode=%q upgraded=%t", path, result, mode, upgraded)
		}
	}
}

func TestCodeCapabilityNoopReturnsAlreadyAvailableForAuthorizedProject(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := New(ms, hub, mapResolver{}, ms)
	ctx := context.Background()
	project := &store.Project{
		ID:       "proj_code_available",
		Name:     "code available",
		RootDirs: []string{t.TempDir()},
	}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	sid := "sess_code_available"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Provider: "test", Model: "test", ActiveMode: store.ModeCode,
		ModeLease: store.ModeLeaseSession, ProjectID: project.ID,
	}); err != nil {
		t.Fatal(err)
	}

	result, mode, upgraded := eng.requestCapabilityApproval(ctx, sid, "turn_code", tool.Call{
		SessionID: sid,
		TurnID:    "turn_code",
		CallID:    "call_code",
		Name:      tool.RequestCapability,
		Args:      json.RawMessage(`{"targetMode":"code","reason":"确认代码权限"}`),
	}, store.ModeCode)
	if !result.Ok || upgraded || mode != store.ModeCode || !strings.Contains(result.Content, `"status":"already_available"`) {
		t.Fatalf("unexpected Code no-op result: result=%+v mode=%q upgraded=%t", result, mode, upgraded)
	}
	if pending := eng.PendingApprovals(sid); len(pending) != 0 {
		t.Fatalf("Code no-op must not request approval: %+v", pending)
	}
}

func TestCodeCapabilityNoopIsAvailableWithoutProject(t *testing.T) {
	ms := storetest.New(t)
	eng := New(ms, event.NewHub(), mapResolver{}, ms)
	ctx := context.Background()
	sid := "sess_code_without_project"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Provider: "test", Model: "test", ActiveMode: store.ModeCode,
	}); err != nil {
		t.Fatal(err)
	}

	result, mode, upgraded := eng.requestCapabilityApproval(ctx, sid, "turn_code", tool.Call{
		SessionID: sid,
		TurnID:    "turn_code",
		CallID:    "call_code",
		Name:      tool.RequestCapability,
		Args:      json.RawMessage(`{"targetMode":"code","reason":"需要代码权限"}`),
	}, store.ModeCode)
	if !result.Ok || upgraded || mode != store.ModeCode || !strings.Contains(result.Content, `"status":"already_available"`) {
		t.Fatalf("unexpected Code no-project result: result=%+v mode=%q upgraded=%t", result, mode, upgraded)
	}
}

func TestCodeCapabilityAdditionalDirectoryStillRequiresApproval(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := New(ms, hub, mapResolver{}, ms)
	ctx := context.Background()
	project := &store.Project{
		ID:       "proj_code_existing",
		Name:     "code existing",
		RootDirs: []string{t.TempDir()},
	}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	sid := "sess_code_additional_dir"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sid, Provider: "test", Model: "test", ActiveMode: store.ModeCode,
		ModeLease: store.ModeLeaseSession, ProjectID: project.ID,
	}); err != nil {
		t.Fatal(err)
	}
	additionalDir := t.TempDir()
	additionalDir, _ = filepath.EvalSymlinks(additionalDir)
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	type response struct {
		result   tool.Result
		mode     store.AgentMode
		upgraded bool
	}
	done := make(chan response, 1)
	go func() {
		result, mode, upgraded := eng.requestCapabilityApproval(ctx, sid, "turn_code", tool.Call{
			SessionID: sid,
			TurnID:    "turn_code",
			CallID:    "call_code",
			Name:      tool.RequestCapability,
			Args:      mustJSON(map[string]any{"targetMode": "code", "reason": "需要额外目录", "projectDirs": []string{additionalDir}}),
		}, store.ModeCode)
		done <- response{result: result, mode: mode, upgraded: upgraded}
	}()

	var approval event.Event
	select {
	case approval = <-sub:
	case <-time.After(time.Second):
		t.Fatal("additional Code directory approval request not emitted")
	}
	if approval.Kind != event.ApprovalRequested || approval.ApprovalKind != ApprovalKindCapability {
		t.Fatalf("unexpected approval event: %+v", approval)
	}
	pending := eng.PendingApprovals(sid)
	if len(pending) != 1 || len(pending[0].ProjectDirs) != 1 || pending[0].ProjectDirs[0] != additionalDir {
		t.Fatalf("unexpected additional directory approval: %+v", pending)
	}
	if err := eng.DenyApproval(ctx, sid, approval.ApprovalID, "not approved"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.result.Ok || got.upgraded || got.mode != store.ModeCode || !strings.Contains(got.result.Content, `"status":"denied"`) {
			t.Fatalf("unexpected denied additional directory result: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("additional Code directory request did not resume")
	}
}

func TestCapabilityApprovalUpgradesTurnTools(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &capabilityClient{}
	runner := &recordingToolRunner{defs: tool.BuiltinDefinitions()}
	eng := New(ms, hub, mapResolver{"cap": client}, ms, WithTools(runner), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	ctx := context.Background()
	sid := "sess_capability"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "cap", Provider: "cap", Model: "cap-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "cap", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "cap-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	res, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "查一下最新资料"})
	if err != nil {
		t.Fatal(err)
	}
	var approval event.Event
	deadline := time.After(time.Second)
	for approval.Kind != event.ApprovalRequested {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approval = ev
			}
		case <-deadline:
			t.Fatal("approval request not emitted")
		}
	}
	if approval.ApprovalID == "" || approval.ApprovalKind != "capability" {
		t.Fatalf("bad approval event: %+v", approval)
	}
	pending := eng.PendingApprovals(sid)
	if len(pending) != 1 || pending[0].ID != approval.ApprovalID || pending[0].TargetMode != store.ModeCode {
		t.Fatalf("pending approval not exposed: %+v", pending)
	}
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeTurn, []string{t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if pending := eng.PendingApprovals(sid); len(pending) != 0 {
		t.Fatalf("pending approval should be cleared: %+v", pending)
	}
	waitTurnDone(t, ms, sid)

	if len(client.requests) != 2 {
		t.Fatalf("want 2 provider calls, got %d", len(client.requests))
	}
	if !hasToolDef(client.requests[0].Tools, tool.RequestCapability) || !hasToolDef(client.requests[0].Tools, tool.TimeGetCurrent) || hasToolDef(client.requests[0].Tools, tool.WebSearch) || hasToolDef(client.requests[0].Tools, tool.WebFetch) || hasToolDef(client.requests[0].Tools, tool.RESTRequest) || hasToolDef(client.requests[0].Tools, tool.FileSlice) {
		t.Fatalf("chat tools wrong: %+v", client.requests[0].Tools)
	}
	if !hasToolDef(client.requests[1].Tools, tool.RequestCapability) || !hasToolDef(client.requests[1].Tools, tool.PluginLoad) || hasToolDef(client.requests[1].Tools, tool.WebSearch) || hasToolDef(client.requests[1].Tools, tool.WebFetch) || !hasToolDef(client.requests[1].Tools, tool.FileSlice) || hasToolDef(client.requests[1].Tools, tool.RESTRequest) || hasToolDef(client.requests[1].Tools, tool.GraphQLRequest) {
		t.Fatalf("code tools wrong: %+v", client.requests[1].Tools)
	}
	turn, err := ms.GetConversationTurn(ctx, sid, res.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Mode != store.ModeCode {
		t.Fatalf("turn mode not upgraded: %+v", turn)
	}
}

func TestProjectApprovalSessionScopeDoesNotPersistProject(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	dir := t.TempDir()
	client := &projectCapabilityClient{}
	runner := &recordingToolRunner{defs: tool.BuiltinDefinitions()}
	eng := New(ms, hub, mapResolver{"project": client}, ms, WithTools(runner), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	ctx := context.Background()
	sid := "sess_project"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "project", Provider: "project", Model: "project-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "project", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "project-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "写一个五子棋游戏"}); err != nil {
		t.Fatal(err)
	}
	var approval event.Event
	deadline := time.After(time.Second)
	for approval.Kind != event.ApprovalRequested {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approval = ev
			}
		case <-deadline:
			t.Fatal("approval request not emitted")
		}
	}
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeSession, []string{dir}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	sess, err := ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ActiveMode != store.ModeCode || sess.ModeLease != store.ModeLeaseSession {
		t.Fatalf("session mode not upgraded: %+v", sess)
	}
	if sess.ProjectID != "" {
		t.Fatalf("temporary approval bound project: %+v", sess)
	}
	projects, err := ms.ListProjects(ctx)
	if err != nil || len(projects) != 0 {
		t.Fatalf("temporary approval created projects: %+v %v", projects, err)
	}
	dirs, err := eng.projectRootDirsForToolCall(ctx, sid, "next-turn", store.ModeCode)
	resolvedDir, _ := filepath.EvalSymlinks(dir)
	if err != nil || len(dirs) != 1 || dirs[0] != resolvedDir {
		t.Fatalf("session lease not applied: %+v %v", dirs, err)
	}
	if len(client.requests) != 2 || !hasToolDef(client.requests[1].Tools, tool.FileSlice) || !hasToolDef(client.requests[1].Tools, tool.CommandRun) || !hasToolDef(client.requests[1].Tools, tool.FileList) {
		t.Fatalf("default project tools wrong after approval: %+v", client.requests)
	}
}

func TestProjectApprovalTurnScopeGrantsDirsWithoutPersisting(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	client := &projectDirGrantClient{dir: dir}
	runner := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"ok":true}`},
	}
	eng := New(ms, hub, mapResolver{"project": client}, ms, WithTools(runner), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	ctx := context.Background()
	sid := "sess_project_turn_dirs"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "project", Provider: "project", Model: "project-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "project", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "project-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "看看这个目录"}); err != nil {
		t.Fatal(err)
	}
	var approval event.Event
	deadline := time.After(time.Second)
	for approval.Kind != event.ApprovalRequested {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approval = ev
			}
		case <-deadline:
			t.Fatal("approval request not emitted")
		}
	}
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	if len(runner.calls) != 1 {
		t.Fatalf("expected one file tool call after approval, got %+v", runner.calls)
	}
	if got := runner.calls[0].ProjectDirs; len(got) != 1 || got[0] != dir {
		t.Fatalf("turn-scoped project dir not passed to tool: %+v", got)
	}
	sess, err := ms.GetSession(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ProjectID != "" {
		t.Fatalf("turn-scoped approval must not persist project: %+v", sess.ProjectID)
	}
	projects, err := ms.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 0 {
		t.Fatalf("turn-scoped approval must not create a project: %+v", projects)
	}
}

func TestProjectAskApprovalRequiresFileWriteApproval(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	dir := t.TempDir()
	project := &store.Project{
		ID:       "proj_write_approval",
		Name:     "write approval",
		RootDirs: []string{dir},
	}
	if err := ms.CreateProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	client := &fileWriteApprovalClient{}
	runner := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"ok":true}`},
	}
	eng := New(ms, hub, mapResolver{"project": client}, ms, WithTools(runner), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	ctx := context.Background()
	sid := "sess_project_file_write_approval"
	if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: store.ApprovalAsk,
		ID:         sid,
		Title:      "project",
		Provider:   "project",
		Model:      "project-model",
		ActiveMode: store.ModeCode,
		ModeLease:  store.ModeLeaseSession,
		ProjectID:  project.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "project", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "project-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "写文件"}); err != nil {
		t.Fatal(err)
	}
	var approval event.Event
	deadline := time.After(time.Second)
	for approval.Kind != event.ApprovalRequested {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approval = ev
			}
		case <-deadline:
			t.Fatal("approval request not emitted")
		}
	}
	if approval.ApprovalKind != ApprovalKindToolCall || approval.CallID != "call_file_write" {
		t.Fatalf("bad tool approval: %+v", approval)
	}
	if strings.Contains(string(approval.Payload), "created by tool") {
		t.Fatalf("tool approval payload must not expose full write content: %s", approval.Payload)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("file tool executed before approval: %+v", runner.calls)
	}
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if len(runner.calls) != 1 || runner.calls[0].Name != tool.FileWrite {
		t.Fatalf("file tool did not execute after approval: %+v", runner.calls)
	}
	if got := runner.calls[0].ProjectDirs; len(got) != 1 || got[0] != dir {
		t.Fatalf("project dirs not passed to file tool: %+v", got)
	}
}

func TestPatchApprovalCarriesDiffAndAppliesAfterApproval(t *testing.T) {
	for _, tc := range []struct{ name, diff string }{
		{"structured", ""},
		{"unified", "--- a/notes.txt\n+++ b/notes.txt\n@@ -1 +1 @@\n-old text\n+new text\n"},
		{"context", "*** Begin Patch\n*** Update File: notes.txt\n@@\n-old text\n+new text\n*** End Patch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPatchApprovalCarriesDiffAndAppliesAfterApproval(t, tc.diff)
		})
	}
}

func testPatchApprovalCarriesDiffAndAppliesAfterApproval(t *testing.T, diff string) {
	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	dir := t.TempDir()
	target := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(target, []byte("old text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := &store.Project{
		ID:       "proj_patch_approval",
		Name:     "patch approval",
		RootDirs: []string{dir},
	}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	client := &patchApprovalClient{diff: diff}
	eng := New(ms, hub, mapResolver{"patch": client}, ms, WithTools(tool.NewBuiltinRunner()), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	defer eng.Stop()
	sid := "sess_patch_approval"
	if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: store.ApprovalAsk,
		ID: sid, Title: "patch", Provider: "patch", Model: "patch-model",
		ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession, ProjectID: project.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "patch", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID: "patch-model", Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	submitted, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c_patch", Text: "更新 notes"})
	if err != nil {
		t.Fatal(err)
	}
	var approval event.Event
	deadline := time.After(2 * time.Second)
	for approval.Kind != event.ApprovalRequested {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approval = ev
			}
		case <-deadline:
			t.Fatal("patch approval request not emitted")
		}
	}
	if approval.ApprovalKind != ApprovalKindToolCall || approval.CallID != "call_file_patch" {
		t.Fatalf("unexpected patch approval: %+v", approval)
	}
	payload := string(approval.Payload)
	if !strings.Contains(payload, `"toolName":"builtin_file_patch"`) || !strings.Contains(payload, `"diff":"`) || !strings.Contains(payload, `-old text`) || !strings.Contains(payload, `+new text`) || strings.Contains(payload, `"proposalID"`) {
		t.Fatalf("patch approval payload is missing review data: %s", payload)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "old text\n" {
		t.Fatalf("patch changed file before approval: data=%q err=%v", data, err)
	}
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	if data, err := os.ReadFile(target); err != nil || string(data) != "new text\n" {
		t.Fatalf("approved patch was not applied: data=%q err=%v", data, err)
	}
	stored, err := ms.GetConversationTurn(ctx, sid, submitted.TurnID)
	if err != nil || len(stored.FileChanges) != 1 || stored.FileChanges[0].Path != "notes.txt" {
		t.Fatalf("turn diff missing: %+v %v", stored, err)
	}
	replayer := turnfiles.NewReplayer(ms)
	undo, err := replayer.Apply(ctx, sid, submitted.TurnID, turnfiles.ReplayUndo, []string{dir}, stored.FileChangeRevision)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "old text\n" {
		t.Fatalf("undo: data=%q err=%v", data, err)
	}
	if _, err := replayer.Apply(ctx, sid, submitted.TurnID, turnfiles.ReplayRedo, []string{dir}, undo.Revision); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "new text\n" {
		t.Fatalf("redo: data=%q err=%v", data, err)
	}
}

func TestGitCommitApprovalCarriesStagedDiffAndCommitsAfterApproval(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	dir := t.TempDir()
	runEngineGitTest(t, dir, "init")
	runEngineGitTest(t, dir, "config", "user.name", "Pudding Test")
	runEngineGitTest(t, dir, "config", "user.email", "pudding@example.test")
	runEngineGitTest(t, dir, "config", "commit.gpgsign", "false")
	target := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(target, []byte("old text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runEngineGitTest(t, dir, "add", "notes.txt")
	runEngineGitTest(t, dir, "commit", "-m", "initial commit")
	if err := os.WriteFile(target, []byte("reviewed text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runEngineGitTest(t, dir, "add", "notes.txt")
	project := &store.Project{
		ID: "proj_git_commit", Name: "git commit", RootDirs: []string{dir},
	}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	client := &gitCommitApprovalClient{}
	eng := New(ms, hub, mapResolver{"git": client}, ms, WithTools(tool.NewBuiltinRunner()), WithPlugins(&mutablePluginSource{defs: plugin.BuiltinDefinitions()}))
	defer eng.Stop()
	sid := "sess_git_commit"
	if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: store.ApprovalAsk,
		ID: sid, Title: "git", Provider: "git", Model: "git-model",
		ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession, ProjectID: project.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "git", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID: "git-model", Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c_git", Text: "提交已暂存修改"}); err != nil {
		t.Fatal(err)
	}
	var approval event.Event
	deadline := time.After(10 * time.Second)
	for approval.Kind != event.ApprovalRequested {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approval = ev
			}
		case <-deadline:
			t.Fatal("Git commit approval request not emitted")
		}
	}
	payload := string(approval.Payload)
	if approval.CallID != "call_git_commit" || !strings.Contains(payload, `"operation":"git_commit"`) || !strings.Contains(payload, `"commitMessage":"reviewed commit"`) || !strings.Contains(payload, `"diff":"`) || !strings.Contains(payload, `+reviewed text`) {
		t.Fatalf("Git commit approval payload is missing staged review data: %s", payload)
	}
	if subject := runEngineGitOutput(t, dir, "log", "-1", "--format=%s"); subject != "initial commit" {
		t.Fatalf("commit executed before approval: %q", subject)
	}
	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	waitTurnDoneWithin(t, ms, sid, 15*time.Second)
	if subject := runEngineGitOutput(t, dir, "log", "-1", "--format=%s"); subject != "reviewed commit" {
		t.Fatalf("approved commit was not created: %q", subject)
	}
}

func (e *Engine) sessionApprovalRequiredForTest(ctx context.Context, id string, risk tool.ToolRisk, details map[string]any) (bool, error) {
	policy, err := e.sessionToolPolicy(ctx, id)
	if err != nil {
		return false, err
	}
	return e.toolCallApprovalRequired(ctx, id, policy.mode, risk, details)
}

func TestSessionApprovalModesClassifyCommands(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	project := &store.Project{
		ID:       "proj_command_policy",
		Name:     "command policy",
		RootDirs: []string{t.TempDir()},
	}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	sid := "sess_command_policy"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "mock", Model: "mock", ProjectID: project.ID}); err != nil {
		t.Fatal(err)
	}
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms)
	readRisk := tool.ToolRisk{Class: tool.RiskClassRead, LowRisk: true}
	lowRisk := tool.ToolRisk{Class: tool.RiskClassCommand, LowRisk: true}
	highRisk := tool.ToolRisk{Class: tool.RiskClassCommand}
	projectWrite := tool.ToolRisk{Class: tool.RiskClassWrite, LowRisk: true}
	protectedWrite := tool.ToolRisk{Class: tool.RiskClassWrite}
	computerRead := tool.ToolRisk{Class: tool.RiskClassRead, Scope: "computer"}
	computerWrite := tool.ToolRisk{Class: tool.RiskClassWrite, Scope: "computer"}

	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, readRisk, nil); err != nil || required {
		t.Fatalf("auto should allow read tools: required=%v err=%v", required, err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, lowRisk, nil); err != nil || required {
		t.Fatalf("auto should allow low-risk command: required=%v err=%v", required, err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, projectWrite, nil); err != nil || required {
		t.Fatalf("auto should allow low-risk project write: required=%v err=%v", required, err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, protectedWrite, nil); err != nil || !required {
		t.Fatalf("auto should ask for protected project write: required=%v err=%v", required, err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, highRisk, nil); err != nil || !required {
		t.Fatalf("auto should ask for other commands: required=%v err=%v", required, err)
	}
	ask := store.ApprovalAsk
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{ApprovalMode: &ask}); err != nil {
		t.Fatal(err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, lowRisk, nil); err != nil || !required {
		t.Fatalf("ask should require command approval: required=%v err=%v", required, err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, readRisk, nil); err != nil || required {
		t.Fatalf("ask should allow low-risk reads: required=%v err=%v", required, err)
	}
	for _, risk := range []tool.ToolRisk{
		{Class: tool.RiskClassRead},
		projectWrite,
		protectedWrite,
		{Class: tool.RiskClassDestructive},
		{},
	} {
		if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, risk, nil); err != nil || !required {
			t.Fatalf("ask should still protect %+v: required=%v err=%v", risk, required, err)
		}
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, tool.ToolRisk{Class: tool.RiskClassRead, LowRisk: true, Scope: "computer"}, map[string]any{"appID": "com.example.Notes"}); err != nil || !required {
		t.Fatalf("ask must not bypass Computer Use app consent for a low-risk read: required=%v err=%v", required, err)
	}
	for _, test := range []struct {
		name string
		args string
		ask  bool
	}{
		{tool.CodeSymbols, `{"scope":"project","path":".","query":"Runner"}`, false},
		{tool.CodeDefinition, `{"scope":"project","path":"main.go","line":1,"column":1}`, false},
		{tool.CodeReferences, `{"scope":"project","path":"main.go","line":1,"column":1}`, false},
		{tool.CodeDiagnostics, `{"scope":"project","paths":["main.go"]}`, false},
		{tool.CodeRename, `{"scope":"project","path":"main.go","line":1,"column":1,"new_name":"renamed"}`, true},
		{tool.GitStage, `{"scope":"project","paths":["main.go"]}`, true},
		{tool.GitUnstage, `{"scope":"project","paths":["main.go"]}`, true},
		{tool.GitCommit, `{"scope":"project","message":"test"}`, true},
		{tool.CommandRun, `{"scope":"project","command":"git status --short"}`, true},
		{tool.CommandRun, `{"scope":"project","command":"git diff --cached"}`, true},
		{tool.CommandRun, `{"scope":"project","command":"git log -1"}`, true},
		{tool.CommandRun, `{"scope":"project","command":"go test ./..."}`, true},
	} {
		risk, ok := tool.ClassifyToolCallForProject(test.name, json.RawMessage(test.args), project.RootDirs)
		if !ok {
			t.Fatalf("tool %s was not classified", test.name)
		}
		if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, risk, nil); err != nil || required != test.ask {
			t.Fatalf("ask mode for %s: required=%v err=%v, want %v", test.name, required, err, test.ask)
		}
	}
	full := store.ApprovalFull
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{ApprovalMode: &full}); err != nil {
		t.Fatal(err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, highRisk, nil); err != nil || required {
		t.Fatalf("full should allow command: required=%v err=%v", required, err)
	}
	computerDetails := map[string]any{"appID": "com.example.Calculator"}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, computerWrite, computerDetails); err != nil || !required {
		t.Fatalf("Computer Use writes must require approval in full mode: required=%v err=%v", required, err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, computerRead, computerDetails); err != nil || !required {
		t.Fatalf("Computer Use observations must require approval in full mode: required=%v err=%v", required, err)
	}
	if err := ms.GrantComputerApp(ctx, sid, "com.example.Calculator"); err != nil {
		t.Fatal(err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, computerRead, computerDetails); err != nil || required {
		t.Fatalf("approved Computer Use app should not ask again: required=%v err=%v", required, err)
	}
	if required, err := eng.sessionApprovalRequiredForTest(ctx, sid, computerWrite, map[string]any{"appID": "com.example.Notes"}); err != nil || !required {
		t.Fatalf("a different Computer Use app must require approval: required=%v err=%v", required, err)
	}
}

func TestCommandSandboxModeFollowsSessionApprovalMode(t *testing.T) {
	for _, test := range []struct {
		name string
		mode store.ApprovalMode
		want tool.CommandSandboxMode
	}{
		{name: "no project", want: tool.CommandSandboxEnforce},
		{name: "ask", mode: store.ApprovalAsk, want: tool.CommandSandboxEnforce},
		{name: "auto", mode: store.ApprovalAuto, want: tool.CommandSandboxEnforce},
		{name: "full", mode: store.ApprovalFull, want: tool.CommandSandboxBypass},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := commandSandboxMode(test.mode); got != test.want {
				t.Fatalf("sandbox mode = %q, want %q", got, test.want)
			}
		})
	}
}

func TestLongRunningCommandToolsUseOwnTimeout(t *testing.T) {
	for _, name := range []string{tool.CommandRun, tool.CommandSession} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel, timed := toolContext(context.Background(), name)
			defer cancel()
			if timed {
				t.Fatalf("%s should use its own timeout", name)
			}
			if _, ok := ctx.Deadline(); ok {
				t.Fatalf("%s should not inherit the generic tool deadline", name)
			}
		})
	}

	ctx, cancel, timed := toolContext(context.Background(), tool.FileSlice)
	defer cancel()
	if !timed {
		t.Fatal("ordinary tools should keep the generic tool timeout")
	}
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("ordinary tool context should have a deadline")
	}
}

func TestExecuteAllowedCommandPropagatesProjectSandboxMode(t *testing.T) {
	for _, test := range []struct {
		name string
		mode store.ApprovalMode
		want tool.CommandSandboxMode
	}{
		{name: "auto", mode: store.ApprovalAuto, want: tool.CommandSandboxEnforce},
		{name: "full", mode: store.ApprovalFull, want: tool.CommandSandboxBypass},
	} {
		t.Run(test.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && test.mode == store.ApprovalAuto {
				t.Skip("POSIX Auto sandbox; Windows host approval is tested separately")
			}
			ctx := context.Background()
			ms := storetest.New(t)
			root := t.TempDir()
			project := &store.Project{
				ID:       "proj_sandbox_" + test.name,
				Name:     "sandbox " + test.name,
				RootDirs: []string{root},
			}
			if err := ms.CreateProject(ctx, project); err != nil {
				t.Fatal(err)
			}
			sessionID := "sess_sandbox_" + test.name
			if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: test.mode, ID: sessionID, Provider: "mock", Model: "mock", ProjectID: project.ID}); err != nil {
				t.Fatal(err)
			}
			calls := &recordingToolRunner{
				defs:   tool.BuiltinDefinitions(),
				result: tool.Result{Ok: true, Content: `{"ok":true}`},
			}
			runner := &approvalDetailsRecordingToolRunner{recordingToolRunner: calls}
			eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithTools(runner))
			raw := json.RawMessage(`{"scope":"project","command":"go version"}`)
			result := eng.executeAllowedTool(ctx, sessionID, "turn_sandbox", store.ModeCode, tool.Call{CallID: "call_sandbox", Name: tool.CommandRun, Args: raw})
			if !result.Ok || len(calls.calls) != 1 {
				t.Fatalf("command was not executed once: result=%+v calls=%d", result, len(calls.calls))
			}
			call := calls.calls[0]
			if call.CommandSandbox != test.want {
				t.Fatalf("sandbox mode = %q, want %q", call.CommandSandbox, test.want)
			}
			if len(call.ProjectDirs) != 1 || call.ProjectDirs[0] != root {
				t.Fatalf("project roots were not propagated: %+v", call.ProjectDirs)
			}
		})
	}
}

func TestExecuteAllowedCodeToolUsesSessionScratchWithoutProject(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	homeDir := t.TempDir()
	sessionID := "sess_scratch"
	if err := ms.CreateSession(ctx, &store.Session{
		ID: sessionID, Provider: "mock", Model: "mock", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
	}); err != nil {
		t.Fatal(err)
	}
	calls := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"ok":true}`},
	}
	runner := &approvalDetailsRecordingToolRunner{recordingToolRunner: calls}
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithAttachmentHome(homeDir), WithTools(runner))
	raw := json.RawMessage(`{"scope":"project","path":"."}`)
	result := eng.executeAllowedTool(ctx, sessionID, "turn_scratch", store.ModeCode, tool.Call{CallID: "call_scratch", Name: tool.FileList, Args: raw})
	if !result.Ok || len(calls.calls) != 1 {
		t.Fatalf("scratch tool was not executed once: result=%+v calls=%d", result, len(calls.calls))
	}
	want, err := filepath.EvalSymlinks(home.SessionWorkspacePath(homeDir, sessionID))
	if err != nil {
		t.Fatal(err)
	}
	if got := calls.calls[0].ProjectDirs; len(got) != 1 || got[0] != want {
		t.Fatalf("scratch root = %+v, want %q", got, want)
	}
	if info, err := os.Stat(want); err != nil || !info.IsDir() {
		t.Fatalf("scratch root was not created: info=%v err=%v", info, err)
	}
	sess, err := ms.GetSession(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if sess.ProjectID != "" {
		t.Fatalf("scratch workspace must not create a Project: %+v", sess)
	}
}

func TestCallTrackedToolDoesNotAttributeOpaqueCommandFileChanges(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	if err := os.WriteFile(path, []byte("package old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &recordingToolRunner{
		result: tool.Result{Ok: true},
		callFunc: func(tool.Call) {
			if err := os.WriteFile(path, []byte("package new\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	eng := New(storetest.New(t), event.NewHub(), registry.Static(mock.New()), nil, WithTools(runner))
	result := eng.callTrackedTool(context.Background(), "sess_changes", "turn_changes", store.ModeCode, tool.Call{
		CallID: "call_changes", Name: tool.CommandRun, Args: json.RawMessage(`{"scope":"project","command":"printf changed"}`), ProjectDirs: []string{root},
	})
	if !result.Ok {
		t.Fatalf("result = %+v", result)
	}
	changes, err := eng.turnFiles.Finish("turn_changes")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("changes = %+v", changes)
	}
}

func TestCallTrackedToolAttributesExplicitCommandTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX project sandbox; Windows host approval is tested separately")
	}

	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	if err := os.WriteFile(path, []byte("package old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &recordingToolRunner{
		result: tool.Result{Ok: true},
		callFunc: func(tool.Call) {
			if err := os.WriteFile(path, []byte("package new\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	eng := New(storetest.New(t), event.NewHub(), registry.Static(mock.New()), nil, WithTools(runner))
	result := eng.callTrackedTool(context.Background(), "sess_changes", "turn_changes", store.ModeCode, tool.Call{
		CallID: "call_changes", Name: tool.CommandRun,
		Args: json.RawMessage(`{"scope":"project","command":"printf changed > main.go"}`), ProjectDirs: []string{root},
	})
	if !result.Ok {
		t.Fatalf("result = %+v", result)
	}
	changes, err := eng.turnFiles.Finish("turn_changes")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Path != "main.go" || changes[0].Origin != store.FileChangeOriginCommandObserved {
		t.Fatalf("changes = %+v", changes)
	}
}

func TestFinishFailedTurnPersistsTrackedFileChanges(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	if err := os.WriteFile(path, []byte("package old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ms := storetest.New(t)
	if err := ms.CreateSession(context.Background(), &store.Session{ID: "sess_failed_changes", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(context.Background(), store.BeginTurnInput{
		SessionID: "sess_failed_changes", TurnID: "turn_failed_changes", UserMessageID: "msg_failed_changes",
		ClientMessageID: "client_failed_changes", UserText: "change it",
	}); err != nil {
		t.Fatal(err)
	}
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), nil)
	if err := eng.turnFiles.BeginCall("turn_failed_changes", "call_failed_changes", []string{root}, []string{path}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("package new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := eng.turnFiles.EndCall("turn_failed_changes", "call_failed_changes"); err != nil {
		t.Fatal(err)
	}

	eng.finishTurn("sess_failed_changes", "turn_failed_changes", store.ModeCode, store.TurnFailed, "tool failed", nil)
	turn, err := ms.GetConversationTurn(context.Background(), "sess_failed_changes", "turn_failed_changes")
	if err != nil {
		t.Fatal(err)
	}
	if turn.Status != store.TurnFailed || len(turn.FileChanges) != 1 || turn.FileChanges[0].Path != "main.go" {
		t.Fatalf("turn = %+v", turn)
	}
}

func TestApprovedHostAccessCommandBypassesSandboxForExactInvocation(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	root := t.TempDir()
	project := &store.Project{ID: "proj_brew", RootDirs: []string{root}}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	sessionID := "sess_brew"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock", ActiveMode: store.ModeCode, ProjectID: project.ID}); err != nil {
		t.Fatal(err)
	}
	calls := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"ok":true}`},
	}
	runner := &approvalDetailsRecordingToolRunner{recordingToolRunner: calls}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(runner))
	sub, unsub := hub.Subscribe(sessionID)
	defer unsub()

	done := make(chan tool.Result, 1)
	go func() {
		raw := json.RawMessage(`{"scope":"project","command":"brew install mysql-client","execution":"host","host_access_reason":"install a host package"}`)
		done <- eng.executeAllowedTool(ctx, sessionID, "turn_brew", store.ModeCode, tool.Call{CallID: "call_brew", Name: tool.CommandRun, Args: raw})
	}()

	var approval event.Event
	select {
	case approval = <-sub:
	case <-time.After(time.Second):
		t.Fatal("brew approval request not emitted")
	}
	if approval.Kind != event.ApprovalRequested || approval.ApprovalKind != ApprovalKindToolCall {
		t.Fatalf("unexpected approval event: %+v", approval)
	}
	if !strings.Contains(string(approval.Payload), `"execution":"host"`) || !strings.Contains(string(approval.Payload), `"hostAccessReason":"install a host package"`) || strings.Contains(string(approval.Payload), "sandboxBypass") {
		t.Fatalf("host approval payload is incomplete: %s", approval.Payload)
	}
	if err := eng.ApproveApproval(ctx, sessionID, approval.ApprovalID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if !result.Ok {
			t.Fatalf("approved command failed: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("approved command did not resume")
	}
	if len(calls.calls) != 1 {
		t.Fatalf("approved command calls = %d", len(calls.calls))
	}
	call := calls.calls[0]
	if call.CommandSandbox != tool.CommandSandboxBypass {
		t.Fatalf("approved command sandbox = %q, want bypass", call.CommandSandbox)
	}
	if string(call.Args) != `{"scope":"project","command":"brew install mysql-client","execution":"host","host_access_reason":"install a host package"}` {
		t.Fatalf("approved command invocation changed: %s", call.Args)
	}
}

func TestSandboxCommandReportsHostBoundaryWithoutApproval(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	root := t.TempDir()
	project := &store.Project{ID: "proj_boundary", RootDirs: []string{root}}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	sessionID := "sess_boundary"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock", ActiveMode: store.ModeCode, ProjectID: project.ID}); err != nil {
		t.Fatal(err)
	}
	calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
	runner := &approvalDetailsRecordingToolRunner{recordingToolRunner: calls}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(runner))

	tests := []struct {
		name   string
		raw    json.RawMessage
		reason string
	}{
		{name: "host service", raw: json.RawMessage(`{"scope":"project","command":"brew install mysql-client"}`), reason: "host_access_required"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := eng.executeAllowedTool(ctx, sessionID, "turn_boundary", store.ModeCode, tool.Call{CallID: "call_boundary", Name: tool.CommandRun, Args: test.raw})
			if result.Ok || !strings.Contains(result.Content, test.reason) {
				t.Fatalf("boundary result = %+v, want %q", result, test.reason)
			}
		})
	}
	if len(calls.calls) != 0 {
		t.Fatalf("boundary failures must not execute: %+v", calls.calls)
	}
}

func TestApprovedDestructiveCommandRemainsSandboxed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX project sandbox; Windows host approval is tested separately")
	}

	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	root := t.TempDir()
	project := &store.Project{ID: "proj_rm", RootDirs: []string{root}}
	if err := ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	sessionID := "sess_rm"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock", ActiveMode: store.ModeCode, ProjectID: project.ID}); err != nil {
		t.Fatal(err)
	}
	calls := &recordingToolRunner{
		defs:   tool.BuiltinDefinitions(),
		result: tool.Result{Ok: true, Content: `{"ok":true}`},
	}
	runner := &approvalDetailsRecordingToolRunner{recordingToolRunner: calls}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(runner))
	sub, unsub := hub.Subscribe(sessionID)
	defer unsub()

	done := make(chan tool.Result, 1)
	go func() {
		raw := json.RawMessage(`{"scope":"project","command":"rm -rf build"}`)
		done <- eng.executeAllowedTool(ctx, sessionID, "turn_rm", store.ModeCode, tool.Call{CallID: "call_rm", Name: tool.CommandRun, Args: raw})
	}()

	var approval event.Event
	select {
	case approval = <-sub:
	case <-time.After(time.Second):
		t.Fatal("destructive command approval request not emitted")
	}
	if !strings.Contains(string(approval.Payload), `"execution":"sandbox"`) || strings.Contains(string(approval.Payload), "sandboxBypass") {
		t.Fatalf("approval payload must describe sandboxed execution: %s", approval.Payload)
	}
	if err := eng.ApproveApproval(ctx, sessionID, approval.ApprovalID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if !result.Ok {
			t.Fatalf("approved command failed: %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("approved command did not resume")
	}
	if len(calls.calls) != 1 || calls.calls[0].CommandSandbox != tool.CommandSandboxEnforce {
		t.Fatalf("destructive project command escaped sandbox: %+v", calls.calls)
	}
}

func TestRefineToolRiskKeepsPatchDeletionProtected(t *testing.T) {
	call := &tool.Call{Name: tool.FilePatch}
	risk := tool.ToolRisk{Class: tool.RiskClassWrite, LowRisk: true}
	regular := refineToolRisk(call, store.ApprovalAuto, risk, map[string]any{"destructive": false})
	if regular.Class != tool.RiskClassWrite || !regular.LowRisk {
		t.Fatalf("regular patch should remain low-risk: %+v", regular)
	}
	destructive := refineToolRisk(call, store.ApprovalAuto, risk, map[string]any{"destructive": true})
	if destructive.Class != tool.RiskClassDestructive || destructive.LowRisk {
		t.Fatalf("patch deletion should require approval: %+v", destructive)
	}
	studioItemDeletion := refineToolRisk(call, store.ApprovalAuto, tool.ToolRisk{Scope: "widget", Class: tool.RiskClassWrite, LowRisk: true}, map[string]any{"destructive": true})
	if studioItemDeletion.Class != tool.RiskClassDestructive || studioItemDeletion.LowRisk || studioItemDeletion.Summary != "Delete one widget draft source file." {
		t.Fatalf("widget deletion should be described and protected: %+v", studioItemDeletion)
	}
}

func TestCompletedOutputPersistsBeforeTurnFinish(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	client := &capabilityAfterTextClient{}
	runner := &recordingToolRunner{defs: tool.BuiltinDefinitions()}
	eng := New(ms, hub, mapResolver{"cap": client}, ms, WithTools(runner))
	ctx := context.Background()
	sid := "sess_incremental_output"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "cap", Provider: "cap", Model: "cap-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "cap", Protocol: "openai-compatible",
		Models: []store.ProviderModel{{
			ID:           "cap-model",
			Capabilities: &store.ModelCaps{Tools: true},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	sub, unsub := hub.Subscribe(sid)
	defer unsub()

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "查最新赛况"}); err != nil {
		t.Fatal(err)
	}
	var approval event.Event
	deadline := time.After(time.Second)
	for approval.Kind != event.ApprovalRequested {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approval = ev
			}
		case <-deadline:
			t.Fatal("approval request not emitted")
		}
	}
	if _, err := ms.RunningTurn(ctx, sid); err != nil {
		t.Fatalf("turn should still be running: %v", err)
	}
	msgs, err := ms.ListMessages(ctx, sid, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) < 3 {
		t.Fatalf("completed output should be persisted while turn runs: %+v", msgs)
	}
	if msgs[1].Role != store.RoleAssistant || msgs[1].Kind != store.MessageKindText || msgs[1].Text != "需要查询最新信息。" {
		t.Fatalf("assistant text not persisted: %+v", msgs)
	}
	if msgs[2].Role != store.RoleAssistant || msgs[2].Kind != store.MessageKindToolUse || msgs[2].Parts[0].Name != tool.RequestCapability {
		t.Fatalf("tool use not persisted: %+v", msgs)
	}

	if err := eng.ApproveApproval(ctx, sid, approval.ApprovalID, ApprovalScopeTurn, []string{t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
}

func TestSubmitIdempotent(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithScript([]string{"ok"}), mock.WithDelay(time.Millisecond))
	first, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	again, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Duplicate || again.TurnID != first.TurnID {
		t.Fatalf("duplicate submit must return original turn: %+v vs %+v", again, first)
	}
	msgs, _ := ms.ListMessages(context.Background(), sid, 0)
	if len(msgs) != 2 {
		t.Fatalf("duplicate submit must not append messages, got %d", len(msgs))
	}
}

func TestSubmitQueuesWhileRunning(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithDelay(20*time.Millisecond))
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "slow"}); err != nil {
		t.Fatal(err)
	}
	queued, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c2", Text: "again"})
	if err != nil {
		t.Fatalf("running submit should queue, got %v", err)
	}
	if !queued.Queued || queued.ClientMessageID != "c2" || queued.Status != string(store.QueuedInputQueued) {
		t.Fatalf("unexpected queued result: %+v", queued)
	}
	inputs, err := ms.ListQueuedInputs(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 1 || inputs[0].ClientMessageID != "c2" || inputs[0].Status != store.QueuedInputQueued {
		t.Fatalf("queued input not persisted: %+v", inputs)
	}

	// streaming 中列表项必须带 running 派生态(rail 运行态指示的数据源)
	list, err := ms.ListSessions(context.Background())
	if err != nil || len(list) != 1 || !list[0].Running {
		t.Fatalf("session must report running while streaming: %+v err=%v", list, err)
	}

	eng.Wait()

	list, _ = ms.ListSessions(context.Background())
	if list[0].Running {
		t.Fatal("running must clear after queued turns drain")
	}
	inputs, err = ms.ListQueuedInputs(context.Background(), sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 0 {
		t.Fatalf("queued input should be promoted after first turn: %+v", inputs)
	}
	msgs, _ := ms.ListMessages(context.Background(), sid, 0)
	if len(msgs) != 4 || msgs[0].ClientMessageID != "c1" || msgs[2].ClientMessageID != "c2" {
		t.Fatalf("queued turn should run after first turn, got messages: %+v", msgs)
	}
}

func TestSteerQueuedInputKeepsMessageInRunningTurn(t *testing.T) {
	eng, ms, hub, sid := newTestEngine(t, mock.WithScript([]string{"slow"}), mock.WithDelay(2*time.Second))
	live, unsubscribe := hub.Subscribe(sid)
	defer unsubscribe()
	ctx := context.Background()
	first, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c2", Text: "guide"})
	if err != nil || !queued.Queued {
		t.Fatalf("second input should queue: %+v err=%v", queued, err)
	}
	steered, err := eng.SteerQueuedInput(ctx, sid, first.TurnID, "c2")
	if err != nil {
		t.Fatal(err)
	}
	if steered.TurnID != first.TurnID || steered.UserMessageID == "" {
		t.Fatalf("unexpected steer result: %+v", steered)
	}
	inputs, err := ms.ListQueuedInputs(ctx, sid)
	if err != nil || len(inputs) != 0 {
		t.Fatalf("steered input should leave queue: %+v err=%v", inputs, err)
	}
	turn, err := ms.GetConversationTurn(ctx, sid, first.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if len(turn.Messages) != 2 || turn.Messages[0].ClientMessageID != "c1" || turn.Messages[1].ClientMessageID != "c2" {
		t.Fatalf("guide should belong to original turn: %+v", turn.Messages)
	}
	if err := eng.Cancel(sid); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	var persistent []event.Event
	for {
		select {
		case ev := <-live:
			if ev.Seq > 0 {
				persistent = append(persistent, ev)
			}
		default:
			for i := 1; i < len(persistent); i++ {
				if persistent[i].Seq <= persistent[i-1].Seq {
					t.Fatalf("live lifecycle events must stay monotonic: %+v", persistent)
				}
			}
			var updatedIndex, steeredIndex = -1, -1
			for i, ev := range persistent {
				if ev.Kind == event.InputUpdated && ev.ClientMessageID == "c2" {
					updatedIndex = i
				}
				if ev.Kind == event.InputSteered && ev.ClientMessageID == "c2" {
					steeredIndex = i
				}
			}
			if updatedIndex < 0 || steeredIndex <= updatedIndex {
				t.Fatalf("queued update must publish before applied steer: %+v", persistent)
			}
			return
		}
	}
}

func TestQueuedEditingBlocksDrain(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithDelay(20*time.Millisecond))
	ctx := context.Background()
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c2", Text: "draft"}); err != nil || !res.Queued {
		t.Fatalf("second submit should queue: %+v err=%v", res, err)
	}
	editing := store.QueuedInputEditing
	if _, err := ms.UpdateQueuedInput(ctx, store.UpdateQueuedInputInput{
		SessionID:       sid,
		ClientMessageID: "c2",
		Status:          &editing,
	}); err != nil {
		t.Fatal(err)
	}
	if res, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c3", Text: "third"}); err != nil || !res.Queued {
		t.Fatalf("later submit should queue behind editing input: %+v err=%v", res, err)
	}
	eng.Wait()

	if _, ok := turnByClientID(t, ms, sid, "c2"); ok {
		t.Fatal("editing queued input must not be promoted")
	}
	if _, ok := turnByClientID(t, ms, sid, "c3"); ok {
		t.Fatal("later queued input must not skip an editing head")
	}
	inputs, err := ms.ListQueuedInputs(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 2 || inputs[0].Status != store.QueuedInputEditing || inputs[1].Status != store.QueuedInputQueued {
		t.Fatalf("queue should remain blocked by editing input: %+v", inputs)
	}

	queued := store.QueuedInputQueued
	text := "edited draft"
	if _, err := ms.UpdateQueuedInput(ctx, store.UpdateQueuedInputInput{
		SessionID:       sid,
		ClientMessageID: "c2",
		Text:            &text,
		Status:          &queued,
	}); err != nil {
		t.Fatal(err)
	}
	eng.TryDrainQueued(sid)
	eng.Wait()

	turn, ok := turnByClientID(t, ms, sid, "c2")
	if !ok {
		t.Fatal("queued input should be promoted once editing ends")
	}
	if len(turn.Messages) == 0 || turn.Messages[0].Text != text {
		t.Fatalf("promoted turn should use edited text: %+v", turn.Messages)
	}
	if _, ok := turnByClientID(t, ms, sid, "c3"); !ok {
		t.Fatal("later queued input should drain after edited head")
	}
}

func TestCancelKeepsPartial(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t,
		mock.WithScript([]string{"part", "ial", " never", " ends"}),
		mock.WithDelay(30*time.Millisecond))
	submit, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "go"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond) // 让前几个 delta 流出
	if _, err := eng.Steer(context.Background(), SteerInput{
		SessionID:       sid,
		TurnID:          submit.TurnID,
		ClientMessageID: "c_steer_cancel",
		Text:            "change before cancel",
		Parts:           store.TextPart("change before cancel"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.Cancel(sid); err != nil {
		t.Fatal(err)
	}
	eng.Wait()

	evs, _ := ms.EventsAfter(context.Background(), sid, 0, 0)
	last := evs[len(evs)-1]
	if last.Kind != event.TurnCancelled {
		t.Fatalf("want turn.cancelled, got %+v", last)
	}
	msgs, _ := ms.ListMessages(context.Background(), sid, 0)
	if len(msgs) != 3 || !msgs[1].Interrupted || msgs[1].Text == "" {
		t.Fatalf("partial output must be kept as interrupted message: %+v", msgs)
	}
	if msgs[2].Role != store.RoleUser || msgs[2].Text != "change before cancel" {
		t.Fatalf("accepted steer must remain after partial output: %+v", msgs)
	}
	if last.AssistantMessageID != msgs[1].ID || !last.Interrupted {
		t.Fatalf("cancelled event must reference partial message: %+v", last)
	}

	if err := eng.Cancel(sid); !errors.Is(err, ErrNoRunningTurn) {
		t.Fatalf("cancel without running turn must fail, got %v", err)
	}
}

func TestProviderErrorFailsTurn(t *testing.T) {
	boom := errors.New("boom")
	eng, ms, _, sid := newTestEngine(t,
		mock.WithScript([]string{"a", "b"}),
		mock.WithDelay(time.Millisecond),
		mock.WithError(1, boom))
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "go"}); err != nil {
		t.Fatal(err)
	}
	eng.Wait()

	evs, _ := ms.EventsAfter(context.Background(), sid, 0, 0)
	last := evs[len(evs)-1]
	if last.Kind != event.TurnFailed || last.Error == "" {
		t.Fatalf("want turn.failed with error, got %+v", last)
	}
	msgs, _ := ms.ListMessages(context.Background(), sid, 0)
	if len(msgs) != 2 || !msgs[1].Interrupted {
		t.Fatalf("partial output before failure must be kept: %+v", msgs)
	}
}

func TestPerSessionProviderRouting(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	resolver := mapResolver{
		"alpha": mock.New(mock.WithScript([]string{"from-alpha"}), mock.WithDelay(time.Millisecond)),
		"beta":  mock.New(mock.WithScript([]string{"from-beta"}), mock.WithDelay(time.Millisecond)),
	}
	eng := New(ms, hub, resolver, ms)
	ctx := context.Background()

	sessA := &store.Session{ID: "sa", Provider: "alpha", Model: "mock-model"}
	sessB := &store.Session{ID: "sb", Provider: "beta", Model: "mock-model"}
	if err := ms.CreateSession(ctx, sessA); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, sessB); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alpha", "beta"} {
		if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
			ID:          id,
			DisplayName: id,
			Protocol:    "openai-compatible",
			BaseURL:     "http://127.0.0.1:11434/v1",
			Models:      []store.ProviderModel{{ID: "mock-model"}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: "sa", ClientMessageID: "a1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: "sb", ClientMessageID: "b1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	eng.Wait()

	msgsA, _ := ms.ListMessages(ctx, "sa", 0)
	msgsB, _ := ms.ListMessages(ctx, "sb", 0)
	if !strings.Contains(msgsA[1].Text, "from-alpha") {
		t.Fatalf("session A must use alpha provider: %q", msgsA[1].Text)
	}
	if !strings.Contains(msgsB[1].Text, "from-beta") {
		t.Fatalf("session B must use beta provider: %q", msgsB[1].Text)
	}

	// turns 快照:provider/model 落库
	turnsA, err := ms.RunningTurns(ctx)
	if err != nil || len(turnsA) != 0 {
		t.Fatalf("no running turns expected: %v %v", turnsA, err)
	}
	evsA, _ := ms.EventsAfter(ctx, "sa", 0, 0)
	if len(evsA) != 2 {
		t.Fatalf("want 2 lifecycle events for A, got %d", len(evsA))
	}
	if _, err := ms.GetSession(ctx, "sa"); err != nil {
		t.Fatal(err)
	}
}

func TestTurnSnapshotsProviderAndModel(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	capture := &captureClient{reqCh: make(chan provider.Request, 1)}
	eng := New(ms, hub, mapResolver{"capture": capture}, ms)
	ctx := context.Background()
	sid := "sess_1"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "named", Provider: "capture", Model: "snap-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture", Protocol: "openai-compatible",
		BaseURL: "http://unused",
		Models: []store.ProviderModel{{
			ID:            "snap-model",
			ContextWindow: 100000,
			Capabilities:  &store.ModelCaps{Image: true, Audio: false, Tools: true},
			Limits:        &store.ModelLimits{MaxOutputTokens: 8192},
			ProviderOptions: &store.ProviderOptions{
				OpenAI: map[string]any{"temperature": 0.6},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi", ReasoningEffort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)

	again, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi"})
	if err != nil || !again.Duplicate {
		t.Fatalf("duplicate expected: %+v %v", again, err)
	}
	if again.TurnID != res.TurnID {
		t.Fatal("duplicate must return original turn")
	}
	turn, err := findTurn(ms, sid, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if turn.Provider != "capture" || turn.Model != "snap-model" {
		t.Fatalf("turn snapshot wrong: provider=%q model=%q", turn.Provider, turn.Model)
	}
	var snap provider.ModelConfig
	if err := json.Unmarshal(turn.ModelConfig, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.ContextWindow != 100000 || snap.Capabilities == nil || !snap.Capabilities.Image || snap.Capabilities.Audio || !snap.Capabilities.Tools {
		t.Fatalf("turn config snapshot wrong: %+v", snap)
	}
	if snap.Limits == nil || snap.Limits.MaxOutputTokens != 8192 {
		t.Fatalf("limits snapshot missing: %+v", snap.Limits)
	}
	if v, ok := provider.FloatOption(snap.OpenAIOptions(), "temperature"); !ok || v != 0.6 {
		t.Fatalf("temperature snapshot missing: %+v", snap.OpenAIOptions())
	}
	if v, ok := provider.StringOption(snap.OpenAIOptions(), "reasoning_effort"); !ok || v != "high" {
		t.Fatalf("reasoning effort snapshot missing: %+v", snap.OpenAIOptions())
	}

	select {
	case req := <-capture.reqCh:
		if req.Model != "snap-model" {
			t.Fatalf("request model wrong: %+v", req)
		}
		if req.Config.ContextWindow != snap.ContextWindow {
			t.Fatalf("request config must use resolved snapshot: %+v", req.Config)
		}
		if v, ok := req.Config.MaxOutputTokens(); !ok || v != snap.Limits.MaxOutputTokens {
			t.Fatalf("request output limit differs from snapshot: %+v", req.Config.Limits)
		}
	default:
		t.Fatal("provider request was not captured")
	}
}

func TestSubmitUsesSessionReasoningEffort(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	capture := &captureClient{reqCh: make(chan provider.Request, 1)}
	eng := New(ms, hub, mapResolver{"capture": capture}, ms)
	ctx := context.Background()
	sid := "sess_reasoning"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "reasoning", Provider: "capture", Model: "snap-model"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture",
		Protocol:    "openai-compatible",
		BaseURL:     "http://unused",
		Models: []store.ProviderModel{{
			ID: "snap-model",
			ProviderOptions: &store.ProviderOptions{
				OpenAI: map[string]any{},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	effort := "medium"
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{ReasoningEffort: &effort}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	turn, err := findTurn(ms, sid, "c1")
	if err != nil {
		t.Fatal(err)
	}
	var snap provider.ModelConfig
	if err := json.Unmarshal(turn.ModelConfig, &snap); err != nil {
		t.Fatal(err)
	}
	if v, ok := provider.StringOption(snap.OpenAIOptions(), "reasoning_effort"); !ok || v != "medium" {
		t.Fatalf("session reasoning effort snapshot missing: %+v", snap.OpenAIOptions())
	}

	select {
	case req := <-capture.reqCh:
		if v, ok := provider.StringOption(req.Config.OpenAIOptions(), "reasoning_effort"); !ok || v != "medium" {
			t.Fatalf("session reasoning effort request missing: %+v", req.Config.OpenAIOptions())
		}
	default:
		t.Fatal("provider request was not captured")
	}
}

func TestDeepSeekReasoningEffortPassesStandardOpenAIOption(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	capture := &captureClient{reqCh: make(chan provider.Request, 1)}
	eng := New(ms, hub, mapResolver{"capture": capture}, ms)
	ctx := context.Background()
	sid := "sess_deepseek_reasoning"
	if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "reasoning", Provider: "capture", Model: "deepseek-v4-pro"}); err != nil {
		t.Fatal(err)
	}
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		DisplayName: "capture",
		Brand:       "deepseek",
		Protocol:    "openai-compatible",
		BaseURL:     "http://unused",
		Models: []store.ProviderModel{{
			ID: "deepseek-v4-pro",
			ProviderOptions: &store.ProviderOptions{
				OpenAI: map[string]any{},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	effort := "xhigh"
	if _, err := ms.UpdateSession(ctx, sid, store.SessionUpdate{ReasoningEffort: &effort}); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, ms, sid)
	turn, err := findTurn(ms, sid, "c1")
	if err != nil {
		t.Fatal(err)
	}
	var snap provider.ModelConfig
	if err := json.Unmarshal(turn.ModelConfig, &snap); err != nil {
		t.Fatal(err)
	}
	opts := snap.OpenAIOptions()
	if v, ok := provider.StringOption(opts, "reasoning_effort"); !ok || v != "xhigh" {
		t.Fatalf("deepseek reasoning effort not passed as standard option: %+v", opts)
	}
	if _, ok := opts["thinking"]; ok {
		t.Fatalf("deepseek thinking should not be sent as openai-compatible option: %+v", opts)
	}

	select {
	case req := <-capture.reqCh:
		if v, ok := provider.StringOption(req.Config.OpenAIOptions(), "reasoning_effort"); !ok || v != "xhigh" {
			t.Fatalf("request deepseek reasoning effort not passed as standard option: %+v", req.Config.OpenAIOptions())
		}
	default:
		t.Fatal("provider request was not captured")
	}
}

func TestReasoningEffortUsesProtocolStandardValues(t *testing.T) {
	tests := []struct {
		name     string
		protocol string
		effort   string
		assert   func(*testing.T, provider.ModelConfig)
	}{
		{
			name:     "openai max",
			protocol: "openai-compatible",
			effort:   "max",
			assert: func(t *testing.T, cfg provider.ModelConfig) {
				if got, _ := provider.StringOption(cfg.OpenAIOptions(), "reasoning_effort"); got != "max" {
					t.Fatalf("OpenAI reasoning effort = %q", got)
				}
			},
		},
		{
			name:     "anthropic xhigh",
			protocol: "anthropic",
			effort:   "xhigh",
			assert: func(t *testing.T, cfg provider.ModelConfig) {
				outputConfig, _ := cfg.AnthropicOptions()["output_config"].(map[string]any)
				if got, _ := provider.StringOption(outputConfig, "effort"); got != "xhigh" {
					t.Fatalf("Anthropic reasoning effort = %q", got)
				}
			},
		},
		{
			name:     "google max",
			protocol: "google",
			effort:   "max",
			assert: func(t *testing.T, cfg provider.ModelConfig) {
				thinking, _ := cfg.GoogleOptions()["thinking"].(map[string]any)
				if got, _ := provider.StringOption(thinking, "level"); got != "max" {
					t.Fatalf("Google product effort = %q", got)
				}
			},
		},
		{
			name:     "google xhigh",
			protocol: "google",
			effort:   "xhigh",
			assert: func(t *testing.T, cfg provider.ModelConfig) {
				thinking, _ := cfg.GoogleOptions()["thinking"].(map[string]any)
				if got, _ := provider.StringOption(thinking, "level"); got != "xhigh" {
					t.Fatalf("Google product effort = %q", got)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolved := &resolvedModel{protocol: tt.protocol, config: provider.ModelConfig{}}
			if err := resolved.applyReasoningEffort(tt.effort); err != nil {
				t.Fatal(err)
			}
			tt.assert(t, resolved.config)
		})
	}
}

type captureClient struct {
	reqCh chan provider.Request
}

func (c *captureClient) Name() string { return "capture" }

func (c *captureClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.reqCh <- req
	out := make(chan provider.Chunk, 2)
	out <- provider.Chunk{Delta: "ok"}
	out <- provider.Chunk{Done: true}
	close(out)
	return out, nil
}

type steerClient struct {
	mu           sync.Mutex
	requests     []provider.Request
	firstStarted chan struct{}
	releaseFirst chan struct{}
}

func (c *steerClient) Name() string { return "steer" }

func (c *steerClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	requestIndex := len(c.requests)
	c.mu.Unlock()
	out := make(chan provider.Chunk, 2)
	go func() {
		defer close(out)
		if requestIndex == 1 {
			close(c.firstStarted)
			select {
			case <-c.releaseFirst:
			case <-ctx.Done():
				out <- provider.Chunk{Err: ctx.Err()}
				return
			}
			out <- provider.Chunk{Part: provider.PartText, Delta: "first answer"}
		} else {
			out <- provider.Chunk{Part: provider.PartText, Delta: "final answer"}
		}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}()
	return out, nil
}

func (c *steerClient) Requests() []provider.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]provider.Request(nil), c.requests...)
}

type toolLoopClient struct {
	requests []provider.Request
}

func (c *toolLoopClient) Name() string { return "tool-loop" }

func (c *toolLoopClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Usage: &provider.UsageInfo{InputUncachedTokens: 10_000, OutputContentTokens: 20}}
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_time",
			Name:      tool.TimeGetCurrent,
			ArgsDelta: `{"timezone":"Asia/Singapore"}`,
		}}
		out <- provider.Chunk{
			Continuation: &provider.Continuation{
				Kind: provider.ContinuationGoogle,
				Data: json.RawMessage(`[{"thoughtSignature":"signed-state"}]`),
			},
			Done:   true,
			Finish: provider.FinishToolCalls,
		}
	} else {
		out <- provider.Chunk{Usage: &provider.UsageInfo{InputUncachedTokens: 15_000, OutputContentTokens: 40}}
		out <- provider.Chunk{Part: provider.PartText, Delta: "工具结果已收到"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type stateOnlyToolLoopClient struct {
	requests []provider.Request
}

func (c *stateOnlyToolLoopClient) Name() string { return "state-only-tool-loop" }

func (c *stateOnlyToolLoopClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 3)
	switch len(c.requests) {
	case 1:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_time",
			Name:      tool.TimeGetCurrent,
			ArgsDelta: `{}`,
		}}
		out <- provider.Chunk{
			Continuation: &provider.Continuation{
				Kind: provider.ContinuationGoogle,
				Data: json.RawMessage(`[{"thoughtSignature":"first"}]`),
			},
			Done:   true,
			Finish: provider.FinishToolCalls,
		}
	case 2:
		out <- provider.Chunk{
			Continuation: &provider.Continuation{
				Kind: provider.ContinuationGoogle,
				Data: json.RawMessage(`[{"thoughtSignature":"second"}]`),
			},
			Done:   true,
			Finish: provider.FinishStop,
		}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "不客气"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type multiRoundToolClient struct {
	toolOnlyRounds int
	requests       int
}

func (c *multiRoundToolClient) Name() string { return "multi-round-tool" }

func (c *multiRoundToolClient) Stream(_ context.Context, _ provider.Request) (<-chan provider.Chunk, error) {
	c.requests++
	out := make(chan provider.Chunk, 3)
	switch c.requests {
	case 1:
		out <- provider.Chunk{Part: provider.PartThought, Delta: "我看一下。"}
	case 2:
		out <- provider.Chunk{Part: provider.PartText, Delta: "继续检查。"}
	}
	if c.requests <= c.toolOnlyRounds+2 {
		out <- timeToolCallChunk(fmt.Sprintf("call_%d", c.requests))
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "完成"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

func timeToolCallChunk(callID string) provider.Chunk {
	return provider.Chunk{Tool: &provider.ToolCallChunk{
		Index:     0,
		CallID:    callID,
		Name:      tool.TimeGetCurrent,
		ArgsDelta: `{}`,
	}}
}

type browserToolLoopClient struct {
	requests []provider.Request
}

type pluginLoadClient struct {
	requests     []provider.Request
	forceBrowser bool
}

func (c *pluginLoadClient) Name() string { return "app-load" }

func (c *pluginLoadClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 3)
	if c.forceBrowser {
		c.forceBrowser = false
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index: 0, CallID: "call_browser_disabled", Name: tool.BrowserOpen, ArgsDelta: `{"url":"https://example.com"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
		close(out)
		return out, nil
	}
	switch len(c.requests) {
	case 1:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index: 0, CallID: "call_browser_load", Name: tool.PluginLoad, ArgsDelta: `{"plugin_id":"browser"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	case 2:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index: 0, CallID: "call_browser_open", Name: tool.BrowserOpen, ArgsDelta: `{"url":"https://example.com"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "完成"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type mutablePluginSource struct {
	mu              sync.RWMutex
	defs            []*plugin.Definition
	endpointPlugins map[string]string
}

type runtimePluginSnapshotClient struct {
	plugins  *mutablePluginSource
	requests []provider.Request
}

func (c *runtimePluginSnapshotClient) Name() string { return "runtime-app-snapshot" }

func (c *runtimePluginSnapshotClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 3)
	switch len(c.requests) {
	case 1:
		out <- pluginLoadChunk("call_canvas_load", "widget-authoring")
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	case 2:
		// The plugin registry may disappear while the provider is deciding which of
		// the tools it was offered to call. Execution must use that offered set.
		c.plugins.mu.Lock()
		c.plugins.defs = nil
		c.plugins.mu.Unlock()
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index: 0, CallID: "call_canvas_table", Name: "canvas_table", ArgsDelta: `{}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "完成"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

func (s *mutablePluginSource) ListDefinitions(context.Context) ([]*plugin.Definition, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*plugin.Definition, 0, len(s.defs))
	for _, definition := range s.defs {
		out = append(out, plugin.CloneDefinition(definition))
	}
	return out, nil
}

func (s *mutablePluginSource) ReadSkill(_ context.Context, pluginID, skillID string) (*plugin.SkillDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if detail, ok := plugin.ReadBuiltinSkill(pluginID, skillID); ok {
		return detail, nil
	}
	for _, definition := range s.defs {
		if definition == nil || definition.ID != pluginID {
			continue
		}
		if !definition.Enabled {
			return nil, plugin.ErrDisabled
		}
		for _, skill := range definition.Skills {
			if skillID == skill.ID || skillID == skill.Name || skillID == skill.Path {
				return &plugin.SkillDetail{ID: skill.ID, Name: skill.Name, Description: skill.Description, Path: skill.Path, Content: "# " + definition.Name}, nil
			}
		}
	}
	return nil, plugin.ErrNotFound
}

func (s *mutablePluginSource) ResolveEndpoint(_ context.Context, _ string, endpointName, _ string) (*plugin.EndpointBinding, error) {
	pluginID := s.endpointPlugins[endpointName]
	if pluginID == "" {
		return nil, &plugin.EndpointResolveError{Reason: "endpoint_not_found", Endpoint: endpointName}
	}
	return &plugin.EndpointBinding{PluginID: pluginID, EndpointName: endpointName}, nil
}

type crossPluginAPIClient struct {
	requests []provider.Request
}

func (c *crossPluginAPIClient) Name() string { return "cross-app-api" }

func (c *crossPluginAPIClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 3)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index: 0, CallID: "call_jira_rest", Name: tool.RESTRequest, ArgsDelta: `{"endpoint":"jira_rest","path":"/issues"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "未执行"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

func (c *browserToolLoopClient) Name() string { return "browser-tool-loop" }

func (c *browserToolLoopClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	switch len(c.requests) {
	case 1:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index: 0, CallID: "call_browser_load", Name: tool.PluginLoad, ArgsDelta: `{"plugin_id":"browser"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	case 2:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_browser",
			Name:      tool.BrowserObserve,
			ArgsDelta: `{"tabID":"tab_1","maxTextChars":120,"maxElements":2}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "浏览器结果已收到"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

func pluginLoadChunk(callID, pluginID string) provider.Chunk {
	args, _ := json.Marshal(map[string]any{"plugin_id": pluginID})
	return provider.Chunk{Tool: &provider.ToolCallChunk{
		Index: 0, CallID: callID, Name: tool.PluginLoad, ArgsDelta: string(args),
	}}
}

type engineTestBrowser struct {
	observedSession string
	observedTab     string
	observedOptions browser.ObserveOptions
}

func (b *engineTestBrowser) ProcessMode(context.Context, string) string {
	return "headless"
}

func (b *engineTestBrowser) CreateTab(_ context.Context, sessionID string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: "tab_1", SessionID: sessionID}, nil
}

func (b *engineTestBrowser) OpenNewTab(_ context.Context, sessionID, rawURL string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: "tab_1", SessionID: sessionID, URL: rawURL}, nil
}

func (b *engineTestBrowser) ListTabs(context.Context, string) ([]browser.TabSnapshot, error) {
	return nil, nil
}

func (b *engineTestBrowser) GetTab(_ context.Context, sessionID, tabID string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID}, nil
}

func (b *engineTestBrowser) ReleaseTab(context.Context, string, string) error {
	return nil
}

func (b *engineTestBrowser) DiscardOpen(context.Context, string, browser.TabSnapshot) error {
	return nil
}

func (b *engineTestBrowser) CloseSessionBrowser(context.Context, string) error {
	return nil
}

func (b *engineTestBrowser) ReleaseSession(context.Context, string) error {
	return nil
}

func (b *engineTestBrowser) Open(_ context.Context, sessionID, tabID, rawURL string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID, URL: rawURL}, nil
}

func (b *engineTestBrowser) Recover(_ context.Context, sessionID string, hint browser.RecoverHint) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: hint.TabID, SessionID: sessionID, URL: hint.URL, Title: hint.Title, Mode: hint.Mode}, nil
}

func (b *engineTestBrowser) Back(_ context.Context, sessionID, tabID string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID}, nil
}

func (b *engineTestBrowser) Forward(_ context.Context, sessionID, tabID string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID}, nil
}

func (b *engineTestBrowser) Reload(_ context.Context, sessionID, tabID string) (browser.TabSnapshot, error) {
	return browser.TabSnapshot{ID: tabID, SessionID: sessionID}, nil
}

func (b *engineTestBrowser) Observe(_ context.Context, sessionID, tabID string, opts browser.ObserveOptions) (browser.ObserveResult, error) {
	b.observedSession = sessionID
	b.observedTab = tabID
	b.observedOptions = opts
	tab := browser.TabSnapshot{ID: tabID, SessionID: sessionID, URL: "https://example.com", Title: "Example Domain"}
	index := 0
	return browser.ObserveResult{
		Tab:           tab,
		Title:         "Example Domain",
		URL:           "https://example.com",
		ReadyState:    "complete",
		Text:          "Example Domain",
		TextChars:     len("Example Domain"),
		Elements:      []browser.ObservedElement{{Index: index, Tag: "button", Text: "Edit", Ref: "pudding-ref:people:1"}},
		ControlTree:   []browser.ControlTreeNode{{Role: "row", Name: "E-2047"}, {Depth: 1, ElementIndex: &index}},
		TotalElements: 1,
	}, nil
}

func (b *engineTestBrowser) Screenshot(context.Context, string, string, browser.ScreenshotOptions) (browser.ScreenshotResult, error) {
	return browser.ScreenshotResult{}, nil
}

func (b *engineTestBrowser) Click(context.Context, string, string, browser.ClickInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func (b *engineTestBrowser) Type(context.Context, string, string, browser.TypeInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func (b *engineTestBrowser) Scroll(context.Context, string, string, browser.ScrollInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func (b *engineTestBrowser) Close() error { return nil }

type mediaReadImageClient struct {
	requests []provider.Request
}

func (c *mediaReadImageClient) Name() string { return "media-read-image" }

func (c *mediaReadImageClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_image",
			Name:      tool.MediaRead,
			ArgsDelta: `{"source":"file","scope":"temp","path":"image.png"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "已收到图片"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type displayAttachmentToolClient struct {
	requests []provider.Request
}

func (c *displayAttachmentToolClient) Name() string { return "display-attachment-tool" }

func (c *displayAttachmentToolClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_photo",
			Name:      tool.CameraCapture,
			ArgsDelta: `{}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "照片已拍好"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type unauthorizedFileClient struct {
	requests []provider.Request
}

func (c *unauthorizedFileClient) Name() string { return "unauthorized-file" }

func (c *unauthorizedFileClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_file",
			Name:      tool.FileSlice,
			ArgsDelta: `{"scope":"project","path":"/tmp/demo.txt"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "已被能力边界拦截"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type unknownToolClient struct {
	requests []provider.Request
}

func (c *unknownToolClient) Name() string { return "unknown-tool" }

func (c *unknownToolClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_unknown",
			Name:      "builtin_search_webpage_search",
			ArgsDelta: `{"query":"pudding"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "工具不存在"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type capabilityClient struct {
	requests []provider.Request
}

func (c *capabilityClient) Name() string { return "capability" }

func (c *capabilityClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_cap",
			Name:      tool.RequestCapability,
			ArgsDelta: `{"targetMode":"code","reason":"需要读取本地文件","risk":"local file access"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "已完成"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type capabilityAfterTextClient struct {
	requests []provider.Request
}

func (c *capabilityAfterTextClient) Name() string { return "capability-after-text" }

func (c *capabilityAfterTextClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 8)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Part: provider.PartText, Delta: "需要查询最新信息。"}
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_cap",
			Name:      tool.RequestCapability,
			ArgsDelta: `{"targetMode":"code","reason":"需要读取本地文件"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "已完成"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type projectCapabilityClient struct {
	requests []provider.Request
}

func (c *projectCapabilityClient) Name() string { return "project-capability" }

func (c *projectCapabilityClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	if len(c.requests) == 1 {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_project_cap",
			Name:      tool.RequestCapability,
			ArgsDelta: `{"targetMode":"code","reason":"需要在项目中创建文件并运行本地命令","needsProjectDir":true,"suggestedDirName":"gomoku"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		out <- provider.Chunk{Part: provider.PartText, Delta: "已准备好项目"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type projectDirGrantClient struct {
	dir      string
	requests []provider.Request
}

func (c *projectDirGrantClient) Name() string { return "project-dir-grant" }

func (c *projectDirGrantClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	switch len(c.requests) {
	case 1:
		args, _ := json.Marshal(map[string]any{
			"targetMode":  "code",
			"reason":      "需要读取用户附带的本地目录",
			"projectDirs": []string{c.dir},
		})
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_project_dir",
			Name:      tool.RequestCapability,
			ArgsDelta: string(args),
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	case 2:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_file_list",
			Name:      tool.FileList,
			ArgsDelta: `{"scope":"project","path":"."}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "完成"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type fileWriteApprovalClient struct {
	requests []provider.Request
}

type patchApprovalClient struct {
	requests []provider.Request
	diff     string
}

type gitCommitApprovalClient struct {
	requests []provider.Request
}

func (c *gitCommitApprovalClient) Name() string { return "git-commit-approval" }

func (c *gitCommitApprovalClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	switch len(c.requests) {
	case 1:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index: 0, CallID: "call_git_commit", Name: tool.GitCommit,
			ArgsDelta: `{"scope":"project","message":"reviewed commit"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "提交完成"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

func runEngineGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
}

func runEngineGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(output))
}

func (c *patchApprovalClient) Name() string { return "patch-approval" }

func (c *patchApprovalClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	switch len(c.requests) {
	case 1:
		args, _ := json.Marshal(map[string]any{
			"scope": "project",
			"files": []map[string]any{{"path": "notes.txt", "action": "replace", "content": "new text\n", "expected_hash": fmt.Sprintf("%x", sha256.Sum256([]byte("old text\n")))}},
		})
		if c.diff != "" {
			args, _ = json.Marshal(map[string]any{"scope": "project", "diff": c.diff})
		}
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{Index: 0, CallID: "call_file_patch", Name: tool.FilePatch, ArgsDelta: string(args)}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "补丁已应用"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

func (c *fileWriteApprovalClient) Name() string { return "file-write-approval" }

func (c *fileWriteApprovalClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.requests = append(c.requests, req)
	out := make(chan provider.Chunk, 4)
	switch len(c.requests) {
	case 1:
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{
			Index:     0,
			CallID:    "call_file_write",
			Name:      tool.FileWrite,
			ArgsDelta: `{"scope":"project","path":"notes.txt","content":"created by tool"}`,
		}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	default:
		out <- provider.Chunk{Part: provider.PartText, Delta: "文件已写入"}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

type recordingToolRunner struct {
	callMu              sync.Mutex
	definitionMu        sync.Mutex
	defs                []provider.ToolDef
	result              tool.Result
	progress            []tool.Progress
	calls               []tool.Call
	closedSessions      []string
	closeCount          int
	definitionPluginIDs [][]string
	callFunc            func(tool.Call)
}

type approvalDetailsRecordingToolRunner struct {
	*recordingToolRunner
}

func (r *approvalDetailsRecordingToolRunner) ApprovalDetails(_ context.Context, call tool.Call) (map[string]any, error) {
	if call.Name != tool.CommandRun {
		return map[string]any{}, nil
	}
	var args struct {
		Command          string `json:"command"`
		Execution        string `json:"execution"`
		HostAccessReason string `json:"host_access_reason"`
		Background       bool   `json:"background"`
	}
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return nil, err
	}
	if args.Execution == "" {
		args.Execution = "sandbox"
	}
	result := map[string]any{"command": args.Command, "execution": args.Execution}
	if args.HostAccessReason != "" {
		result["hostAccessReason"] = args.HostAccessReason
	}
	if args.Background {
		result["background"] = true
	}
	return result, nil
}

func (r *recordingToolRunner) CloseSession(sessionID string) {
	r.closedSessions = append(r.closedSessions, sessionID)
}

func (r *recordingToolRunner) Close() error {
	r.closeCount++
	return nil
}

func (r *recordingToolRunner) Definitions(context.Context, string) ([]provider.ToolDef, error) {
	return r.defs, nil
}

func (r *recordingToolRunner) DefinitionsForPlugins(_ context.Context, _ string, pluginIDs []string) ([]provider.ToolDef, error) {
	r.definitionMu.Lock()
	defer r.definitionMu.Unlock()
	r.definitionPluginIDs = append(r.definitionPluginIDs, append([]string(nil), pluginIDs...))
	return r.defs, nil
}

func (r *recordingToolRunner) lastDefinitionPluginIDs() []string {
	r.definitionMu.Lock()
	defer r.definitionMu.Unlock()
	if len(r.definitionPluginIDs) == 0 {
		return nil
	}
	return append([]string(nil), r.definitionPluginIDs[len(r.definitionPluginIDs)-1]...)
}

func (r *recordingToolRunner) Call(ctx context.Context, call tool.Call) tool.Result {
	r.callMu.Lock()
	r.calls = append(r.calls, call)
	r.callMu.Unlock()
	if r.callFunc != nil {
		r.callFunc(call)
	}
	for _, progress := range r.progress {
		tool.EmitProgress(ctx, progress)
	}
	result := r.result
	result.CallID = call.CallID
	result.Name = call.Name
	return result
}

func hasProviderPart(parts []provider.Part, typ provider.PartType) bool {
	for _, part := range parts {
		if part.Type == typ {
			return true
		}
	}
	return false
}

func hasToolDef(defs []provider.ToolDef, name string) bool {
	for _, def := range defs {
		if def.Name == name {
			return true
		}
	}
	return false
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func canonicalMessageLabels(messages []*store.Message) []string {
	out := make([]string, 0, len(messages))
	for _, message := range messages {
		out = append(out, string(message.Role)+":"+message.Text)
	}
	return out
}

func messageLabelsByID(messages []*store.Message, ids []string) []string {
	byID := make(map[string]*store.Message, len(messages))
	for _, msg := range messages {
		byID[msg.ID] = msg
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		msg := byID[id]
		if msg == nil {
			out = append(out, "<missing>:"+id)
			continue
		}
		out = append(out, string(msg.Role)+":"+msg.Text)
	}
	return out
}

func appendEngineTestTurn(t *testing.T, ms store.Store, sessionID, suffix, userText, assistantText string) {
	t.Helper()
	turnID := "turn_" + suffix
	if _, err := ms.BeginTurn(context.Background(), store.BeginTurnInput{
		SessionID:       sessionID,
		TurnID:          turnID,
		UserMessageID:   "msg_" + suffix,
		ClientMessageID: "client_" + suffix,
		UserText:        userText,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(context.Background(), store.FinishTurnInput{
		TurnID:         turnID,
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart(assistantText),
	}); err != nil {
		t.Fatal(err)
	}
}

func appendEngineTestSystemTurn(t *testing.T, ms store.Store, sessionID, suffix, systemText, assistantText string) {
	t.Helper()
	turnID := "turn_" + suffix
	if _, err := ms.BeginSystemTurn(context.Background(), store.BeginSystemTurnInput{
		SessionID:       sessionID,
		TurnID:          turnID,
		SystemMessageID: "msg_" + suffix,
		ClientMessageID: "client_" + suffix,
		Text:            systemText,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(context.Background(), store.FinishTurnInput{
		TurnID:         turnID,
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart(assistantText),
	}); err != nil {
		t.Fatal(err)
	}
}

func findTurn(ms store.Store, sessionID, clientMessageID string) (*store.Turn, error) {
	res, err := ms.BeginTurn(context.Background(), store.BeginTurnInput{
		SessionID: sessionID, TurnID: "probe", UserMessageID: "probe",
		ClientMessageID: clientMessageID, UserText: "probe",
	})
	if err != nil {
		return nil, err
	}
	return res.Turn, nil
}

func turnByClientID(t *testing.T, ms store.Store, sessionID, clientMessageID string) (*store.ConversationTurn, bool) {
	t.Helper()
	page, err := ms.ListTurnsPage(context.Background(), sessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range page.Turns {
		if turn.ClientMessageID == clientMessageID {
			return turn, true
		}
	}
	return nil, false
}

func TestRecoverFinalizesResidualRunningTurns(t *testing.T) {
	eng, ms, _, sid := newTestEngine(t, mock.WithDelay(time.Millisecond))
	// 直接在 store 造一个 running turn,模拟 daemon 在 turn 进行中被 kill
	if _, err := ms.BeginTurn(context.Background(), store.BeginTurnInput{
		SessionID: sid, TurnID: "turn_stale", UserMessageID: "msg_stale",
		ClientMessageID: "stale1", UserText: "killed mid-turn",
	}); err != nil {
		t.Fatal(err)
	}

	if err := eng.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}

	if _, err := ms.RunningTurn(context.Background(), sid); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("running turn must be finalized, got %v", err)
	}
	evs, _ := ms.EventsAfter(context.Background(), sid, 0, 0)
	last := evs[len(evs)-1]
	if last.Kind != event.TurnFailed || last.TurnID != "turn_stale" || last.Error == "" {
		t.Fatalf("want turn.failed for stale turn, got %+v", last)
	}
	// 恢复后 session 必须立即可用
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sid, ClientMessageID: "c-new", Text: "hi"}); err != nil {
		t.Fatalf("submit after recover must work: %v", err)
	}
	eng.Wait()
}

func TestSessionsAreIsolated(t *testing.T) {
	eng, ms, _, sidA := newTestEngine(t, mock.WithDelay(40*time.Millisecond))
	sessB := &store.Session{ID: "sess_2", Provider: "mock", Model: "mock-model"}
	if err := ms.CreateSession(context.Background(), sessB); err != nil {
		t.Fatal(err)
	}
	// A streaming 时 B 可以 submit(验收第 12 节)
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sidA, ClientMessageID: "a1", Text: "slow A"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Submit(context.Background(), SubmitInput{SessionID: sessB.ID, ClientMessageID: "b1", Text: "fast B"}); err != nil {
		t.Fatalf("session B must be able to submit while A streams: %v", err)
	}
	eng.Wait()

	msgsA, _ := ms.ListMessages(context.Background(), sidA, 0)
	msgsB, _ := ms.ListMessages(context.Background(), sessB.ID, 0)
	for _, m := range msgsA {
		if m.SessionID != sidA {
			t.Fatalf("message leaked across sessions: %+v", m)
		}
	}
	for _, m := range msgsB {
		if m.SessionID != sessB.ID {
			t.Fatalf("message leaked across sessions: %+v", m)
		}
	}
	if len(msgsA) != 2 || len(msgsB) != 2 {
		t.Fatalf("want 2+2 messages, got %d+%d", len(msgsA), len(msgsB))
	}
}

func (f *engineTestBrowser) Select(context.Context, string, string, browser.SelectInput) (browser.ActionResult, error) {
	return browser.ActionResult{Action: "select"}, nil
}

func (f *engineTestBrowser) PressKey(context.Context, string, string, browser.KeyInput) (browser.ActionResult, error) {
	return browser.ActionResult{Action: "press-key"}, nil
}

func (f *engineTestBrowser) Wait(context.Context, string, string, browser.WaitInput) (browser.ActionResult, error) {
	return browser.ActionResult{Action: "wait"}, nil
}

func (b *engineTestBrowser) CloseWindow(context.Context, string, string, string) error { return nil }

func (f *engineTestBrowser) Hover(context.Context, string, string, browser.HoverInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func (f *engineTestBrowser) Dialog(context.Context, string, string, browser.DialogInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func (f *engineTestBrowser) Drag(context.Context, string, string, browser.DragInput) (browser.ActionResult, error) {
	return browser.ActionResult{}, nil
}

func TestAudioInputSupportedUsesCachedACPCapabilityForNewSession(t *testing.T) {
	eng, ms, _, _ := newTestEngine(t)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:       "sess_agy_new",
		Provider: acp.Provider,
		Model:    "orchestrator-neon",
	}); err != nil {
		t.Fatal(err)
	}
	configureTestAgy(t, ms)
	eng.setCachedACPCapabilities(acp.Antigravity, true, true)
	custom := saveTestACP(t, ms, filepath.Join(t.TempDir(), "custom"))
	if err := ms.CreateSession(ctx, &store.Session{ID: "sess_custom", Provider: custom, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	adapter, err := eng.agentAdapter(custom)
	if err != nil {
		t.Fatal(err)
	}
	eng.setCachedACPCapabilities(*adapter.acpAgent, true, false)
	supported, err := eng.AudioInputSupported(ctx, "sess_agy_new")
	if err != nil {
		t.Fatal(err)
	}
	if !supported {
		t.Fatal("new agy session should use cached ACP audio capability before first turn")
	}
	if ok, err := eng.AudioInputSupported(ctx, "sess_custom"); err != nil || ok {
		t.Fatalf("custom agent inherited AGY audio: %v, %v", ok, err)
	}
	eng.setCachedACPCapabilities(*adapter.acpAgent, true, true)
	if ok, err := eng.AudioInputSupported(ctx, "sess_custom"); err != nil || !ok {
		t.Fatalf("custom agent lost its own audio capability: %v, %v", ok, err)
	}
	if err := ms.PutLocalAgentState(ctx, &store.LocalAgentState{SessionID: "sess_custom", Provider: custom, AgentSessionID: "native", Audio: false}); err != nil {
		t.Fatal(err)
	}
	if ok, err := eng.AudioInputSupported(ctx, "sess_custom"); err != nil || ok {
		t.Fatalf("catalog overrode the restored session: %v, %v", ok, err)
	}
}

func TestLocalPromptVoiceAndASRAudioHandling(t *testing.T) {
	eng, _, _, sessionID := newTestEngine(t)
	eng.attachmentHome = t.TempDir()
	attSvc := attachment.NewService(eng.attachmentHome)
	voiceAtt, err := attSvc.StoreReader(sessionID, "voice.wav", "audio/wav", strings.NewReader("RIFF-voice"))
	if err != nil {
		t.Fatal(err)
	}
	asrAtt, err := attSvc.StoreReader(sessionID, "asr.wav", "audio/wav", strings.NewReader("RIFF-asr"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Raw voice audio on audio-capable agy: omit duplicate ASR text and send audio inline.
	voiceParts := []store.ContentPart{
		{Type: store.ContentPartText, Text: "hello from voice"},
		{Type: store.ContentPartAttachment, AttachmentKey: voiceAtt.AttachmentKey, Name: voiceAtt.Name, MIME: voiceAtt.MIME, Origin: attachment.OriginVoiceAudio},
	}
	blocks, err := eng.localPrompt(sessionID, voiceParts, &store.LocalAgentState{Audio: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].Type != "audio" || blocks[0].MIMEType != "audio/wav" {
		t.Fatalf("raw voice blocks = %#v, want single audio block without duplicate text", blocks)
	}

	// 2. Transcribe mode with saved ASR audio: skip OriginASRAudio for both agy (Audio=true) and Codex (Audio=false).
	asrParts := []store.ContentPart{
		{Type: store.ContentPartText, Text: "transcribed sentence"},
		{Type: store.ContentPartAttachment, AttachmentKey: asrAtt.AttachmentKey, Name: asrAtt.Name, MIME: asrAtt.MIME, Origin: attachment.OriginASRAudio},
	}
	for _, audioCap := range []bool{true, false} {
		got, err := eng.localPrompt(sessionID, asrParts, &store.LocalAgentState{Audio: audioCap})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Type != "text" || got[0].Text != "transcribed sentence" {
			t.Fatalf("asr blocks (audioCap=%v) = %#v, want only text without OriginASRAudio", audioCap, got)
		}
	}

	// 3. OriginVoiceAudio on non-audio agent: keep transcript text and skip audio attachment instead of emitting export hint.
	fallback, err := eng.localPrompt(sessionID, voiceParts, &store.LocalAgentState{Audio: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback) != 1 || fallback[0].Type != "text" || fallback[0].Text != "hello from voice" {
		t.Fatalf("non-audio voice fallback = %#v, want only text", fallback)
	}
}

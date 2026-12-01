package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

type nextPromptHookRunner struct {
	*tool.BuiltinRunner
	hook func(tool.Call)
}

func (r *nextPromptHookRunner) Call(ctx context.Context, call tool.Call) tool.Result {
	result := r.BuiltinRunner.Call(ctx, call)
	if call.Name == tool.SetNextPrompt {
		r.hook(call)
	}
	return result
}

type nextPromptClient struct {
	mu        sync.Mutex
	requests  []provider.Request
	responses [][]provider.Chunk
}

func (c *nextPromptClient) Name() string { return "next-prompt-test" }
func (c *nextPromptClient) Stream(_ context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	index := len(c.requests)
	c.requests = append(c.requests, req)
	chunks := []provider.Chunk{{Part: provider.PartText, Delta: "完成"}, {Done: true, Finish: provider.FinishStop}}
	if index < len(c.responses) {
		chunks = c.responses[index]
	}
	out := make(chan provider.Chunk, len(chunks))
	for _, chunk := range chunks {
		out <- chunk
	}
	close(out)
	return out, nil
}

func (c *nextPromptClient) snapshot() []provider.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]provider.Request(nil), c.requests...)
}

func TestNextPromptDoesNotRequireAnotherModelRequest(t *testing.T) {
	text := provider.Chunk{Part: provider.PartText, Delta: "任务已完成。"}
	thought := provider.Chunk{Part: provider.PartThought, Delta: "Thinking"}
	stop := provider.Chunk{Done: true, Finish: provider.FinishStop}
	toolStop := provider.Chunk{Done: true, Finish: provider.FinishToolCalls,
		Continuation: &provider.Continuation{Kind: provider.ContinuationGoogle, Data: json.RawMessage(`[{"thoughtSignature":"tip-state"}]`)}}
	call := func(id, name, args string, index int) provider.Chunk {
		return provider.Chunk{Tool: &provider.ToolCallChunk{CallID: id, Name: name, ArgsDelta: args, Index: index}}
	}
	tip := call("tip", tool.SetNextPrompt, `{"text":"帮我补上测试"}`, 0)
	topic := call("topic", tool.SetTurnTopic, `{"title":"表单校验"}`, 1)
	timeCall := call("time", tool.TimeGetCurrent, `{}`, 1)
	for _, tc := range []struct {
		name       string
		responses  [][]provider.Chunk
		calls      int
		tipResult  bool
		topicTitle string
	}{
		{"optional omission", [][]provider.Chunk{{text, stop}}, 1, false, ""},
		{"answer and suggestion", [][]provider.Chunk{{text, tip, toolStop}}, 1, true, ""},
		{"invalid suggestion is not retried", [][]provider.Chunk{{text, call("tip", tool.SetNextPrompt, `{"text":" "}`, 0), toolStop}}, 1, true, ""},
		{"suggestion alone needs an answer", [][]provider.Chunk{{tip, toolStop}}, 2, true, ""},
		{"reasoning is not a final answer", [][]provider.Chunk{{thought, tip, toolStop}}, 2, true, ""},
		{"whitespace is not a final answer", [][]provider.Chunk{{{Part: provider.PartText, Delta: " \n"}, tip, toolStop}}, 2, true, ""},
		{"mixed task tools continue", [][]provider.Chunk{{text, tip, timeCall, toolStop}}, 2, true, ""},
		{"earlier answer cannot terminate a later call", [][]provider.Chunk{{text, timeCall, toolStop}, {tip, toolStop}}, 3, true, ""},
		{"answer and topic", [][]provider.Chunk{{text, topic, toolStop}}, 1, false, "表单校验"},
		{"both metadata tools", [][]provider.Chunk{{text, tip, topic, toolStop}}, 1, true, "表单校验"},
		{"both metadata tools reversed", [][]provider.Chunk{{text, topic, tip, toolStop}}, 1, true, "表单校验"},
		{"topic alone needs an answer", [][]provider.Chunk{{topic, toolStop}}, 2, false, "表单校验"},
		{"topic with task tools continues", [][]provider.Chunk{{text, topic, call("time", tool.TimeGetCurrent, `{}`, 2), toolStop}}, 2, false, "表单校验"},
		{"invalid topic is not retried", [][]provider.Chunk{{text, call("topic", tool.SetTurnTopic, `{"title":" "}`, 1), toolStop}}, 1, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ms := storetest.New(t)
			client := &nextPromptClient{responses: tc.responses}
			runner := tool.NewBuiltinRunner()
			eng := New(ms, event.NewHub(), mapResolver{"capture": client}, ms, WithTools(runner))
			t.Cleanup(func() { eng.Wait(); runner.Close() })
			const sid = "next-prompt"
			if err := ms.CreateSession(ctx, &store.Session{ID: sid, Provider: "capture", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{DisplayName: "capture", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "test", Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
				t.Fatal(err)
			}
			submitted, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "first", Text: "完成任务"})
			if err != nil {
				t.Fatal(err)
			}
			waitTurnDone(t, ms, sid)
			turn, err := ms.GetConversationTurn(ctx, sid, submitted.TurnID)
			if err != nil {
				t.Fatal(err)
			}
			if turn.Status != store.TurnCompleted {
				t.Fatalf("status = %s, error = %s", turn.Status, turn.Error)
			}
			topic, err := ms.GetCurrentTurnTopic(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			if tc.topicTitle == "" {
				if topic != nil {
					t.Fatalf("unexpected topic: %+v", topic)
				}
			} else if topic == nil || topic.Title != tc.topicTitle || topic.TurnID != submitted.TurnID {
				t.Fatalf("topic marker not persisted on current turn: %+v", topic)
			}
			session, err := ms.GetSession(ctx, sid)
			wantTitle := tc.topicTitle
			if wantTitle == "" {
				wantTitle = "完成任务"
			}
			if err != nil || session.Title != wantTitle {
				t.Fatalf("session title = %+v, want %q (%v)", session, wantTitle, err)
			}
			requests := client.snapshot()
			if len(requests) == 0 || !strings.Contains(requests[0].System, tool.FirstTurnTitleInstruction) {
				t.Fatal("first request did not ask for the title")
			}
			if len(requests) != tc.calls {
				t.Fatalf("model requests = %d, want %d", len(requests), tc.calls)
			}
			if !tool.HasDefinition(requests[0].Tools, tool.SetNextPrompt) {
				t.Fatal("suggestion tool missing")
			}
			// Canonical history still contains the paired call/result and native
			// state, so the composer can recover the suggestion after reopening.
			localUses, localResults, localState := 0, 0, false
			for _, message := range turn.Messages {
				localState = localState || message.ProviderState != nil
				for _, part := range message.Parts {
					if part.Name == tool.SetNextPrompt {
						if part.Type == store.ContentPartToolUse {
							localUses++
						}
						if part.Type == store.ContentPartToolResult {
							localResults++
						}
					}
				}
			}
			if localUses != localResults || (tc.tipResult && (localUses != 1 || !localState)) {
				t.Fatalf("suggestion was not persisted: uses=%d results=%d native=%t", localUses, localResults, localState)
			}
			// No suggestion call, result or native state is sent on the next
			// user turn, even though the tool remains available for new suggestions.
			if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "second", Text: "谢谢"}); err != nil {
				t.Fatal(err)
			}
			waitTurnDone(t, ms, sid)
			requests = client.snapshot()
			if len(requests) != tc.calls+1 {
				t.Fatalf("unexpected follow-up request count: %d", len(requests))
			}
			if !tool.HasDefinition(requests[len(requests)-1].Tools, tool.SetNextPrompt) {
				t.Fatal("history filtering disabled new suggestions")
			}
			if tc.topicTitle != "" && !strings.Contains(requests[len(requests)-1].System, tc.topicTitle) {
				t.Fatal("follow-up lost the inherited topic")
			}
			uses, results := 0, 0
			nativeState := false
			for _, msg := range requests[len(requests)-1].Messages {
				if provider.ContinuationFor(msg, provider.ContinuationGoogle) != nil {
					nativeState = true
				}
				for _, part := range msg.Parts {
					if part.Name != tool.SetNextPrompt && part.Name != tool.SetTurnTopic {
						continue
					}
					if part.Type == provider.PartToolUse {
						uses++
					}
					if part.Type == provider.PartToolResult {
						results++
					}
				}
			}
			if uses != 0 || results != 0 {
				t.Fatalf("suggestion leaked into model history: uses=%d results=%d", uses, results)
			}
			if (tc.tipResult || tc.topicTitle != "") && nativeState {
				t.Fatal("filtered suggestion retained native continuation")
			}
		})
	}
}

func TestNextPromptRespectsSteeringAndCancellation(t *testing.T) {
	for _, action := range []string{"steer", "cancel"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			ms := storetest.New(t)
			client := &nextPromptClient{responses: [][]provider.Chunk{{
				{Part: provider.PartText, Delta: "任务已完成。"},
				{Tool: &provider.ToolCallChunk{CallID: "topic", Name: tool.SetTurnTopic, ArgsDelta: `{"title":"表单校验"}`, Index: 0}},
				{Tool: &provider.ToolCallChunk{CallID: "tip", Name: tool.SetNextPrompt, ArgsDelta: `{"text":"帮我补上测试"}`, Index: 1}},
				{Done: true, Finish: provider.FinishToolCalls},
			}}}
			runner := &nextPromptHookRunner{BuiltinRunner: tool.NewBuiltinRunner()}
			eng := New(ms, event.NewHub(), mapResolver{"capture": client}, ms, WithTools(runner))
			t.Cleanup(func() { eng.Wait(); runner.Close() })
			actionErrors := make(chan error, 1)
			runner.hook = func(call tool.Call) {
				if action == "cancel" {
					actionErrors <- eng.Cancel(call.SessionID)
				} else {
					_, err := eng.Steer(ctx, SteerInput{SessionID: call.SessionID, TurnID: call.TurnID, ClientMessageID: "steer", Text: "追加检查"})
					actionErrors <- err
				}
			}
			const sid = "next-prompt-control"
			if err := ms.CreateSession(ctx, &store.Session{ID: sid, Title: "test", Provider: "capture", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{DisplayName: "capture", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "test", Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
				t.Fatal(err)
			}
			submitted, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "first", Text: "完成任务"})
			if err != nil {
				t.Fatal(err)
			}
			waitTurnDone(t, ms, sid)
			select {
			case err := <-actionErrors:
				if err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("suggestion tool was not executed")
			}
			turn, err := ms.GetConversationTurn(ctx, sid, submitted.TurnID)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantCalls := store.TurnCompleted, 2
			if action == "cancel" {
				wantStatus, wantCalls = store.TurnCancelled, 1
			}
			requests := client.snapshot()
			if turn.Status != wantStatus || len(requests) != wantCalls {
				t.Fatalf("status=%s requests=%d", turn.Status, len(requests))
			}
			if action == "steer" {
				found := false
				for _, message := range requests[1].Messages {
					found = found || strings.Contains(message.Text, "追加检查")
				}
				if !found {
					t.Fatal("terminal suggestion swallowed the steer")
				}
			}
		})
	}
}

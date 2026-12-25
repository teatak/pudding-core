package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func TestCleanCommitMessage(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{
			input: "feat(git): add commit message generation",
			want:  "feat(git): add commit message generation",
		},
		{
			input: "\"feat(ui): update styles\"",
			want:  "feat(ui): update styles",
		},
		{
			input: `chore(greeting): update greeting text to "Hello Pudding"`,
			want:  `chore(greeting): update greeting text to "Hello Pudding"`,
		},
		{
			input: "“fix(ui): 保留 `draft`”",
			want:  "fix(ui): 保留 `draft`",
		},
		{
			input: "```\nfix(auth): fix token expiration\n```",
			want:  "fix(auth): fix token expiration",
		},
		{
			input: "```git\nfeat(core): support streaming\n\n- item 1\n- item 2\n```",
			want:  "feat(core): support streaming\n\n- item 1\n- item 2",
		},
	}

	for _, tc := range tests {
		got := cleanCommitMessage(tc.input)
		if got != tc.want {
			t.Errorf("cleanCommitMessage(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestGenerateCommitMessageWithMock(t *testing.T) {
	st := storetest.New(t)
	ctx := context.Background()
	if err := st.PutProviderProfile(ctx, &store.ProviderProfile{
		ID: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "mock-model"}, {ID: "retired", Unavailable: true}},
	}); err != nil {
		t.Fatal(err)
	}

	eng := New(
		st,
		event.NewHub(),
		registry.Static(mock.New(mock.WithChunks([]provider.Chunk{
			{Part: provider.PartThought, Delta: "Thinking about changes..."},
			{Part: provider.PartText, Delta: "feat(project): support commit generation"},
			{Done: true, Finish: provider.FinishStop},
		}))),
		st,
	)

	for _, selection := range [][2]string{{"", ""}, {"removed", "mock-model"}, {"mock", "removed"}, {"mock", "retired"}} {
		if _, err := eng.GenerateCommitMessage(ctx, selection[0], selection[1], "", "synthetic diff", "en"); !errors.Is(err, ErrNoModel) {
			t.Fatalf("invalid selection %v: %v", selection, err)
		}
	}
	got, err := eng.GenerateCommitMessage(ctx, "mock", "mock-model", "", "diff --git a/test.txt b/test.txt\n+hello", "en")
	if err != nil {
		t.Fatal(err)
	}
	want := "feat(project): support commit generation"
	if got != want {
		t.Fatalf("GenerateCommitMessage = %q, want %q", got, want)
	}
}

func TestIsolatedAPIReasoning(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		protocol, model, field, response string
		want                             any
	}{
		{"openai-compatible", "qwen3.6-flash", "reasoning_effort", "[DONE]", "low"},
		{"openai-responses", "gpt-5.5", "reasoning.effort", `{"type":"response.completed"}`, "low"},
		{"anthropic", "claude-sonnet-4-6", "output_config.effort", `{"type":"message_stop"}`, "low"},
		{"google", "gemini-4-neon", "generationConfig.thinkingConfig.thinkingLevel", `{"candidates":[{"finishReason":"STOP"}]}`, "LOW"},
		{"google", "gemini-2.5-pro", "generationConfig.thinkingConfig.thinkingBudget", `{"candidates":[{"finishReason":"STOP"}]}`, float64(1024)},
	} {
		t.Run(tc.model, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				var got any = body
				for _, key := range strings.Split(tc.field, ".") {
					obj, _ := got.(map[string]any)
					got = obj[key]
				}
				if got != tc.want {
					t.Errorf("%s = %v, want %v", tc.field, got, tc.want)
				}
				if tc.model == "qwen3.6-flash" {
					if n, _ := body["max_completion_tokens"].(float64); n <= 8192 {
						t.Errorf("no room for output after Qwen Low budget: %v", n)
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: " + tc.response + "\n\n"))
			}))
			defer server.Close()
			st := storetest.New(t)
			if err := st.PutProviderProfile(ctx, &store.ProviderProfile{
				ID: "reviewer", Protocol: tc.protocol, BaseURL: server.URL, APIKey: "fixture",
				Models: []store.ProviderModel{{ID: tc.model}},
			}); err != nil {
				t.Fatal(err)
			}
			eng := New(st, event.NewHub(), registry.New(st), st)
			defer eng.Stop()
			model := eng.resolveToolReviewer(ctx, "reviewer", tc.model, "")
			if model == nil {
				t.Fatal("missing reviewer")
			}
			if err := model.applyReasoningEffort("high"); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(model.config)
			if _, err := eng.apiReview(ctx, model, "{}", &provider.UsageInfo{}); err != nil {
				t.Fatal(err)
			}
			if after, _ := json.Marshal(model.config); string(before) != string(after) {
				t.Fatal("review changed the conversation's reasoning settings")
			}
			if _, err := eng.GenerateCommitMessage(ctx, "reviewer", tc.model, "", "diff", "en"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLocalReviewTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A 3s cold start plus 11s of review exceeds the old shared timeout.
		done := make(chan localReviewReply, 1)
		time.AfterFunc(14*time.Second, func() { done <- localReviewReply{text: "ALLOW"} })
		reply, elapsed := waitLocalReview(t.Context(), time.After(3*time.Second), done)
		if reply.err != nil || reply.text != "ALLOW" || elapsed != 11*time.Second {
			t.Fatalf("cold start: reply=%+v elapsed=%v", reply, elapsed)
		}
		start := time.Now()
		reply, elapsed = waitLocalReview(t.Context(), time.After(3*time.Second), nil)
		if !errors.Is(reply.err, context.DeadlineExceeded) || elapsed != 12*time.Second || time.Since(start) != 15*time.Second {
			t.Fatalf("review timeout: reply=%+v elapsed=%v", reply, elapsed)
		}
		start = time.Now()
		reply, elapsed = waitLocalReview(t.Context(), nil, nil)
		if !errors.Is(reply.err, context.DeadlineExceeded) || elapsed != 0 || time.Since(start) != localReviewStartupTimeout {
			t.Fatalf("startup timeout: reply=%+v elapsed=%v", reply, elapsed)
		}
	})
}

func TestIsolatedLocalToolReviews(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithRequestSource(context.Background(), "desktop"), 30*time.Second)
	defer cancel()
	eng, db, setAccount := newCodexFixtureEngine(t)
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	model := &resolvedModel{providerName: acp.Provider, model: "flash", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop"}}}
	var usage provider.UsageInfo
	text, elapsed, err := eng.localReview(ctx, model, toolReviewInstruction, &usage)
	if err != nil || elapsed <= 0 || text != "ALLOW" || usage.InputUncachedTokens != 10 || usage.InputCachedTokens != 2 || usage.OutputContentTokens != 1 || usage.OutputReasoningTokens != 3 || usage.Cost != nil {
		t.Fatalf("agy review in %v: %q %+v %v", elapsed, text, usage, err)
	}
	if _, _, err := eng.localReview(ctx, model, toolReviewInstruction+"\ntry-tool", &usage); err == nil {
		t.Fatal("accepted a tool call during agy review")
	}
	if pending, err := db.ListAgyCleanup(ctx, time.Now()); err != nil || len(pending) != 2 {
		t.Fatalf("temporary reviews left behind: %v %v", pending, err)
	}
	model.providerName = saveTestACP(t, db, eng.localAgentPaths[0])
	if _, _, err := eng.localReview(ctx, model, toolReviewInstruction+"\ntry-tool", &usage); err == nil {
		t.Fatal("accepted a tool call during a standard ACP review")
	}
	model = &resolvedModel{providerName: codexaccount.Provider, model: "fixture-model", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop", AccountID: "original"}}}
	text, elapsed, err = eng.localReview(ctx, model, toolReviewInstruction, &usage)
	if err != nil || elapsed <= 0 || text != "ASK\nHost access needs confirmation." || usage.InputUncachedTokens != 12 || usage.InputCachedTokens != 4 || usage.CacheCreationTokens != 2 || usage.OutputContentTokens != 1 || usage.OutputReasoningTokens != 1 || usage.Cost != nil {
		t.Fatalf("codex review in %v: %q %+v %v", elapsed, text, usage, err)
	}
	external := eng.resolveToolReviewer(ctx, codexaccount.Provider, "fixture-model", "")
	if external == nil || external.localAccountID != "original" {
		t.Fatalf("missing external review account: %+v", external)
	}
	mcpCtx := context.WithValue(context.Background(), externalReviewerKey{}, external)
	if _, _, err := eng.localReview(mcpCtx, &resolvedModel{providerName: acp.Provider, model: "flash"}, toolReviewInstruction, &usage); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("review accepted an unrelated local model: %v", err)
	}
	// A turn using an API provider can delegate just the review to either CLI.
	parent := &resolvedModel{providerName: "api", model: "main", config: provider.ModelConfig{ConversationSource: "desktop"}}
	if err := db.CreateSession(ctx, &store.Session{ID: "s", Provider: "api", Model: "main", ActiveMode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: "s", TurnID: "t", UserMessageID: "u", ClientMessageID: "c", UserText: "Run tests", Mode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	call := tool.Call{SessionID: "s", TurnID: "t", Name: tool.CommandRun}
	for _, tc := range []struct{ provider, model, decision, reason, account string }{
		{acp.Provider, "flash", "allow", "", ""},
		{codexaccount.Provider, "fixture-model", "ask", "Host access needs confirmation.", ""},
		{codexaccount.Provider, "work-model", "ask", "Host access needs confirmation.", "work"},
	} {
		reviewer := &store.ApprovalModel{Enabled: true, Provider: tc.provider, Model: tc.model, CodexAccountID: tc.account}
		for _, origin := range []context.Context{context.WithValue(ctx, parentTurnModelKey{}, parent), mcpCtx} {
			got := eng.reviewToolCall(origin, call, tool.ToolRisk{Class: tool.RiskClassCommand}, map[string]any{"command": "go test ./..."}, reviewer)
			if got == nil || got.Decision != tc.decision || got.Reason != tc.reason || got.Model != tc.model || got.InputTokens == nil {
				t.Fatalf("configured reviewer %s: %+v", tc.provider, got)
			}
		}
	}
	setAccount("work")
	legacy := &store.ApprovalModel{Enabled: true, Provider: codexaccount.Provider, Model: "work-model"}
	if review := eng.reviewToolCall(mcpCtx, call, tool.ToolRisk{Class: tool.RiskClassCommand}, map[string]any{"command": "go test ./..."}, legacy); review == nil || review.Decision != "ask" || review.Model != "work-model" {
		t.Fatalf("legacy explicit reviewer lost its default registration: %+v", review)
	}
	setAccount("other")
	if _, _, err := eng.localReview(mcpCtx, external, toolReviewInstruction, &usage); err != nil {
		t.Fatalf("external review lost its pinned account: %v", err)
	}
	if _, _, err := eng.localReview(ctx, model, toolReviewInstruction, &usage); err != nil {
		t.Fatalf("review lost its pinned account: %v", err)
	}
	if eng.resolveToolReviewer(ctx, codexaccount.Provider, "fixture-model", "original") == nil || eng.resolveToolReviewer(ctx, codexaccount.Provider, "fixture-model", "other") != nil {
		t.Fatal("explicit reviewer must use only the selected registration")
	}
	external.localAccountID, model.config.LocalAgent.AccountID = "other", "other"
	for origin, reviewer := range map[context.Context]*resolvedModel{mcpCtx: external, ctx: model} {
		if _, _, err := eng.localReview(origin, reviewer, toolReviewInstruction, &usage); !errors.Is(err, codexaccount.ErrSignedOut) {
			t.Fatalf("unavailable account did not fail closed: %v", err)
		}
	}
}

type temporaryAgyCall struct {
	Method string
	Params struct {
		CWD, SessionID string
		MCPServers     []json.RawMessage
	}
}

func temporaryAgyCalls(t *testing.T, path string) []temporaryAgyCall {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var calls []temporaryAgyCall
	for line := range strings.Lines(string(data)) {
		var call temporaryAgyCall
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, call)
	}
	return calls
}

func TestAgyTextPool(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithRequestSource(context.Background(), "desktop"), 30*time.Second)
	defer cancel()
	st := storetest.New(t)
	e := New(st, event.NewHub(), nil, st)
	e.localAgentPaths = []string{buildLocalAgentFixture(t)}
	defer e.Stop()
	logPath := filepath.Join(t.TempDir(), "text.log")
	t.Setenv("PUDDING_TEST_ACP_RPC_LOG", logPath)

	draft, err := e.GenerateCommitMessage(ctx, acp.Provider, "pro", "", "sample diff", "en")
	if err != nil || !strings.HasPrefix(draft, "pro/low: ") || !strings.Contains(draft, "sample diff") {
		t.Fatalf("commit draft: %q %v", draft, err)
	}
	model := &resolvedModel{providerName: acp.Provider, model: "flash", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop"}}}
	answer, _, err := e.localReview(ctx, model, toolReviewInstruction, &provider.UsageInfo{})
	if err != nil || answer != "ALLOW" {
		t.Fatalf("review after draft: %q %v", answer, err)
	}
	starts := 0
	var dirs, prompts, closed []string
	for _, rpc := range temporaryAgyCalls(t, logPath) {
		switch rpc.Method {
		case "initialize":
			starts++
		case "session/new":
			if len(rpc.Params.MCPServers) != 0 || rpc.Params.CWD == "" {
				t.Fatalf("unexpected temporary workspace: %+v", rpc.Params)
			}
			dirs = append(dirs, rpc.Params.CWD)
		case "session/prompt":
			prompts = append(prompts, rpc.Params.SessionID)
		case "session/close":
			closed = append(closed, rpc.Params.SessionID)
		}
	}
	if starts != 1 || len(prompts) != 2 || prompts[0] == prompts[1] || !slices.Equal(prompts, closed) {
		t.Fatalf("expected one process and two isolated sessions: starts=%d prompts=%v closed=%v", starts, prompts, closed)
	}
	if len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Fatalf("expected separate workspaces: %v", dirs)
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("workspace retained: %s (%v)", dir, err)
		}
	}

	idle := func() *agyTextProcess {
		e.agyText.mu.Lock()
		defer e.agyText.mu.Unlock()
		return e.agyText.idle
	}
	// A concurrent request must not borrow the active ACP client.
	first := idle()
	err = e.withTemporaryAgySession(ctx, agyLaunch{acp.Antigravity, e.localAgentPaths}, t.TempDir(), &e.agyText, func(busy *acp.Client, _ acp.SessionResult) error {
		_, err := e.GenerateCommitMessage(ctx, acp.Provider, "flash", "", "concurrent", "en")
		if err != nil {
			return err
		}
		if spare := idle(); !busy.Alive() || spare == nil || spare.client == busy {
			t.Fatal("did not isolate concurrent requests")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || first.client.Alive() {
		t.Fatal("more than one idle process retained")
	}
	before := idle()
	if _, err := st.SaveAgent("", config.AgentProfile{DisplayName: "AGY", Command: "agy", Args: []string{"acp"}, Enabled: true, Env: map[string]string{config.AgyCompactEnv: "800K"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GenerateCommitMessage(ctx, acp.Provider, "flash", "", "new settings", "en"); err != nil || before.client.Alive() {
		t.Fatalf("did not retire stale process: %v", err)
	}
	// A peer without session/close cannot be reused, even after success.
	err = e.withTemporaryAgySession(ctx, agyLaunch{acp.Antigravity, e.localAgentPaths}, t.TempDir(), &e.agyText, func(c *acp.Client, _ acp.SessionResult) error {
		c.Init.Capabilities.Session.Close = nil
		return nil
	})
	if err != nil || idle() != nil {
		t.Fatalf("retained a process without session/close: %v", err)
	}
	if _, err := e.isolatedText(ctx, acp.Provider, "flash", "crash", "", nil); err == nil || idle() != nil {
		t.Fatalf("crashed client returned to the pool: %v", err)
	}
	if _, err := e.GenerateCommitMessage(ctx, acp.Provider, "flash", "", "after crash", "en"); err != nil {
		t.Fatal(err)
	}
	last := idle()
	e.Stop()
	if last == nil || last.client.Alive() {
		t.Fatal("idle process must shut down with the engine")
	}
	if _, err := os.Stat(last.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("process directory retained: %v", err)
	}
}

func TestTemporaryAgyConversationCleanup(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	st := storetest.New(t)
	e := New(st, event.NewHub(), nil, st, WithAttachmentHome(t.TempDir()))
	defer e.Stop()
	e.localAgentPaths = []string{buildLocalAgentFixture(t)}
	logPath := filepath.Join(t.TempDir(), "deleted")
	t.Setenv("PUDDING_TEST_AGY_CLEAN_LOG", logPath)
	t.Run("catalog", func(t *testing.T) {
		rpcLog := filepath.Join(t.TempDir(), "rpc.log")
		t.Setenv("PUDDING_TEST_ACP_RPC_LOG", rpcLog)
		if _, err := e.LocalAgentCatalog(ctx); err != nil {
			t.Fatal(err)
		}
		var methods []string
		var closedID string
		for _, call := range temporaryAgyCalls(t, rpcLog) {
			methods = append(methods, call.Method)
			if call.Method == "session/close" {
				closedID = call.Params.SessionID
			}
		}
		if !slices.Equal(methods, []string{"initialize", "session/new", "session/close"}) {
			t.Fatalf("catalog made unexpected ACP calls: %v", methods)
		}
		pending, err := st.ListAgyCleanup(ctx, time.Now())
		if err != nil || closedID == "" || !slices.Equal(pending, []string{closedID}) {
			t.Fatalf("closed %q, pending cleanup %v: %v", closedID, pending, err)
		}
	})
	if _, err := e.GenerateCommitMessage(ctx, acp.Provider, "flash", "", "diff", "en"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GenerateCommitMessage(ctx, acp.Provider, "unknown", "", "diff", "en"); !errors.Is(err, ErrNoModel) {
		t.Fatalf("missing model: %v", err)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := e.withTemporaryAgySession(cancelCtx, agyLaunch{acp.Antigravity, e.localAgentPaths}, t.TempDir(), nil, func(_ *acp.Client, session acp.SessionResult) error {
		pending, err := st.ListAgyCleanup(ctx, time.Now())
		if err != nil || slices.Contains(pending, session.SessionID) {
			t.Fatalf("in-use session eligible for cleanup: %v, %v", pending, err)
		}
		cancel()
		return cancelCtx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled operation: %v", err)
	}
	now := time.Now()
	ids, err := st.ListAgyCleanup(ctx, now)
	if err != nil || len(ids) != 4 {
		t.Fatalf("pending temporary conversations: %v, %v", ids, err)
	}
	t.Setenv("PUDDING_TEST_AGY_CLEAN_RESULT", "active")
	e.cleanAgyConversations(ctx, now)
	retry := now.Add(2 * time.Hour)
	sortedIDs := slices.Sorted(slices.Values(ids))
	if pending, err := st.ListAgyCleanup(ctx, retry); err != nil || !slices.Equal(slices.Sorted(slices.Values(pending)), sortedIDs) {
		t.Fatalf("active sessions lost: %v, %v", pending, err)
	}
	t.Setenv("PUDDING_TEST_AGY_CLEAN_RESULT", "")
	e.cleanAgyConversations(ctx, retry)
	if pending, err := st.ListAgyCleanup(ctx, retry); err != nil || len(pending) != 0 {
		t.Fatalf("cleanup did not finish: %v, %v", pending, err)
	}
	log, err := os.ReadFile(logPath)
	if err != nil || !slices.Equal(strings.Fields(string(log)), append(slices.Clone(ids), sortedIDs...)) {
		t.Fatalf("deleted IDs: %s, %v", log, err)
	}
	t.Setenv("PUDDING_TEST_AGY_CLEAN_RESULT", "missing")
	if err := acp.Antigravity.CleanConversation(ctx, e.localAgentPaths, ids[0]); err != nil {
		t.Fatalf("previously deleted ID: %v", err)
	}
	if err := acp.Antigravity.CleanConversation(ctx, e.localAgentPaths, ids[0][:8]); err == nil {
		t.Fatal("accepted an ID prefix")
	}
}

func TestIsAntigravityWarningText(t *testing.T) {
	warnings := []string{
		"⚠ Your AI credits balance is too low to continue.",
		"⚠️ Verification Required: please verify your account",
		"⚠ agent executor error: generating and executing: A response attempt was discarded due to an unspecified provider stop reason Output retries exhausted after 3 attempts",
	}
	for _, text := range warnings {
		if !isAntigravityWarningText(text) {
			t.Errorf("isAntigravityWarningText(%q) = false, want true", text)
		}
	}
	normal := []string{
		"fix(git): handle Antigravity credits warning",
		"⚠ feat: custom commit prefix",
	}
	for _, text := range normal {
		if isAntigravityWarningText(text) {
			t.Errorf("isAntigravityWarningText(%q) = true, want false", text)
		}
	}
}

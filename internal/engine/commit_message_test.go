package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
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
		if _, err := eng.GenerateCommitMessage(ctx, selection[0], selection[1], "synthetic diff", "en"); !errors.Is(err, ErrNoModel) {
			t.Fatalf("invalid selection %v: %v", selection, err)
		}
	}
	got, err := eng.GenerateCommitMessage(ctx, "mock", "mock-model", "diff --git a/test.txt b/test.txt\n+hello", "en")
	if err != nil {
		t.Fatal(err)
	}
	want := "feat(project): support commit generation"
	if got != want {
		t.Fatalf("GenerateCommitMessage = %q, want %q", got, want)
	}
}

func TestIsolatedLocalToolReviews(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithRequestSource(context.Background(), "desktop"), 30*time.Second)
	defer cancel()
	eng, db, setAccount := newCodexFixtureEngine(t)
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	model := &resolvedModel{providerName: acp.Provider, model: "flash", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop"}}}
	var usage provider.UsageInfo
	text, err := eng.localReview(ctx, model, toolReviewInstruction, &usage)
	if err != nil || text != "ALLOW" || usage.InputUncachedTokens != 10 || usage.InputCachedTokens != 2 || usage.OutputContentTokens != 1 || usage.OutputReasoningTokens != 3 || usage.Cost != nil {
		t.Fatalf("agy review: %q %+v %v", text, usage, err)
	}
	if _, err := eng.localReview(ctx, model, toolReviewInstruction+"\ntry-tool", &usage); err == nil {
		t.Fatal("accepted a tool call during agy review")
	}
	if pending, err := db.ListAgyCleanup(ctx, time.Now()); err != nil || len(pending) != 2 {
		t.Fatalf("temporary reviews left behind: %v %v", pending, err)
	}
	model = &resolvedModel{providerName: codexaccount.Provider, model: "fixture-model", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop", AccountID: "original"}}}
	text, err = eng.localReview(ctx, model, toolReviewInstruction, &usage)
	if err != nil || text != "ASK" || usage.InputUncachedTokens != 12 || usage.InputCachedTokens != 4 || usage.CacheCreationTokens != 2 || usage.OutputContentTokens != 1 || usage.OutputReasoningTokens != 1 || usage.Cost != nil {
		t.Fatalf("codex review: %q %+v %v", text, usage, err)
	}
	external := eng.resolveToolReviewer(ctx, codexaccount.Provider, "fixture-model")
	if external == nil || external.localAccountID != "original" {
		t.Fatalf("missing external review account: %+v", external)
	}
	mcpCtx := context.WithValue(context.Background(), externalReviewerKey{}, external)
	if _, err := eng.localReview(mcpCtx, &resolvedModel{providerName: acp.Provider, model: "flash"}, toolReviewInstruction, &usage); !errors.Is(err, ErrLocalAgentDesktop) {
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
	for _, tc := range []struct{ provider, model, decision string }{
		{acp.Provider, "flash", "allow"},
		{codexaccount.Provider, "fixture-model", "ask"},
	} {
		reviewer := &store.ApprovalModel{Enabled: true, Provider: tc.provider, Model: tc.model}
		for _, origin := range []context.Context{context.WithValue(ctx, parentTurnModelKey{}, parent), mcpCtx} {
			got := eng.reviewToolCall(origin, call, tool.ToolRisk{Class: tool.RiskClassCommand}, map[string]any{"command": "go test ./..."}, reviewer)
			if got == nil || got.Decision != tc.decision || got.Model != tc.model || got.InputTokens == nil {
				t.Fatalf("configured reviewer %s: %+v", tc.provider, got)
			}
		}
	}
	setAccount("other")
	if _, err := eng.localReview(mcpCtx, external, toolReviewInstruction, &usage); !errors.Is(err, codexaccount.ErrAccountChanged) {
		t.Fatalf("external review after account change: %v", err)
	}
	if _, err := eng.localReview(ctx, model, toolReviewInstruction, &usage); !errors.Is(err, codexaccount.ErrAccountChanged) {
		t.Fatalf("review after account change: %v", err)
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
		data, err := os.ReadFile(rpcLog)
		if err != nil {
			t.Fatal(err)
		}
		var methods []string
		var closedID string
		for line := range strings.Lines(string(data)) {
			var call struct {
				Method string
				Params struct{ SessionID string }
			}
			if err := json.Unmarshal([]byte(line), &call); err != nil {
				t.Fatal(err)
			}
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
	if _, err := e.GenerateCommitMessage(ctx, acp.Provider, "flash", "diff", "en"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GenerateCommitMessage(ctx, acp.Provider, "unknown", "diff", "en"); !errors.Is(err, ErrNoModel) {
		t.Fatalf("missing model: %v", err)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := e.withTemporaryAgySession(cancelCtx, e.localAgentPaths, t.TempDir(), nil, func(_ *acp.Client, session acp.SessionResult) error {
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
	if err := acp.CleanConversation(ctx, e.localAgentPaths, ids[0]); err != nil {
		t.Fatalf("previously deleted ID: %v", err)
	}
	if err := acp.CleanConversation(ctx, e.localAgentPaths, ids[0][:8]); err == nil {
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

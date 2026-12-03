package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

type archiveBackgroundRunner struct {
	tool.Runner
	tool.BackgroundProcessController
}

func (*archiveBackgroundRunner) RunningCommandCount(id string, _ tool.CommandProcessScope) int {
	if id == "background" {
		return 1
	}
	return 0
}

func TestSubtaskArchiveEligibilityAndModelTools(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	eng.tools = &archiveBackgroundRunner{Runner: eng.tools}
	for _, id := range []string{"done", "approval", "question", "background", "running", "queued", "failed", "cancelled"} {
		if err := st.CreateChildSession(ctx, "root", &store.Session{ID: id, Title: id, Provider: "mock", Model: "model"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: id, TurnID: id, ClientMessageID: id, UserMessageID: id + "-input", UserText: "work"}); err != nil {
			t.Fatal(err)
		}
		if id == "running" {
			continue
		}
		status := store.TurnCompleted
		if id == "failed" {
			status = store.TurnFailed
		}
		if id == "cancelled" {
			status = store.TurnCancelled
		}
		parts := []store.ContentPart{{Type: store.ContentPartText, Text: "result"}}
		if id == "question" {
			parts = []store.ContentPart{{Type: store.ContentPartToolUse, Name: tool.RequestUserInput, CallID: "q", Args: json.RawMessage(`{"title":"Scope?"}`)}, {Type: store.ContentPartToolResult, Name: tool.RequestUserInput, CallID: "q", Ok: true, Content: `{"requestID":"question:q","status":"timeout"}`}}
		}
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: id, Status: status, AssistantParts: parts}); err != nil {
			t.Fatal(err)
		}
	}
	eng.approvals["approval"] = &pendingApproval{req: ApprovalRequest{ID: "approval", SessionID: "approval"}}
	if _, err := st.QueueInput(ctx, store.QueueInputInput{SessionID: "queued", ClientMessageID: "more", Text: "more work"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"approval", "question", "background", "running", "queued"} {
		if err := eng.SetSubtaskArchived(ctx, "root", id, true); !errors.Is(err, store.ErrSubtaskArchiveBusy) {
			t.Errorf("archived blocked %s: %v", id, err)
		}
	}
	run := func(name, args string) tool.Result {
		return eng.executeSubtask(ctx, "root", "parent", store.ModeWork, tool.Call{Name: name, CallID: name, Args: json.RawMessage(args)})
	}
	for _, args := range []string{`{}`, `{"session_id":null}`, `{"session_id":" "}`} {
		if result := run(tool.SubtaskArchive, args); result.Ok {
			t.Fatalf("model archive accepted an implicit bulk operation: %s", args)
		}
	}
	if archives, _ := st.ListSubtaskArchives(ctx, "root"); len(archives) != 0 {
		t.Fatal("invalid model archive changed the list")
	}
	// The user/API bulk operation remains available independently of the model
	// tool. It includes settled failures/cancellations and skips busy work.
	if err := eng.SetSubtaskArchived(ctx, "root", "", true); err != nil {
		t.Fatal(err)
	}
	archives, err := st.ListSubtaskArchives(ctx, "root")
	if err != nil || len(archives) != 3 {
		t.Fatalf("batch eligibility: %v %v", archives, err)
	}
	for _, id := range []string{"done", "failed", "cancelled"} {
		if archives[id].IsZero() {
			t.Fatalf("settled %s was not archived", id)
		}
	}
	items := readCollaborationList(t, eng)
	for _, item := range items {
		if _, archived := archives[item.SessionID]; archived {
			t.Fatal("default model list exposes archives")
		}
	}
	result := run(tool.SubtaskList, `{"include_archived":true}`)
	var payload struct {
		Children []collaborationListItem `json:"children"`
	}
	if !result.Ok || json.Unmarshal([]byte(result.Content), &payload) != nil || len(payload.Children) != 8 {
		t.Fatalf("archive discovery: %+v", result)
	}
	for _, id := range []string{"done", "failed", "cancelled"} {
		args, _ := json.Marshal(map[string]string{"session_id": id})
		if result := run(tool.SubtaskRestore, string(args)); !result.Ok {
			t.Fatal(result.Content)
		}
	}
	if archives, _ := st.ListSubtaskArchives(ctx, "root"); len(archives) != 0 {
		t.Fatal("restore failed")
	}
	for _, id := range []string{"done", "failed", "cancelled"} {
		args, _ := json.Marshal(map[string]string{"session_id": id})
		if result := run(tool.SubtaskArchive, string(args)); !result.Ok {
			t.Fatal(result.Content)
		}
	}
	if result := eng.executeSubtask(ctx, "done", "child-turn", store.ModeWork, tool.Call{Name: tool.SubtaskRestore, CallID: "recursive", Args: json.RawMessage(`{"session_id":"done"}`)}); result.Ok {
		t.Fatal("child acquired parent archive controls")
	}
	// Stop() must not wait for this synthetic store-only running turn.
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "running", Status: store.TurnCancelled}); err != nil {
		t.Fatal(err)
	}
}

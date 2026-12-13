package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func waitAssistantTaskApproval(t *testing.T, eng *Engine, sid string) ApprovalRequest {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if approvals := eng.PendingApprovals(sid); len(approvals) == 1 {
			return approvals[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("expected an approval in the assistant conversation")
	return ApprovalRequest{}
}

func assistantTaskProfile() *store.ProviderProfile {
	return &store.ProviderProfile{ID: "capture", Protocol: "openai-compatible", Models: []store.ProviderModel{
		{ID: "test", Capabilities: &store.ModelCaps{Tools: true}},
		{ID: "second", Capabilities: &store.ModelCaps{Tools: true}},
	}}
}

func TestAssistantTaskNeedsNoDispatchApproval(t *testing.T) {
	for _, mode := range []store.ApprovalMode{store.ApprovalAuto, store.ApprovalAsk, store.ApprovalFull} {
		for _, inProject := range []bool{false, true} {
			for _, existing := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/project=%t/existing=%t", mode, inProject, existing), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					db := storetest.New(t)
					client := &nextPromptClient{}
					eng := New(db, event.NewHub(), mapResolver{"capture": client}, db)
					t.Cleanup(func() { eng.Stop(); eng.Wait() })
					if err := db.PutProviderProfile(ctx, assistantTaskProfile()); err != nil {
						t.Fatal(err)
					}
					profile, err := db.OpenAssistant(ctx, "小布", "capture", "test", store.AssistantAppearance{"version": 1})
					if err != nil {
						t.Fatal(err)
					}
					sid := profile.Assistant.SessionID
					if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ApprovalMode: &mode}); err != nil {
						t.Fatal(err)
					}
					if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "source", UserMessageID: "message", ClientMessageID: "client", UserText: "Arrange work"}); err != nil {
						t.Fatal(err)
					}
					args := map[string]string{"title": "New work", "prompt": "Complete this task"}
					if inProject {
						if err := db.CreateProject(ctx, &store.Project{ID: "project", Name: "Project", RootDirs: []string{t.TempDir()}}); err != nil {
							t.Fatal(err)
						}
						args["project_id"] = "project"
					}
					if existing {
						worker := &store.Session{ID: "worker", Title: "Existing work", Provider: "capture", Model: "test", ProjectID: args["project_id"], ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession, ApprovalMode: mode}
						if inProject {
							worker.ExecutionModel = &store.ExecutionModel{Provider: "capture", Model: "second"}
						}
						if err := db.CreateSession(ctx, worker); err != nil {
							t.Fatal(err)
						}
						delete(args, "project_id")
						args["session_id"] = worker.ID
					}
					var task store.AssistantTaskRun
					for i := 0; i < 2; i++ {
						call := tool.Call{CallID: fmt.Sprint("dispatch", i), Name: tool.AssistantTaskDispatch, Args: mustJSON(args)}
						if i > 0 {
							call.Name = tool.AssistantTaskSend
							call.Args = mustJSON(map[string]string{"task_id": task.TaskID, "prompt": "Follow up"})
						}
						result := eng.executeAllowedTool(ctx, sid, "source", store.ModeChat, call)
						if !result.Ok {
							t.Fatal("dispatch or follow-up did not go directly to the worker", result)
						}
						if len(eng.PendingApprovals(sid)) != 0 {
							t.Fatal("unexpected dispatch approval")
						}
						previous := task
						if err := json.Unmarshal([]byte(result.Content), &task); err != nil {
							t.Fatal(err)
						}
						if existing && task.SessionID != "worker" || i > 0 && (task.TaskID != previous.TaskID || task.SessionID != previous.SessionID || task.ClientMessageID == previous.ClientMessageID) {
							t.Fatal("work went to the wrong conversation or execution", previous, task)
						}
						for deadline := time.Now().Add(2 * time.Second); ; {
							turn, ok := turnByClientID(t, db, task.SessionID, task.ClientMessageID)
							if ok && turn.Status == store.TurnCompleted {
								break
							}
							if time.Now().After(deadline) {
								t.Fatal("worker did not finish")
							}
							time.Sleep(5 * time.Millisecond)
						}
						if created, err := db.IsAssistantCreatedSession(ctx, sid, task.SessionID); err != nil || created == existing {
							t.Fatal("dispatch changed creation origin", created, err)
						}
						if i == 0 && inProject && !existing {
							// A user can change the model pair before Puddy follows up.
							model := "second"
							if _, err := db.UpdateSession(ctx, task.SessionID, store.SessionUpdate{
								Model: &model, ExecutionModel: &store.ExecutionModel{Provider: "capture", Model: "test"},
							}); err != nil {
								t.Fatal(err)
							}
						}
					}
					requests := client.snapshot()
					if len(requests) != 2 {
						t.Fatal("expected initial work and follow-up")
					}
					if requests[0].Model != "test" || hasToolDef(requests[0].Tools, handoffExecutionTool) != (existing && inProject) {
						t.Fatal("dispatch did not honor the target model pair")
					}
					if inProject && (!hasToolDef(requests[1].Tools, handoffExecutionTool) || (!existing && requests[1].Model != "second")) {
						t.Fatal("follow-up ignored the model pair selected in the project conversation")
					}
					source, err := db.GetSession(ctx, sid)
					if err != nil || source.ActiveMode != store.ModeChat || source.ApprovalMode != mode || source.ProjectID != "" {
						t.Fatal("dispatch changed assistant permissions", source, err)
					}
					if existing {
						worker, err := db.GetSession(ctx, task.SessionID)
						if err != nil || worker.ActiveMode != store.ModeCode || worker.ApprovalMode != mode || (worker.ProjectID != "") != inProject {
							t.Fatal("dispatch changed worker permissions", worker, err)
						}
					}
				})
			}
		}
	}
}

func TestAssistantSteersExistingWorkAndFollowUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	eng, db, _ := newSessionCollaborationTest(t)
	profile, err := db.OpenAssistant(ctx, "小布", "capture", "test", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := profile.Assistant.SessionID
	for _, id := range []string{sid, "target"} {
		if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: id, TurnID: id + "-turn", ClientMessageID: id + "-input", UserMessageID: id + "-message", UserText: "Existing work"}); err != nil {
			t.Fatal(err)
		}
	}
	active := newActiveTurn("target-turn", func() {})
	eng.running["target"] = active
	t.Cleanup(func() { eng.clearRunning("target", "target-turn") })
	dispatch := func(id, name string, args map[string]string) sessionTaskReceipt {
		t.Helper()
		args["delivery"] = "steer"
		result := eng.executeAllowedTool(ctx, sid, sid+"-turn", store.ModeChat, tool.Call{CallID: id, Name: name, Args: mustJSON(args)})
		var receipt sessionTaskReceipt
		if !result.Ok || json.Unmarshal([]byte(result.Content), &receipt) != nil || receipt.Delivery != "steer" || receipt.TurnID != "target-turn" {
			t.Fatalf("expected direct steering into the running turn: %+v", result)
		}
		return receipt
	}
	first := dispatch("assign", tool.AssistantTaskDispatch, map[string]string{"session_id": "target", "title": "Review", "prompt": "Check the current change"})
	follow := dispatch("follow", tool.AssistantTaskSend, map[string]string{"task_id": first.TaskID, "prompt": "Include the tests"})
	if follow.TaskID != first.TaskID || follow.ClientMessageID == first.ClientMessageID || len(active.pendingSteers) != 2 {
		t.Fatal("expected two inputs for the same task", first, follow)
	}
	if queued, err := db.ListQueuedInputs(ctx, "target"); err != nil || len(queued) != 0 {
		t.Fatal("steered inputs must not run again from the queue", queued, err)
	}
}

func TestAssistantSubagentNeedsNoDispatchApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &subagentResetExecutionProbe{}
	eng, db, _ := newCollaborationEngine(t, client)
	profile, err := db.OpenAssistant(ctx, "小布", client.Name(), "model", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := profile.Assistant.SessionID
	mode, lease, ids := store.ModeWork, store.ModeLeaseSession, []string{plugin.BuiltinSubagentID}
	if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ActiveMode: &mode, ModeLease: &lease, LoadedPluginIDs: &ids}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "source", UserMessageID: "message", ClientMessageID: "client", UserText: "Do a small subtask"}); err != nil {
		t.Fatal(err)
	}
	result := eng.executeAllowedTool(ctx, sid, "source", mode, tool.Call{CallID: "subsession", Name: tool.SubtaskDispatch, Args: mustJSON(map[string]string{"title": "Small task", "prompt": "Do this small task"})})
	if !result.Ok || len(eng.PendingApprovals(sid)) != 0 {
		t.Fatal("subsession must not need dispatch approval", result)
	}
	children, err := eng.ListChildSessions(ctx, sid)
	if err != nil || len(children) != 1 {
		t.Fatal("subsession not created", children, err)
	}
}

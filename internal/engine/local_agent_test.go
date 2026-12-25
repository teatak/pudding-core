package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/contextbuilder"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/projectpath"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestLocalAgentAttachmentInputs(t *testing.T) {
	home := t.TempDir()
	e := &Engine{attachmentHome: home}
	t.Run("pasted text stored in draft", func(t *testing.T) {
		const text = "first line\n... 38 more items"
		file, err := attachment.NewService(home).StoreReader(attachment.DraftSessionID, "pasted-text.txt", "text/plain", strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		file.Origin = attachment.OriginTemp
		parts := []store.ContentPart{store.AttachmentPart(file)}
		blocks, err := e.localPrompt("acp", parts, &store.LocalAgentState{EmbeddedContext: true})
		want := "File tool scope: temp\nFile tool path: attachments/" + filepath.Base(file.AttachmentKey)
		checkReference := func(b acp.Content) {
			t.Helper()
			if b.Type != "text" || !strings.Contains(b.Text, want) || !strings.Contains(b.Text, tool.FileSlice) ||
				strings.Contains(b.Text, tool.AttachmentExport) || strings.Contains(b.Text, home) {
				t.Fatalf("expected direct access to the pasted original: %+v", b)
			}
		}
		if err != nil || len(blocks) != 2 || blocks[1].Type != "resource" || blocks[1].Resource.(map[string]string)["text"] != text {
			t.Fatalf("embedded paste: %+v, %v", blocks, err)
		}
		checkReference(blocks[0])
		hint := blocks[0].Text
		blocks, err = e.localPrompt("acp", parts, &store.LocalAgentState{})
		if err != nil || len(blocks) != 1 || !strings.Contains(blocks[0].Text, file.AttachmentKey) {
			t.Fatalf("paste reference: %+v, %v", blocks, err)
		}
		checkReference(blocks[0])
		input, err := e.codexInput("acp", parts)
		if err != nil || len(input) != 2 || input[0].Text != hint || input[1].Text != "pudding-attachment:///"+file.AttachmentKey+"\n"+text {
			t.Fatalf("Codex paste: %+v, %v", input, err)
		}
		parts[0].Origin = attachment.OriginUpload
		if _, err := e.localPrompt("acp", parts, &store.LocalAgentState{}); err == nil {
			t.Fatal("ordinary uploads must not resolve draft keys")
		}
	})
	t.Run("directory and project references", func(t *testing.T) {
		folder := store.LocalFolder{ID: "folder", Name: "Shared", Path: filepath.Join(home, "shared folder"), Origin: "picker"}
		reference := store.ProjectReference{ID: "ref", Name: "main.go", Path: "main.go", SourcePath: filepath.Join(home, "main.go"), RootID: "root", Kind: "file", StartLine: 3, StartColumn: 1, EndLine: 5, EndColumn: 4}
		blocks, err := e.localPrompt("acp", []store.ContentPart{store.LocalFolderPart(folder), store.ProjectReferencePart(reference)}, &store.LocalAgentState{})
		if err != nil || len(blocks) != 2 {
			t.Fatalf("reference inputs: %+v %v", blocks, err)
		}
		_, folders, _ := strings.Cut(blocks[0].Text, "\n")
		folders, _, _ = strings.Cut(folders, "\n")
		_, references, _ := strings.Cut(blocks[1].Text, "\n")
		references, _, _ = strings.Cut(references, "\n")
		var folderData struct{ Folders []store.LocalFolder }
		var referenceData struct{ References []store.ProjectReference }
		if json.Unmarshal([]byte(folders), &folderData) != nil || len(folderData.Folders) != 1 || folderData.Folders[0] != folder {
			t.Fatalf("directory identity or path lost: %s", blocks[0].Text)
		}
		if json.Unmarshal([]byte(references), &referenceData) != nil || len(referenceData.References) != 1 || referenceData.References[0] != reference {
			t.Fatalf("project reference identity, path or selection lost: %s", blocks[1].Text)
		}
	})
	for _, tc := range []struct {
		name, mime, data, wantType string
		capabilities               store.LocalAgentState
	}{
		{"report.pdf", "application/pdf", "%PDF-1.4\nPDF fixture", "text", store.LocalAgentState{EmbeddedContext: true}},
		{"recording.wav", "audio/wav", "RIFF fixture", "text", store.LocalAgentState{}},
		{"image.png", "image/png", "image fixture", "text", store.LocalAgentState{}},
		{"inline.png", "image/png", "image fixture", "image", store.LocalAgentState{Image: true}},
		{"notes.txt", "text/plain", "attachment text", "resource", store.LocalAgentState{EmbeddedContext: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := attachment.NewService(home).StoreReader("acp", tc.name, tc.mime, strings.NewReader(tc.data))
			if err != nil {
				t.Fatal(err)
			}
			part := store.AttachmentPart(file)
			blocks, err := e.localPrompt("acp", []store.ContentPart{part}, &tc.capabilities)
			wantCount := 1
			if tc.wantType != "text" {
				wantCount++ // The read-only reference precedes the native part.
			}
			if err != nil || len(blocks) != wantCount || blocks[wantCount-1].Type != tc.wantType {
				t.Fatalf("attachment input: %+v, %v", blocks, err)
			}
			if blocks[0].Type != "text" || !strings.Contains(blocks[0].Text, "File tool scope: temp\nFile tool path: attachments/"+file.AttachmentKey) || strings.Contains(blocks[0].Text, home) {
				t.Fatalf("missing or unsafe read-only reference: %+v", blocks[0])
			}
			if tc.wantType == "text" {
				for _, want := range []string{file.Name, file.MIME, file.AttachmentKey, "builtin_attachment_export", "scope=temp"} {
					if !strings.Contains(blocks[0].Text, want) {
						t.Fatalf("missing usable attachment reference %q: %s", want, blocks[0].Text)
					}
				}
				if strings.Contains(blocks[0].Text, tc.data) || strings.Contains(blocks[0].Text, home) {
					t.Fatalf("fallback exposed binary content or private storage path: %s", blocks[0].Text)
				}
			}
			if err := attachment.NewService(home).Delete("acp", file.AttachmentKey); err != nil {
				t.Fatal(err)
			}
			if _, err := e.localPrompt("acp", []store.ContentPart{part}, &tc.capabilities); err == nil {
				t.Fatal("missing attachment must still fail instead of sending an unusable reference")
			}
		})
	}
}

func TestLocalAgentPuddyContext(t *testing.T) {
	ctx := context.Background()
	eng, db, _ := newCollaborationEngine(t, mock.New())
	p, err := db.OpenAssistant(ctx, "小布", acp.Provider, "fixture", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := p.Assistant.SessionID
	if _, err := db.SaveAssistant(ctx, store.SaveAssistantInput{ExpectedRevision: &p.Assistant.Revision, Name: "小星", UserName: "杨同学", Appearance: p.Assistant.Appearance, CommunicationPreference: "先给结论"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateChildSession(ctx, sid, &store.Session{ID: "child", Provider: acp.Provider, Model: "fixture"}); err != nil {
		t.Fatal(err)
	}
	const question = "杭州周末可以做些什么？"
	for _, test := range []struct{ name, id string }{{"Puddy", sid}, {"child", "child"}, {"ordinary", "root"}} {
		t.Run(test.name, func(t *testing.T) {
			turnID := test.id + "-turn"
			if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: test.id, TurnID: turnID, ClientMessageID: test.id + "-client", UserMessageID: test.id + "-msg", UserText: question}); err != nil {
				t.Fatal(err)
			}
			if test.id == sid {
				for _, fact := range []string{"用户居住在杭州", "用户喜欢咖啡"} {
					if _, err := db.SaveAssistantMemory(ctx, sid, store.AssistantMemoryWrite{Content: fact, SourceTurnID: turnID}); err != nil {
						t.Fatal(err)
					}
				}
			}
			input, _, err := eng.localTurnInput(ctx, test.id, turnID, true)
			if err != nil {
				t.Fatal(err)
			}
			agy, err := eng.localPrompt(test.id, input, &store.LocalAgentState{})
			if err != nil {
				t.Fatal(err)
			}
			codex, err := eng.codexInput(test.id, input)
			if err != nil {
				t.Fatal(err)
			}
			var agyText, codexText []string
			for _, b := range agy {
				agyText = append(agyText, b.Text)
			}
			for _, b := range codex {
				codexText = append(codexText, b.Text)
			}
			for name, blocks := range map[string][]string{"agy": agyText, "codex": codexText} {
				wire := strings.Join(blocks, "\n")
				if !strings.HasSuffix(wire, question) || strings.Contains(wire, "用户喜欢咖啡") {
					t.Errorf("%s lost the current request or included an unrelated memory", name)
				}
				for _, marker := range []string{"小星", "杨同学", "先给结论", "用户居住在杭州", tool.AssistantTaskDispatch} {
					if strings.Contains(wire, marker) != (test.id == sid) {
						t.Errorf("%s: incorrect scope for %q", name, marker)
					}
				}
			}
			turn, err := db.GetConversationTurn(ctx, test.id, turnID)
			if err != nil || len(turn.Messages) != 1 || store.TextFromParts(turn.Messages[0].Parts) != question {
				t.Fatalf("stored user message changed: %+v, %v", turn, err)
			}
		})
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: sid + "-turn", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	p, err = db.GetAssistant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveAssistant(ctx, store.SaveAssistantInput{ExpectedRevision: &p.Assistant.Revision, Name: "小月", Appearance: p.Assistant.Appearance}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "resume", ClientMessageID: "again", UserMessageID: "q", UserText: "咖啡"}); err != nil {
		t.Fatal(err)
	}
	input, _, err := eng.localTurnInput(ctx, sid, "resume", false)
	got := store.TextFromParts(input)
	if err != nil || !strings.Contains(got, "小月") || !strings.Contains(got, "用户喜欢咖啡") {
		t.Fatalf("resumed Puddy lost its current profile or memory: %v", err)
	}
	for _, stale := range []string{"小星", "杨同学", "先给结论", "用户居住在杭州", tool.AssistantTaskDispatch} {
		if strings.Contains(got, stale) {
			t.Errorf("resumed Puddy repeated %q", stale)
		}
	}
}

func TestLocalAgentRepeatedRetryPreservesRequest(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	eng.attachmentHome = t.TempDir()
	image, err := attachment.NewService(eng.attachmentHome).StoreReader("root", "example.png", "image/png", strings.NewReader("image"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "original", ClientMessageID: "request", UserMessageID: "message", UserText: "describe the image", UserParts: []store.ContentPart{store.AttachmentPart(image)}}); err != nil {
		t.Fatal(err)
	}
	// A saved handoff from before the tool rename must still reach the planner.
	const saved = `{"status":"completed","summary":"inspected image"}`
	if _, err := st.AppendTurnOutput(ctx, store.AppendTurnOutputInput{TurnID: "original", Parts: []store.ContentPart{
		{Type: store.ContentPartToolUse, Name: "builtin_exit_plan_mode", CallID: "old", Args: json.RawMessage(`{"plan":"Inspect image"}`)},
		{Type: store.ContentPartToolResult, Name: "builtin_exit_plan_mode", CallID: "old", Ok: true, Content: saved},
	}}); err != nil {
		t.Fatal(err)
	}
	previous := "original"
	for _, attempt := range []string{"first retry", "second retry"} {
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: previous, Status: store.TurnFailed}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.BeginSystemTurn(ctx, store.BeginSystemTurnInput{SessionID: "root", TurnID: attempt, ClientMessageID: attempt + " input", SystemMessageID: attempt + " message", RetryOfTurnID: previous, Text: attempt}); err != nil {
			t.Fatal(err)
		}
		if attempt == "first retry" {
			if _, err := st.AppendTurnSteer(ctx, store.AppendTurnSteerInput{SessionID: "root", TurnID: attempt, UserMessageID: "detail", ClientMessageID: "clarification", UserText: "focus on the bicycle"}); err != nil {
				t.Fatal(err)
			}
		}
		previous = attempt
	}
	input, _, err := eng.localTurnInput(ctx, "root", "second retry", false)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := eng.codexInput("root", input)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range blocks {
		if b.Type == "image" {
			got = append(got, b.URL)
		} else {
			got = append(got, b.Text)
		}
	}
	want := []string{
		"second retry", "Original request for this retry (inspect saved results before repeating actions):",
		contextbuilder.AttachmentFileReference(store.AttachmentPart(image)), "data:image/png;base64,aW1hZ2U=",
		"describe the image", "Saved execution receipt for this retry:\n" + saved, "focus on the bicycle",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("retry input: got %q, want %q", got, want)
	}
}

func TestLocalAgentFormAnswer(t *testing.T) {
	eng := &Engine{}
	form := store.ContentPart{Type: store.ContentPartFormResult, Title: "Choose a colour", Schema: json.RawMessage(`{"fields":[]}`), Result: json.RawMessage(`{"colour":"blue"}`)}
	parts := store.UserInputParts("Use blue", []store.ContentPart{form})
	blocks, err := eng.codexInput("child", parts)
	if err != nil || len(blocks) != 1 || blocks[0].Type != "text" || blocks[0].Text != "Use blue" {
		t.Fatalf("model did not receive the displayed answer: %+v, %v", blocks, err)
	}
}

func buildLocalAgentFixture(t *testing.T) string {
	t.Helper()
	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	if output, err := exec.Command("go", "build", "-o", binary, "./testdata/acp").CombinedOutput(); err != nil {
		t.Fatalf("build fake ACP: %v: %s", err, output)
	}
	return binary
}

func TestStopClosesLocalAgentsTogether(t *testing.T) {
	e, db, _ := newCodexFixtureEngine(t)
	e.localAgentPaths = []string{buildLocalAgentFixture(t)}
	ctx := WithRequestSource(t.Context(), "desktop")
	// Idle agents should each receive EOF even while another agent holds
	// its prompt lock. A single shared kill timer alone cannot ensure that.
	idle := []string{"idle-one", "idle-two"}
	for _, id := range idle {
		if err := db.CreateSession(ctx, &store.Session{ID: id, Provider: acp.Provider, Model: "flash"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Submit(ctx, SubmitInput{SessionID: id, ClientMessageID: "first", Text: "slow-exit"}); err != nil {
			t.Fatal(err)
		}
	}
	e.Wait()

	turns := map[string]string{}
	for _, session := range []*store.Session{
		{ID: "acp-one", Provider: acp.Provider, Model: "flash"},
		{ID: "acp-two", Provider: acp.Provider, Model: "flash"},
		{ID: "codex", Provider: codexaccount.Provider, Model: "fixture-model", ApprovalMode: store.ApprovalAsk},
	} {
		if err := db.CreateSession(ctx, session); err != nil {
			t.Fatal(err)
		}
		events, unsubscribe := e.hub.Subscribe(session.ID)
		defer unsubscribe()
		res, err := e.Submit(ctx, SubmitInput{SessionID: session.ID, ClientMessageID: "first", Text: "ignore-shutdown"})
		if err != nil {
			t.Fatal(err)
		}
		waitTurnDelta(t, events, res.TurnID)
		turns[session.ID] = res.TurnID
	}
	acpOne, acpTwo := e.localRuntime("acp-one", acp.Provider).client, e.localRuntime("acp-two", acp.Provider).client
	codex := e.codexRuntime("codex").client
	start := time.Now()
	e.Stop()
	e.Wait()
	elapsed := time.Since(start)
	t.Logf("stopping two idle agents, three busy agents and a descendant took %s", elapsed)
	if elapsed >= 2*time.Second {
		t.Fatal("exceeded shutdown budget")
	}
	for _, id := range idle {
		if _, err := os.Stat(filepath.Join(e.localWorkspace(id), "stdin-closed")); err != nil {
			t.Fatalf("%s did not receive EOF before forced termination: %v", id, err)
		}
	}
	if acpOne.Alive() || acpTwo.Alive() || codex.Alive() {
		t.Fatal("Stop returned before reaping all local agents")
	}
	for sid, id := range turns {
		turn, err := db.GetConversationTurn(ctx, sid, id)
		if err != nil || turn.Status != store.TurnCancelled {
			t.Fatalf("%s turn: %+v, %v", sid, turn, err)
		}
	}
}

func saveTestACP(t *testing.T, db *storetest.Store, binary string) string {
	t.Helper()
	custom, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Test ACP", Command: binary, Args: []string{"--acp"}, Enabled: true})
	if err != nil || !strings.HasPrefix(custom.ID, "local_agent:acp_") {
		t.Fatalf("save custom ACP: %+v %v", custom, err)
	}
	return custom.ID
}

func useQoderFixture(t *testing.T, db *storetest.Store, binary string) {
	for _, a := range []acp.Agent{acp.Qoder, acp.QoderCN} {
		if _, err := db.SaveAgent("", config.AgentProfile{DisplayName: a.Name, Command: a.Programs[0], Args: a.Args, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(binary, filepath.Join(bin, "qodercli"+filepath.Ext(binary))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", bin)
	t.Setenv(acp.HostedProcessEnv, "")
}

func configureTestAgy(t *testing.T, db *storetest.Store) {
	t.Helper()
	if _, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Antigravity", Command: "agy", Args: []string{"acp"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
}

func TestLocalAgentMigration(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	for _, scenario := range []string{"new", "codex", "threshold", "inherit", "archived", "approval", "execution", "native"} {
		t.Run(scenario, func(t *testing.T) {
			db := storetest.New(t)
			session := &store.Session{ID: "legacy", Provider: "api", Model: "old"}
			switch scenario {
			case "threshold", "inherit":
				home := t.TempDir()
				db.Manager = config.NewManager(home)
				if err := db.Prepare(); err != nil {
					t.Fatal(err)
				}
				legacy := "75%"
				if scenario == "inherit" {
					legacy = ""
				}
				raw := fmt.Sprintf("version: 1\ncompact:\n  auto_threshold_percent: 65\n  agy_auto_compact_override: %q\n", legacy)
				if err := os.WriteFile(filepath.Join(home, "config", "settings.yaml"), []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
			case "archived":
				session.Provider = acp.Provider
			case "codex":
				session.Provider = codexaccount.Provider
			case "execution":
				session.ExecutionModel = &store.ExecutionModel{Provider: acp.Provider, Model: "worker"}
			case "approval":
				session.ApprovalModel = &store.ApprovalModel{Enabled: true, Provider: acp.Provider, Model: "review"}
			}
			if err := db.CreateSession(ctx, session); err != nil {
				t.Fatal(err)
			}
			if scenario == "archived" {
				if _, err := db.ArchiveSession(ctx, session.ID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "native" {
				if err := db.PutLocalAgentState(ctx, &store.LocalAgentState{SessionID: session.ID, Provider: acp.Provider, AgentSessionID: "native-id"}); err != nil {
					t.Fatal(err)
				}
			}
			prepare := func() []config.AgentProfile {
				t.Helper()
				if err := db.PrepareAgents(ctx, db.HasAgentUsage); err != nil {
					t.Fatal(err)
				}
				profiles, err := db.ListAgents()
				if err != nil {
					t.Fatal(err)
				}
				return profiles
			}
			profiles := prepare()
			if scenario == "new" || scenario == "codex" {
				if len(profiles) != 0 {
					t.Fatalf("unexpected ACP profile: %+v", profiles)
				}
				original, err := db.GetSession(ctx, session.ID)
				if err != nil || original.Provider != session.Provider || original.Model != session.Model {
					t.Fatalf("original selection changed: %+v %v", original, err)
				}
				return
			}
			if len(profiles) != 1 || profiles[0].ID != acp.Provider || !profiles[0].Enabled || profiles[0].Command != "agy" {
				t.Fatalf("unexpected migration: %+v", profiles)
			}
			wantOverride := "80%"
			if scenario == "threshold" || scenario == "inherit" {
				wantOverride = "75%"
				if scenario == "inherit" {
					wantOverride = ""
				}
				settings, err := db.Settings(ctx)
				if err != nil || settings[config.SettingCompactAutoThresholdPercent] != "65" {
					t.Fatal("API threshold changed", settings, err)
				}
			}
			if v, ok := profiles[0].Env[config.AgyCompactEnv]; v != wantOverride || ok != (wantOverride != "") {
				t.Fatalf("threshold: want %q, got %+v", wantOverride, profiles[0])
			}
			profiles[0].Enabled = false
			if _, err := db.SaveAgent(acp.Provider, profiles[0]); err != nil {
				t.Fatal(err)
			}
			if next := prepare(); len(next) != 1 || next[0].Enabled {
				t.Fatal("disabled profile was re-enabled")
			}
			if err := db.DeleteAgent(acp.Provider); err != nil {
				t.Fatal(err)
			}
			if len(prepare()) != 0 {
				t.Fatal("deleted profile was recreated")
			}
			all, err := db.ListSessions(ctx, store.SessionListOptions{Scope: store.SessionListAll})
			if err != nil || len(all) != 1 || all[0].ID != session.ID {
				t.Fatalf("missing session: %+v %v", all, err)
			}
			after := all[0]
			if after.Provider != session.Provider || after.Model != session.Model || (scenario == "archived" && after.ArchivedAt == nil) ||
				!reflect.DeepEqual(after.ExecutionModel, session.ExecutionModel) || !reflect.DeepEqual(after.ApprovalModel, session.ApprovalModel) {
				t.Fatalf("session changed: %+v %v", after, err)
			}
			if scenario == "native" {
				state, err := db.GetLocalAgentState(ctx, session.ID, acp.Provider, "")
				if err != nil || state.AgentSessionID != "native-id" {
					t.Fatalf("lost native state: %+v %v", state, err)
				}
			}
		})
	}
}

func TestLocalAgentQoder(t *testing.T) {
	binary := buildLocalAgentFixture(t)
	ctx := WithRequestSource(context.Background(), "desktop")
	db := storetest.New(t)
	useQoderFixture(t, db, binary)
	e := New(db, event.NewHub(), registry.Static(mock.New()), db, WithAttachmentHome(t.TempDir()))
	e.localAgentPaths = []string{binary}
	t.Cleanup(func() { e.Stop(); e.Wait() })
	log := filepath.Join(t.TempDir(), "calls")
	t.Setenv("PUDDING_TEST_ACP_RPC_LOG", log)
	if _, err := e.ACPCatalog(AllowRemoteConversation(context.Background()), acp.QoderProvider, "pro"); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("remote catalog: %v", err)
	}
	if _, err := e.ACPCatalog(ctx, "local_agent:unknown", ""); !errors.Is(err, ErrLocalAgent) {
		t.Fatalf("unregistered agent: %v", err)
	}
	// Having the international CLI must not silently enable a CN account.
	missing, err := e.ACPCatalog(ctx, acp.QoderCNProvider, "")
	if err != nil || missing.Status != "not_installed" {
		t.Fatalf("unexpected CN fallback: %+v %v", missing, err)
	}
	if err := os.Link(binary, filepath.Join(os.Getenv("PATH"), "qoderclicn"+filepath.Ext(binary))); err != nil {
		t.Fatal(err)
	}
	catalog, err := e.ACPCatalog(ctx, acp.QoderProvider, "")
	if err != nil || catalog.CurrentModelID != "flash" || catalog.SessionRestore != "resume" || !catalog.Image || catalog.Audio || len(catalog.Models) != 2 || catalog.Models[0].DisplayName != "Quick" || len(catalog.Models[0].ReasoningOptions) != 0 || catalog.Models[0].CanPlan || catalog.Models[1].CanExecute {
		t.Fatalf("%+v %v", catalog, err)
	}
	selected, err := e.ACPCatalog(ctx, acp.QoderCNProvider, "pro")
	if err != nil || selected.CurrentModelID != "pro" || len(selected.Models) != 2 || len(selected.Models[1].ReasoningOptions) != 2 {
		t.Fatalf("CN model probe: %+v %v", selected, err)
	}
	raw, err := os.ReadFile(log)
	if err != nil || strings.Contains(string(raw), "session/prompt") || strings.Contains(string(raw), "session/set_config_option") || !strings.Contains(string(raw), "session/delete") {
		t.Fatalf("catalog lifecycle: %s %v", raw, err)
	}
	customProbe := acp.Agent{Provider: "local_agent:acp_test", Programs: []string{binary}, Args: []string{"acp"}}
	selected, err = e.probeAgent(ctx, customProbe, "pro")
	if err != nil || selected.CurrentModelID != "pro" || len(selected.Models) != 2 || len(selected.Models[1].ReasoningOptions) != 3 || len(selected.Models[0].ReasoningOptions) != 0 {
		t.Fatalf("standard ACP model probe: %+v %v", selected, err)
	}
	const sid = "peer"
	if err := db.CreateSession(ctx, &store.Session{ID: sid, Provider: acp.QoderProvider, Model: "pro", ApprovalMode: store.ApprovalFull}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(AllowRemoteConversation(context.Background()), SubmitInput{SessionID: sid, ClientMessageID: "remote", Text: "no"}); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("remote submit: %v", err)
	}
	e.SetLocalHostEndpoint("http://127.0.0.1:1234/local-agent-mcp")
	custom, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Custom CLI", Command: binary, Args: []string{"--acp"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	remote := WithRequestSource(ctx, "remote")
	if _, err := e.ACPCatalog(remote, custom.ID, ""); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("desktop route admitted raw remote source: %v", err)
	}
	assistant, err := db.OpenAssistant(ctx, "Puddy", "api", "planner", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	puddy := &store.Session{ID: assistant.Assistant.SessionID, ExecutionModel: &store.ExecutionModel{Provider: acp.QoderProvider, Model: "pro"}}
	if _, err := e.localExecutionSnapshot(AllowRemoteConversation(remote), puddy); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("remote Puddy handoff to local executor: %v", err)
	}
	for _, id := range []string{acp.QoderProvider, acp.QoderCNProvider, custom.ID} {
		eligible := acp.SupportsReadOnlyProjects()
		list, err := e.ACPCatalog(ctx, id, "")
		if err != nil || len(list.Models) == 0 || list.Models[0].CanPlan != eligible || list.Models[0].CanExecute != eligible {
			t.Fatalf("ACP handoff capabilities for %s: %+v %v", id, list, err)
		}
		for _, executing := range []bool{false, true} {
			_, err := e.hostedAdapter(ctx, id, "pro", executing)
			if eligible && err != nil || !eligible && !errors.Is(err, ErrProviderConfig) {
				t.Fatalf("ACP handoff %s executing=%t: %v", id, executing, err)
			}
			if _, err := e.hostedAdapter(remote, id, "pro", executing); !errors.Is(err, ErrLocalAgentDesktop) {
				t.Fatalf("raw remote ACP %s executing=%t: %v", id, executing, err)
			}
			_, err = e.hostedAdapter(AllowRemoteConversation(remote), id, "pro", executing)
			if eligible && err != nil || !eligible && !errors.Is(err, ErrProviderConfig) {
				t.Fatalf("paired ACP %s executing=%t: %v", id, executing, err)
			}
		}
	}
	send := func(providerID, model, text string) string {
		t.Helper()
		if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{Provider: &providerID, Model: &model}); err != nil {
			t.Fatal(err)
		}
		out, err := e.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: text, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = e.WaitSession(waitCtx, sid)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		turn, err := db.GetConversationTurn(ctx, sid, out.TurnID)
		if err != nil || turn.Status != store.TurnCompleted {
			t.Fatalf("turn: %+v %v", turn, err)
		}
		var output string
		for _, m := range turn.Messages {
			if m.Role == store.RoleAssistant {
				output += store.TextFromParts(m.Parts)
			}
		}
		if !strings.Contains(output, model+"/high:") || !strings.Contains(output, text) {
			t.Fatalf("wrong selection %s: %s", providerID, output)
		}
		state, err := db.GetLocalAgentState(ctx, sid, providerID, "")
		if err != nil || state.LastTurnID != out.TurnID || state.AgentSessionID == "" || !state.Image || state.ContextUsed != 123 {
			t.Fatalf("state: %+v %v", state, err)
		}
		if state.CWD != filepath.Join(e.attachmentHome, "workspaces", sid) {
			t.Fatalf("%s uses unexpected cwd %s", providerID, state.CWD)
		}
		want := map[string]string{acp.QoderProvider: "qodercli", acp.QoderCNProvider: "qoderclicn"}[providerID]
		if want != "" && filepath.Base(state.Executable) != want+filepath.Ext(binary) {
			t.Fatalf("unexpected executable for %s: %s", providerID, state.Executable)
		}
		return state.AgentSessionID
	}
	customSession := send(custom.ID, "flash", "custom")
	custom.DisplayName = "Renamed"
	if _, err := db.SaveAgent(custom.ID, custom); err != nil {
		t.Fatal(err)
	}
	if customSession != send(custom.ID, "pro", "custom again") {
		t.Fatal("lost custom session on rename")
	}
	custom.Enabled = false
	if _, err := db.SaveAgent(custom.ID, custom); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "disabled", Text: "disabled"}); !errors.Is(err, ErrLocalAgent) {
		t.Fatalf("disabled profile: %v", err)
	}
	first := send(acp.QoderProvider, "pro", "first")
	agy := send(acp.Provider, "flash", "second")
	cn := send(acp.QoderCNProvider, "flash", "cn")
	if first == agy || first == cn || first != send(acp.QoderProvider, "flash", "third") {
		t.Fatal("agent contexts were mixed")
	}
	e.closeLocalAgents(sid)
	if first != send(acp.QoderProvider, "pro", "fourth") || cn != send(acp.QoderCNProvider, "pro", "cn-resume") {
		t.Fatal("lost Qoder context")
	}

	// Even in full access mode, an unknown native ACP prompt waits for an
	// explicit option. Stopping while it waits must clear the approval.
	for _, choice := range []string{"allow-this", "deny-this", "stop"} {
		out, err := e.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: choice, Text: "permission-test"})
		if err != nil {
			t.Fatal(err)
		}
		approval := waitAssistantTaskApproval(t, e, sid)
		if approval.TurnID != out.TurnID || approval.Kind != ApprovalKindAgentPermission || approval.Title != "Qoder CN" {
			t.Fatalf("unexpected ACP permission: %+v", approval)
		}
		if choice == "stop" {
			err = e.Cancel(sid)
		} else {
			_, err = e.ResolveLocalPermission(ctx, sid, approval.ID, choice)
		}
		if err != nil {
			t.Fatal(err)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = e.WaitSession(waitCtx, sid)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		saved, err := db.GetConversationTurn(ctx, sid, out.TurnID)
		if err != nil || len(e.PendingApprovals(sid)) != 0 {
			t.Fatalf("pending ACP approval after %s: %v", choice, err)
		}
		if choice == "stop" {
			if saved.Status != store.TurnCancelled {
				t.Fatalf("stop: %s", saved.Status)
			}
			continue
		}
		var response string
		for _, m := range saved.Messages {
			if m.Role == store.RoleAssistant {
				response += store.TextFromParts(m.Parts)
			}
		}
		if saved.Status != store.TurnCompleted || !strings.Contains(response, `"optionId":"`+choice+`"`) {
			t.Fatalf("permission %s: %s %s", choice, saved.Status, response)
		}
	}
	e.closeLocalAgents(sid)
	if cn != send(acp.QoderCNProvider, "flash", "after-stop") {
		t.Fatal("lost conversation after stopping")
	}
}

func TestLocalAgentConversation(t *testing.T) {
	binary := buildLocalAgentFixture(t)
	ctx := WithRequestSource(context.Background(), "desktop")
	ms := storetest.New(t)
	home := t.TempDir()
	hub := event.NewHub()
	makeEngine := func() *Engine {
		e := New(ms, hub, registry.Static(mock.New()), ms, WithAttachmentHome(home))
		e.localAgentPaths = []string{filepath.Join(t.TempDir(), "missing-agy"), binary}
		return e
	}
	e := makeEngine()
	defer func() { e.Stop(); e.Wait() }()
	if err := ms.CreateSession(ctx, &store.Session{ID: "acp", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	submit := func(id, text string) *SubmitResult {
		t.Helper()
		out, err := e.Submit(ctx, SubmitInput{SessionID: "acp", ClientMessageID: id, Text: text, ReasoningEffort: "low"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	checkTurn := func(id string, status store.TurnStatus, contains string) {
		t.Helper()
		turn, err := ms.GetConversationTurn(ctx, "acp", id)
		if err != nil {
			t.Fatal(err)
		}
		if turn.Status != status {
			t.Fatalf("turn status %s: %s", turn.Status, turn.Error)
		}
		var text strings.Builder
		for _, m := range turn.Messages {
			for _, p := range m.Parts {
				text.WriteString(p.Text)
			}
		}
		if !strings.Contains(text.String(), contains) {
			t.Fatalf("missing %q: %s", contains, text.String())
		}
	}
	assistantText := func(id string) string {
		t.Helper()
		turn, err := ms.GetConversationTurn(ctx, "acp", id)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for _, m := range turn.Messages {
			if m.Role == store.RoleAssistant {
				text.WriteString(store.TextFromParts(m.Parts))
			}
		}
		return text.String()
	}
	first := submit("first", "hello")
	e.Wait()
	checkTurn(first.TurnID, store.TurnCompleted, "flash/low: hello")
	state, err := ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if err != nil {
		t.Fatal(err)
	}
	originalID := state.AgentSessionID
	// Catalog discovery must not touch the active ACP session or execute prompts.
	catalog, err := e.LocalAgentCatalog(ctx)
	if err != nil || catalog.Status != "ready" || len(catalog.Models) != 2 || !catalog.Image || catalog.Audio {
		t.Fatalf("catalog: %+v %v", catalog, err)
	}
	if len(catalog.Models[0].ReasoningOptions) != 2 || len(catalog.Models[1].ReasoningOptions) != 3 || catalog.Models[0].DefaultReasoning != "high" {
		t.Fatalf("model-specific options: %+v", catalog.Models)
	}
	unchanged, _ := ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if !reflect.DeepEqual(unchanged, state) {
		t.Fatal("catalog changed active conversation")
	}
	entries, _ := os.ReadDir(filepath.Join(home, "local-agents"))
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "catalog-") {
			t.Fatal("catalog directory leaked")
		}
	}
	if _, err := e.LocalAgentCatalog(WithRequestSource(ctx, "remote")); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("remote catalog: %v", err)
	}
	paths := e.localAgentPaths
	e.localAgentPaths = []string{}
	missing, err := e.LocalAgentCatalog(ctx)
	if err != nil || missing.Status != "not_installed" || len(missing.Models) != 0 {
		t.Fatalf("missing CLI: %+v %v", missing, err)
	}
	e.localAgentPaths = []string{"/does/not/exist"}
	if _, err := e.LocalAgentCatalog(ctx); err == nil {
		t.Fatal("startup error disguised as an empty catalog")
	}
	e.localAgentPaths = paths
	session, _ := ms.GetSession(ctx, "acp")
	if session.Provider != acp.Provider || session.Title == "" {
		t.Fatalf("session changed or no provisional title: %+v", session)
	}
	usage, err := e.SessionUsage(ctx, "acp")
	if err != nil || usage.ContextWindow != 10000 || usage.ContextEstimatedTokens != 123 || usage.RequestCount != 1 || usage.LastPromptTokens != 20 || usage.LastOutputTokens != 10 {
		t.Fatalf("usage: %+v %v", usage, err)
	}
	if usage.ContextUsedTokens == nil || *usage.ContextUsedTokens != 123 {
		t.Fatalf("context must use agent occupancy instead of turn totals: %+v", usage)
	}
	wantTurnUsage := store.TurnTokenUsage{InputUncachedTokens: 20, OutputContentTokens: 7, OutputReasoningTokens: 3}
	if usage.ContextSource != "agent" || usage.LastUsageScope != "turn" || usage.LastTurnUsage == nil || *usage.LastTurnUsage != wantTurnUsage || usage.CumulativeTotalTokens != 30 {
		t.Fatalf("expected agent context and turn totals: %+v", usage)
	}
	if _, err = e.GenerateCommitMessage(ctx, acp.Provider, "not-listed", "", "diff", "en"); !errors.Is(err, ErrNoModel) {
		t.Fatalf("unavailable commit model: %v", err)
	}
	// A visible widget/browser accompanies ordinary follow-up messages. Keep
	// the structured canonical context and send its neutral text to ACP.
	for _, ui := range []store.ContentPart{
		{Type: store.ContentPartUIContext, Surface: "studio", Resource: "studio_item", CallID: "widget_todo", Name: "Todo", ResourceKind: "widget"},
		{Type: store.ContentPartUIContext, Surface: "browser", Resource: "browser_tab", CallID: "tab_1", URL: "https://example.com/", SelectionText: "selected browser text", ResourceKind: "webview"},
	} {
		out, err := e.Submit(ctx, SubmitInput{SessionID: "acp", ClientMessageID: "ui-" + ui.Surface,
			Parts: []store.ContentPart{{Type: store.ContentPartText, Text: "continue with the visible item"}, ui}})
		if err != nil {
			t.Fatalf("%s UI context rejected: %v", ui.Surface, err)
		}
		e.Wait()
		turn, err := ms.GetConversationTurn(ctx, "acp", out.TurnID)
		if err != nil || turn.Status != store.TurnCompleted {
			t.Fatalf("UI context turn: %+v, %v", turn, err)
		}
		var response strings.Builder
		saved := false
		for _, message := range turn.Messages {
			if message.Role == store.RoleAssistant {
				response.WriteString(store.TextFromParts(message.Parts))
			}
			if message.Role == store.RoleUser {
				for _, part := range message.Parts {
					if part.Type == store.ContentPartUIContext && part.CallID == ui.CallID && part.Surface == ui.Surface && part.SelectionText == ui.SelectionText {
						saved = true
					}
				}
			}
		}
		_, payload, found := strings.Cut(response.String(), "<ui-context>")
		payload, _, closed := strings.Cut(payload, "</ui-context>")
		var got map[string]string
		if !saved || !found || !closed || json.Unmarshal([]byte(payload), &got) != nil ||
			got["surface"] != ui.Surface || got["resource"] != ui.Resource || got["id"] != ui.CallID ||
			got["kind"] != ui.ResourceKind || got["name"] != ui.Name || got["url"] != ui.URL || got["selectionText"] != ui.SelectionText {
			t.Fatalf("UI context lost between Submit, ACP prompt and history: saved=%v response=%q", saved, response.String())
		}
	}
	// Deduplication precedes CLI preparation, even when the old binary disappears.
	e.closeLocalAgents("acp")
	e.localAgentPaths = []string{"/does/not/exist"}
	duplicate := submit("first", "different text")
	if !duplicate.Duplicate || duplicate.TurnID != first.TurnID {
		t.Fatalf("duplicate: %+v", duplicate)
	}
	failedStart := submit("failed-start", "Remember STARTUP_HISTORY_481")
	e.Wait()
	checkTurn(failedStart.TurnID, store.TurnFailed, "STARTUP_HISTORY_481")
	turn, queued, err := ms.LookupSubmission(ctx, "acp", "failed-start")
	if err != nil || turn == nil || turn.ID != failedStart.TurnID || queued != nil {
		t.Fatal("preparation failure lost the accepted input")
	}
	e.localAgentPaths = []string{binary}
	// Resume/load replays must not enter Pudding history; configuration is reapplied.
	if err = os.WriteFile(filepath.Join(state.CWD, "load-only"), []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	e.Stop()
	e.Wait()
	// The agent still has the guides delivered before the daemon restart.
	saved, err := ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if err != nil {
		t.Fatal(err)
	}
	saved.GuideDigests = map[string]string{"plugin_skill:sample": "delivered-version"}
	if err := ms.PutLocalAgentState(ctx, saved); err != nil {
		t.Fatal(err)
	}
	e = makeEngine()
	second := submit("second", "again")
	e.Wait()
	checkTurn(second.TurnID, store.TurnCompleted, "again")
	if text := assistantText(second.TurnID); !strings.Contains(text, "STARTUP_HISTORY_481") || !strings.HasSuffix(text, "again") {
		t.Fatalf("new message did not receive failed startup history: %s", text)
	}
	third := submit("third", "only the new request")
	e.Wait()
	if text := assistantText(third.TurnID); strings.Contains(text, "STARTUP_HISTORY_481") || !strings.Contains(text, "flash/low: only the new request") {
		t.Fatalf("acknowledged history sent again: %s", text)
	}
	state, _ = ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if state.AgentSessionID != originalID || !reflect.DeepEqual(state.GuideDigests, saved.GuideDigests) {
		t.Fatal("restoring the agent session lost its identity or delivered guides")
	}
	messages, _ := ms.ListMessages(ctx, "acp", 0)
	for _, m := range messages {
		if strings.Contains(store.TextFromParts(m.Parts), "OLD REPLAY") {
			t.Fatal("replayed history persisted")
		}
	}
	// The next submission queues behind a real pending prompt; stop finalizes
	// that turn before the next prompt starts.
	held := submit("held", "hold")
	next := submit("queued", "next")
	if !next.Queued {
		t.Fatalf("not queued: %+v", next)
	}
	if err = e.Cancel("acp"); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	checkTurn(held.TurnID, store.TurnCancelled, "")
	promoted, _, err := ms.LookupSubmission(ctx, "acp", "queued")
	if err != nil || promoted == nil {
		t.Fatal("queue did not drain")
	}
	checkTurn(promoted.ID, store.TurnCompleted, "next")
	crash := submit("crash", "crash")
	e.Wait()
	checkTurn(crash.TurnID, store.TurnFailed, "crash")
	continued := submit("after-crash", "continue without pressing retry")
	e.Wait()
	checkTurn(continued.TurnID, store.TurnCompleted, "continue without pressing retry")
	if text := assistantText(continued.TurnID); !strings.Contains(text, `"text":"crash"`) {
		t.Fatalf("failed RPC input missing from follow-up context: %s", text)
	}
	crash = submit("crash-for-retry", "crash")
	e.Wait()
	checkTurn(crash.TurnID, store.TurnFailed, "crash")
	retried, err := e.Retry(ctx, "acp", crash.TurnID, "retry-crash")
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	checkTurn(retried.TurnID, store.TurnCompleted, "Original request for this retry")
	after := submit("after", "recovered")
	e.Wait()
	checkTurn(after.TurnID, store.TurnCompleted, "recovered")
	for _, source := range []string{"remote", ""} {
		_, err = e.Submit(WithRequestSource(context.Background(), source), SubmitInput{SessionID: "acp", ClientMessageID: "blocked" + source, Text: "hello"})
		if !errors.Is(err, ErrLocalAgentDesktop) {
			t.Fatalf("source %q accepted: %v", source, err)
		}
	}
	// Configuration failures leave a failed turn, not an unsent draft.
	bad := "invalid"
	_, _ = ms.UpdateSession(ctx, "acp", store.SessionUpdate{Model: &bad})
	badConfig := submit("badmodel", "Remember CONFIG_HISTORY_926")
	e.Wait()
	checkTurn(badConfig.TurnID, store.TurnFailed, "CONFIG_HISTORY_926")
	turn, _, _ = ms.LookupSubmission(ctx, "acp", "badmodel")
	if turn == nil || turn.ID != badConfig.TurnID {
		t.Fatal("bad config lost its user message")
	}
	good := "flash"
	_, _ = ms.UpdateSession(ctx, "acp", store.SessionUpdate{Model: &good})
	configRecovery := submit("after-config", "use the earlier code")
	e.Wait()
	checkTurn(configRecovery.TurnID, store.TurnCompleted, "CONFIG_HISTORY_926")
	if text := assistantText(configRecovery.TurnID); !strings.Contains(text, "CONFIG_HISTORY_926") {
		t.Fatalf("failed configuration input missing from follow-up context: %s", text)
	}
	// Switching through an API provider keeps the original ACP context and
	// bridges only the intervening turns, without modifying canonical user text.
	apiProvider, apiModel := "mock", "mock"
	if err = ms.PutProviderProfile(ctx, &store.ProviderProfile{ID: apiProvider, DisplayName: "Mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: apiModel}}}); err != nil {
		t.Fatal(err)
	}
	_, _ = ms.UpdateSession(ctx, "acp", store.SessionUpdate{Provider: &apiProvider, Model: &apiModel})
	apiTurn := submit("api-interlude", "API_INTERLUDE_573")
	e.Wait()
	checkTurn(apiTurn.TurnID, store.TurnCompleted, "API_INTERLUDE_573")
	acpProvider := acp.Provider
	_, _ = ms.UpdateSession(ctx, "acp", store.SessionUpdate{Provider: &acpProvider, Model: &good})
	back := submit("back-to-acp", "continue here")
	e.Wait()
	checkTurn(back.TurnID, store.TurnCompleted, "continue here")
	backTurn, _ := ms.GetConversationTurn(ctx, "acp", back.TurnID)
	state, _ = ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if state.AgentSessionID != originalID || backTurn.LocalAgentContext != nil || !strings.Contains(assistantText(back.TurnID), "API_INTERLUDE_573") || store.TextFromParts(backTurn.Messages[0].Parts) != "continue here" {
		t.Fatalf("API return replaced context or lost history: %+v", state)
	}
	ack := submit("after-api-bridge", "only this latest request")
	e.Wait()
	if strings.Contains(assistantText(ack.TurnID), "API_INTERLUDE_573") {
		t.Fatal("acknowledged history sent again")
	}

	// Queued sends snapshot CWD/model, but decide context reuse when executed.
	// A failed configuration in the new directory must leave the original
	// conversation and its acknowledgement cursor available to the next turn.
	held = submit("before-directory-change", "hold")
	project := &store.Project{ID: "other", Name: "Other", RootDirs: []string{t.TempDir()}}
	if err = ms.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	_, _ = ms.UpdateSession(ctx, "acp", store.SessionUpdate{Model: &bad, ProjectID: &project.ID})
	failedConfig := submit("new-directory-bad-config", "Remember DIRECTORY_HISTORY_842")
	_, _ = ms.UpdateSession(ctx, "acp", store.SessionUpdate{Model: &good})
	confirmed := submit("new-directory-followup", "continue from recent history")
	if !failedConfig.Queued || !confirmed.Queued {
		t.Fatal("directory changes must queue normally")
	}
	if err = e.Cancel("acp"); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	failedTurn, _, _ := ms.LookupSubmission(ctx, "acp", "new-directory-bad-config")
	confirmedTurn, _, _ := ms.LookupSubmission(ctx, "acp", "new-directory-followup")
	if failedTurn == nil || confirmedTurn == nil {
		t.Fatal("queued directory sends not promoted")
	}
	checkTurn(failedTurn.ID, store.TurnFailed, "DIRECTORY_HISTORY_842")
	checkTurn(confirmedTurn.ID, store.TurnCompleted, "continue from recent history")
	text := assistantText(confirmedTurn.ID)
	if !strings.Contains(text, "DIRECTORY_HISTORY_842") || strings.Contains(text, "only this latest request") {
		t.Fatal("changing directory lost a pending input or replayed acknowledged history")
	}
	state, _ = ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if state.AgentSessionID != originalID || state.CWD != project.RootDirs[0] || state.LastTurnID != confirmedTurn.ID || !reflect.DeepEqual(state.GuideDigests, saved.GuideDigests) {
		t.Fatalf("new directory state: %+v", state)
	}
	if !strings.Contains(text, fmt.Sprintf("%q", state.CWD)) {
		t.Fatal("the restored agent did not receive the new working directory in its prompt")
	}
	log, err := os.ReadFile(filepath.Join(state.CWD, "rpc.log"))
	if err != nil {
		t.Fatal(err)
	}
	restores := 0
	for line := range strings.Lines(string(log)) {
		var call struct {
			Method string
			Params struct{ CWD, SessionID string }
		}
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatal(err)
		}
		switch call.Method {
		case "session/new":
			t.Fatal("changing directory created a second conversation")
		case "session/resume":
			if call.Params.CWD != state.CWD || call.Params.SessionID != originalID {
				t.Fatalf("restored the wrong conversation or directory: %+v", call.Params)
			}
			restores++
		}
	}
	if restores != 2 {
		t.Fatalf("expected both queued turns to restore the original conversation, got %d", restores)
	}
	for id, userText := range map[string]string{
		failedTurn.ID:    "Remember DIRECTORY_HISTORY_842",
		confirmedTurn.ID: "continue from recent history",
	} {
		turn, err := ms.GetConversationTurn(ctx, "acp", id)
		if err != nil {
			t.Fatal(err)
		}
		if turn.LocalAgentContext != nil {
			t.Fatalf("changing directory recorded a new context: %+v", turn.LocalAgentContext)
		}
		if store.TextFromParts(turn.Messages[0].Parts) != userText {
			t.Fatal("changing directory modified the saved user message")
		}
	}
	assertNotice := func(id, reason, userText string) {
		t.Helper()
		turn, err := ms.GetConversationTurn(ctx, "acp", id)
		if err != nil || turn.LocalAgentContext == nil || turn.LocalAgentContext.Reason != reason {
			t.Fatalf("missing persisted notice: %+v, %v", turn, err)
		}
		if store.TextFromParts(turn.Messages[0].Parts) != userText {
			t.Fatal("handoff changed canonical user text")
		}
		events, err := ms.EventsAfter(ctx, "acp", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.TurnID == id && ev.Kind == event.TurnLocalAgentContext && strings.Contains(string(ev.Payload), reason) {
				return
			}
		}
		t.Fatal("missing durable context event")
	}

	// agy 1.5.17 can require load after resume fails to read the saved session.
	// Try loading the same context before deciding it is missing.
	e.closeLocalAgents("acp")
	if err = os.WriteFile(filepath.Join(state.CWD, "resume-needs-load"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	beforeLoad, _ := os.ReadFile(filepath.Join(state.CWD, "rpc.log"))
	loaded := submit("restore-load", "continue the saved context")
	e.Wait()
	checkTurn(loaded.TurnID, store.TurnCompleted, "continue the saved context")
	loadedState, _ := ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	loadedTurn, _ := ms.GetConversationTurn(ctx, "acp", loaded.TurnID)
	if loadedState.AgentSessionID != state.AgentSessionID || loadedTurn.LocalAgentContext != nil || strings.Contains(assistantText(loaded.TurnID), "OLD REPLAY") {
		t.Fatal("loading replaced context or replayed old messages")
	}
	afterLoad, _ := os.ReadFile(filepath.Join(state.CWD, "rpc.log"))
	loadCalls := string(afterLoad[len(beforeLoad):])
	if strings.Count(loadCalls, `"method":"session/resume"`) != 1 || strings.Count(loadCalls, `"method":"session/load"`) != 1 || strings.Contains(loadCalls, `"method":"session/new"`) {
		t.Fatalf("unexpected restore sequence: %s", loadCalls)
	}

	// An explicit missing session after load falls back once in this turn.
	e.closeLocalAgents("acp")
	if err = os.WriteFile(filepath.Join(state.CWD, "restore-fails"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	priorAgentID := state.AgentSessionID
	rebuilt := submit("restore-missing", "continue after expired context")
	e.Wait()
	checkTurn(rebuilt.TurnID, store.TurnCompleted, "continue after expired context")
	assertNotice(rebuilt.TurnID, "session_unavailable", "continue after expired context")
	state, _ = ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if state.AgentSessionID == priorAgentID {
		t.Fatal("missing context was not recreated")
	}
	if !strings.Contains(assistantText(rebuilt.TurnID), "DIRECTORY_HISTORY_842") {
		t.Fatal("recreated context missing bridge")
	}
	if err = os.Remove(filepath.Join(state.CWD, "restore-fails")); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(state.CWD, "resume-needs-load")); err != nil {
		t.Fatal(err)
	}

	// Authentication failure is not evidence that context disappeared. Retain
	// the mapping and failed user message, then resume it after authentication.
	e.closeLocalAgents("acp")
	priorAgentID = state.AgentSessionID
	if err = os.WriteFile(filepath.Join(state.CWD, "restore-auth-fails"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	authFailure := submit("restore-auth", "AUTH_PENDING_132")
	e.Wait()
	checkTurn(authFailure.TurnID, store.TurnFailed, "AUTH_PENDING_132")
	state, _ = ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if state.AgentSessionID != priorAgentID {
		t.Fatal("authentication failure replaced context")
	}
	if err = os.Remove(filepath.Join(state.CWD, "restore-auth-fails")); err != nil {
		t.Fatal(err)
	}
	e.Stop()
	e.Wait()
	e = makeEngine()
	assertNotice(rebuilt.TurnID, "session_unavailable", "continue after expired context")
	recovered := submit("restore-auth-recovered", "continue after login")
	e.Wait()
	checkTurn(recovered.TurnID, store.TurnCompleted, "continue after login")
	state, _ = ms.GetLocalAgentState(ctx, "acp", "local_agent:antigravity", "")
	if state.AgentSessionID != priorAgentID || !strings.Contains(assistantText(recovered.TurnID), "AUTH_PENDING_132") {
		t.Fatal("authentication recovery lost context or pending history")
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "api-first", Provider: apiProvider, Model: apiModel}); err != nil {
		t.Fatal(err)
	}
	apiFirst, err := e.Submit(ctx, SubmitInput{SessionID: "api-first", ClientMessageID: "api", Text: "API_FIRST_HISTORY_943"})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	_, _ = ms.UpdateSession(ctx, "api-first", store.SessionUpdate{Provider: &acpProvider, Model: &good})
	acpFirst, err := e.Submit(ctx, SubmitInput{SessionID: "api-first", ClientMessageID: "first-acp", Text: "use earlier history"})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	firstBridge, err := ms.GetConversationTurn(ctx, "api-first", acpFirst.TurnID)
	if err != nil || firstBridge.Status != store.TurnCompleted || firstBridge.LocalAgentContext == nil || firstBridge.LocalAgentContext.Reason != "first_use" || store.TextFromParts(firstBridge.Messages[0].Parts) != "use earlier history" {
		t.Fatalf("first API to ACP handoff: %+v, %v", firstBridge, err)
	}
	var firstBridgeOutput strings.Builder
	for _, message := range firstBridge.Messages {
		if message.Role == store.RoleAssistant {
			firstBridgeOutput.WriteString(store.TextFromParts(message.Parts))
		}
	}
	if !strings.Contains(firstBridgeOutput.String(), "API_FIRST_HISTORY_943") {
		t.Fatal("first ACP prompt missed API history")
	}
	apiBefore, _ := ms.GetConversationTurn(ctx, "api-first", apiFirst.TurnID)
	if store.TextFromParts(apiBefore.Messages[0].Parts) != "API_FIRST_HISTORY_943" {
		t.Fatal("bridge mutated earlier API message")
	}
	// Even the very first message survives failure before an ACP session exists.
	if err := ms.CreateSession(ctx, &store.Session{ID: "first-failure", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	e.localAgentPaths = []string{"/does/not/exist"}
	initial, err := e.Submit(ctx, SubmitInput{SessionID: "first-failure", ClientMessageID: "first", Text: "Remember FIRST_HISTORY_739"})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	initialTurn, err := ms.GetConversationTurn(ctx, "first-failure", initial.TurnID)
	if err != nil || initialTurn.Status != store.TurnFailed || store.TextFromParts(initialTurn.Messages[0].Parts) != "Remember FIRST_HISTORY_739" {
		t.Fatalf("first failed message was withdrawn: %+v %v", initialTurn, err)
	}
	e.localAgentPaths = []string{binary}
	followup, err := e.Submit(ctx, SubmitInput{SessionID: "first-failure", ClientMessageID: "second", Text: "what was the code?"})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	followupTurn, err := ms.GetConversationTurn(ctx, "first-failure", followup.TurnID)
	if err != nil || followupTurn.Status != store.TurnCompleted {
		t.Fatalf("follow-up failed: %+v %v", followupTurn, err)
	}
	foundHistory := false
	for _, message := range followupTurn.Messages {
		if message.Role == store.RoleAssistant && strings.Contains(store.TextFromParts(message.Parts), "FIRST_HISTORY_739") {
			foundHistory = true
		}
	}
	if !foundHistory {
		t.Fatal("first failed message missing from ACP context")
	}
	deadline, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err = e.WaitSession(deadline, "acp"); err != nil {
		t.Fatal(err)
	}
}

func TestNativeAgentCommandReview(t *testing.T) {
	e, db, _ := newCodexFixtureEngine(t)
	e.localAgentPaths = []string{buildLocalAgentFixture(t)}
	path := os.Getenv("PATH")
	useQoderFixture(t, db, e.localAgentPaths[0])
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+path)
	agyReview := &store.ApprovalModel{Enabled: true, Provider: acp.Provider, Model: "flash"}
	for _, tc := range []struct {
		name, provider, model, callID, option, decision string
		reviewer                                        *store.ApprovalModel
	}{
		{"codex with agy reviewer", codexaccount.Provider, "fixture-model", "codex:fixture-item", "accept", "allow", &store.ApprovalModel{Enabled: true, Provider: acp.Provider, Model: "flash"}},
		{"codex asks user", codexaccount.Provider, "fixture-model", "codex:fixture-item", "accept", "ask", &store.ApprovalModel{Enabled: true}},
		{"agy allows once", acp.Provider, "flash", "acp:fixture-call", "allow-this", "allow", &store.ApprovalModel{Enabled: true}},
		{"qoder asks user", acp.QoderProvider, "flash", "acp:fixture-call", "allow-this", "", nil},
		{"qoder with agy reviewer", acp.QoderProvider, "flash", "acp:fixture-call", "allow-this", "allow", agyReview},
		{"qoder with codex asking user", acp.QoderProvider, "flash", "acp:fixture-call", "allow-this", "ask", &store.ApprovalModel{Enabled: true, Provider: codexaccount.Provider, Model: "fixture-model"}},
		{"qoder follows conversation", acp.QoderProvider, "flash", "acp:fixture-call", "allow-this", "allow", &store.ApprovalModel{Enabled: true}},
		{"codex with custom ACP reviewer", codexaccount.Provider, "fixture-model", "codex:fixture-item", "accept", "allow", &store.ApprovalModel{Enabled: true, Provider: saveTestACP(t, db, e.localAgentPaths[0]), Model: "flash"}},
		{"qoder reviewer missing model", acp.QoderProvider, "flash", "acp:fixture-call", "allow-this", "failed", &store.ApprovalModel{Enabled: true, Provider: acp.QoderProvider, Model: "removed"}},
		{"agy without review", acp.Provider, "flash", "acp:fixture-call", "allow-this", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(WithRequestSource(context.Background(), "desktop"), 15*time.Second)
			defer cancel()
			sid := store.NewID("s")
			if err := db.CreateSession(ctx, &store.Session{ID: sid, Provider: tc.provider, Model: tc.model, ApprovalMode: store.ApprovalAuto, ApprovalModel: tc.reviewer}); err != nil {
				t.Fatal(err)
			}
			events, unsubscribe := e.hub.Subscribe(sid)
			defer unsubscribe()
			sent, err := e.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "one", Text: "command-permission-test"})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Cancel(sid)
			var manual bool
			var final *event.ToolApproval
		wait:
			for {
				select {
				case ev := <-events:
					switch ev.Kind {
					case event.ApprovalRequested:
						var payload struct{ ModelReview *event.ToolReview }
						if manual || tc.decision == "allow" || ev.CallID != tc.callID || ev.ApprovalKind != ApprovalKindAgentPermission || json.Unmarshal(ev.Payload, &payload) != nil {
							t.Fatalf("unexpected pending approval: %s", ev.Payload)
						}
						if tc.decision == "ask" && (payload.ModelReview == nil || payload.ModelReview.Reason != "Host access needs confirmation.") {
							t.Fatalf("missing reason: %s", ev.Payload)
						}
						manual = true
						if _, err := e.ResolveLocalPermission(ctx, sid, ev.ApprovalID, tc.option); err != nil {
							t.Fatal(err)
						}
					case event.TurnTool:
						if ev.CallID == tc.callID && ev.Ok != nil {
							final = ev.Approval
						}
					case event.TurnCompleted, event.TurnFailed, event.TurnCancelled:
						break wait
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			turn, err := db.GetConversationTurn(ctx, sid, sent.TurnID)
			if err != nil || turn.Status != store.TurnCompleted {
				t.Fatalf("turn %+v: %v", turn, err)
			}
			var saved *event.ToolApproval
			var response string
			for _, message := range turn.Messages {
				if message.Role == store.RoleAssistant {
					response += store.TextFromParts(message.Parts)
				}
				for _, part := range message.Parts {
					if part.Type == store.ContentPartToolResult && part.CallID == tc.callID {
						saved = part.Approval
					}
				}
			}
			if !strings.HasSuffix(response, "decision "+tc.option) && !strings.Contains(response, `"optionId":"`+tc.option+`"`) {
				t.Fatalf("wrong native decision: %s", response)
			}
			if manual != (tc.decision != "allow") || saved == nil || !reflect.DeepEqual(saved, final) || saved.Status != "approved" || (saved.Source == "user") != manual {
				t.Fatalf("manual=%v saved=%+v event=%+v", manual, saved, final)
			}
			if tc.decision == "" {
				if saved.Review != nil {
					t.Fatal("disabled reviewer ran")
				}
			} else if saved.Review == nil || saved.Review.Decision != tc.decision || (tc.decision == "ask" && saved.Review.Reason != "Host access needs confirmation.") {
				t.Fatalf("incorrect review: %+v", saved.Review)
			}
		})
	}
}

func TestStandardACPApprovalModes(t *testing.T) {
	binary := buildLocalAgentFixture(t)
	db := storetest.New(t)
	useQoderFixture(t, db, binary)
	custom, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Other ACP", Command: binary, Args: []string{"--acp"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	e := New(db, event.NewHub(), registry.Static(mock.New()), db, WithAttachmentHome(t.TempDir()))
	e.localAgentPaths = []string{binary}
	t.Cleanup(func() { e.Stop(); e.Wait() })
	reviewer := &store.ApprovalModel{Enabled: true, Provider: acp.Provider, Model: "flash"}
	for _, tc := range []struct {
		mode              store.ApprovalMode
		operation, choice string
		selected          *store.ApprovalModel
		reason            string
	}{
		{store.ApprovalAsk, "command", "deny-this", reviewer, ""},
		{store.ApprovalAsk, "edit", "deny-this", reviewer, ""},
		{store.ApprovalAsk, "read", "deny-this", reviewer, ""},
		{store.ApprovalAuto, "read", "allow-this", nil, "safe_read"},
		{store.ApprovalAuto, "custom-read", "allow-this", nil, "safe_read"},
		{store.ApprovalAuto, "outside-read", "deny-this", reviewer, "outside_scope"},
		{store.ApprovalAuto, "unknown-read", "deny-this", reviewer, "unverified"},
		{store.ApprovalAuto, "remember-read", "deny-this", reviewer, "no_allow_once"},
		{store.ApprovalAuto, "edit", "allow-this", reviewer, ""},
		{store.ApprovalAuto, "command", "allow-this", reviewer, ""},
		{store.ApprovalAuto, "custom-command", "allow-this", reviewer, ""},
		{store.ApprovalAuto, "edit", "allow-this", &store.ApprovalModel{Enabled: true}, ""},
		{store.ApprovalAuto, "custom-command", "allow-this", &store.ApprovalModel{Enabled: true}, ""},
		{store.ApprovalAuto, "edit", "deny-this", nil, "no_reviewer"},
		{store.ApprovalAuto, "command", "deny-this", nil, "no_reviewer"},
		{store.ApprovalAuto, "command", "deny-this", &store.ApprovalModel{Enabled: false, Provider: reviewer.Provider, Model: reviewer.Model}, "review_disabled"},
		{store.ApprovalAuto, "command", "deny-this", &store.ApprovalModel{Enabled: true, Provider: "missing", Model: "missing"}, "review_unavailable"},
		{store.ApprovalFull, "edit", "allow-this", reviewer, ""},
		{store.ApprovalFull, "command", "allow-this", reviewer, ""},
	} {
		t.Run(string(tc.mode)+"/"+tc.operation+"/"+tc.reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(WithRequestSource(context.Background(), "desktop"), 10*time.Second)
			defer cancel()
			sid := store.NewID("s")
			providerID := acp.QoderProvider
			if strings.HasPrefix(tc.operation, "custom-") {
				providerID = custom.ID
			}
			if err := db.CreateSession(ctx, &store.Session{ID: sid, Provider: providerID, Model: "flash", ApprovalMode: tc.mode, ApprovalModel: tc.selected}); err != nil {
				t.Fatal(err)
			}
			sent, err := e.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "one", Text: tc.operation + "-permission-test"})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Cancel(sid)
			if tc.choice == "deny-this" {
				req := waitAssistantTaskApproval(t, e, sid)
				var payload struct{ ApprovalReason string }
				if json.Unmarshal(req.Payload, &payload) != nil || payload.ApprovalReason != tc.reason {
					t.Fatalf("pending reason %q, want %q", payload.ApprovalReason, tc.reason)
				}
				if _, err := e.ResolveLocalPermission(ctx, sid, req.ID, tc.choice); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.WaitSession(ctx, sid); err != nil {
				t.Fatalf("%v, pending: %+v", err, e.PendingApprovals(sid))
			}
			turn, err := db.GetConversationTurn(ctx, sid, sent.TurnID)
			if err != nil || turn.Status != store.TurnCompleted {
				t.Fatalf("%+v %v", turn, err)
			}
			var response string
			var approval *event.ToolApproval
			for _, m := range turn.Messages {
				if m.Role == store.RoleAssistant {
					response += store.TextFromParts(m.Parts)
				}
				for _, p := range m.Parts {
					if p.Type == store.ContentPartToolResult {
						approval = p.Approval
					}
				}
			}
			if !strings.Contains(response, `"optionId":"`+tc.choice+`"`) {
				t.Fatalf("wrong option: %s", response)
			}
			switch {
			case tc.choice == "deny-this":
				if approval == nil || approval.Source != "user" || approval.Status != "denied" || approval.Review != nil || approval.Reason != tc.reason {
					t.Fatalf("manual: %+v", approval)
				}
			case tc.reason == "safe_read":
				if approval == nil || approval.Source != "rule" || approval.Status != "approved" || approval.Reason != tc.reason || approval.Review != nil {
					t.Fatalf("rule: %+v", approval)
				}
			case tc.mode == store.ApprovalAuto:
				if approval == nil || approval.Source != "model" || approval.Review == nil || approval.Review.Decision != "allow" {
					t.Fatalf("model review: %+v", approval)
				}
			case tc.mode == store.ApprovalFull:
				if approval != nil {
					t.Fatalf("unexpected review: %+v", approval)
				}
			}
		})
	}
}

func TestStandardACPFileAndCommandScope(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	ctx := context.WithValue(context.Background(), parentTurnModelKey{}, &resolvedModel{config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{CWD: root}}})
	if err := os.WriteFile(filepath.Join(root, "test.txt"), []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		var call tool.Call
		_, err := prepareStandardACP(ctx, &call, []string{root}, acp.Update{Kind: "read", RawInput: mustJSON(map[string]string{"path": "link/test.txt"})})
		if !errors.Is(err, projectpath.ErrPathNotAllowed) {
			t.Fatalf("read via outside symlink: %v", err)
		}
	}
	for _, tc := range []struct {
		kind  string
		input map[string]string
		want  bool
	}{
		{"read", map[string]string{"path": "test.txt"}, true},
		{"read", map[string]string{"file_path": "test.txt"}, true},
		{"read", map[string]string{"path": "test.txt", "content": "replace"}, false},
		{"read", map[string]string{"path": "test.txt", "file_path": "another.txt"}, false},
		{"edit", map[string]string{"file_path": "test.txt", "old_string": "test", "new_string": "sample"}, true},
		{"edit", map[string]string{"path": filepath.Join(outside, "new.txt"), "content": "hello"}, false},
		{"edit", map[string]string{"path": "test.txt", "grant": "always"}, false},
		{"edit", map[string]string{"path": "test.txt"}, false},
		{"execute", map[string]string{"command": "pwd", "cwd": outside}, false},
		{"execute", map[string]string{"command": "pwd", "extraPermission": "network"}, false},
		{"other", map[string]string{"command": "pwd"}, false},
	} {
		call := tool.Call{}
		risk, err := prepareStandardACP(ctx, &call, []string{root}, acp.Update{Kind: tc.kind, RawInput: mustJSON(tc.input)})
		ok := err == nil
		if ok != tc.want || ok && (len(risk.Paths) != 1 || filepath.Base(risk.Paths[0]) != "test.txt" || !json.Valid(call.Args)) {
			t.Fatalf("%s %v: risk=%+v ok=%v", tc.kind, tc.input, risk, ok)
		}
	}
}

func TestLocalAgentApprovalModes(t *testing.T) {
	t.Setenv("AGY_CLI_AUTO_COMPACT_OVERRIDE", "400K")
	ctx := WithRequestSource(context.Background(), "desktop")
	db := storetest.New(t)
	profile, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Antigravity", Command: "agy", Args: []string{"acp"}, Enabled: true, Env: map[string]string{config.AgyCompactEnv: "80%"}})
	if err != nil {
		t.Fatal(err)
	}
	e := New(db, event.NewHub(), registry.Static(mock.New()), db, WithAttachmentHome(t.TempDir()))
	e.localAgentPaths = []string{buildLocalAgentFixture(t)}
	t.Cleanup(func() { e.Stop(); e.Wait() })
	const sid = "approval"
	if err := db.CreateSession(ctx, &store.Session{ID: sid, Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	type settings struct {
		Mode     string
		Args     []string
		PID      int
		Session  string
		Override string
	}
	report := func(value store.ApprovalMode, id string) settings {
		t.Helper()
		if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ApprovalMode: &value}); err != nil {
			t.Fatal(err)
		}
		result, err := e.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: id, Text: "inspect-approval-settings"})
		if err != nil {
			t.Fatal(err)
		}
		e.Wait()
		turn, err := db.GetConversationTurn(ctx, sid, result.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		if turn.Status != store.TurnCompleted {
			t.Fatalf("%s: %s (%s)", id, turn.Status, turn.Error)
		}
		for _, message := range turn.Messages {
			if message.Role == store.RoleAssistant {
				var got settings
				if err := json.Unmarshal([]byte(store.TextFromParts(message.Parts)), &got); err != nil {
					t.Fatal(err)
				}
				return got
			}
		}
		t.Fatalf("%s: no agent response", id)
		return settings{}
	}
	ask := report(store.ApprovalAsk, "ask")
	auto := report(store.ApprovalAuto, "auto")
	full := report(store.ApprovalFull, "full")
	secondFull := report(store.ApprovalFull, "still-full")
	back := report(store.ApprovalAuto, "back-to-auto")
	if ask.Mode != "default" || auto.Mode != "auto" || full.Mode != "default" || back.Mode != "auto" {
		t.Fatalf("unexpected ACP modes: %v %v %v %v", ask.Mode, auto.Mode, full.Mode, back.Mode)
	}
	if len(ask.Args) != 0 || len(auto.Args) != 0 || len(back.Args) != 0 ||
		!reflect.DeepEqual(full.Args, []string{"--dangerously-skip-permissions", "--sandbox=false"}) {
		t.Fatalf("unexpected process flags: %v %v %v %v", ask.Args, auto.Args, full.Args, back.Args)
	}
	if ask.PID == 0 || ask.PID != auto.PID || auto.PID == full.PID || full.PID == back.PID || !reflect.DeepEqual(full, secondFull) {
		t.Fatal("only crossing the full-access boundary should restart the ACP process")
	}
	if ask.Session == "" || auto.Session != ask.Session || full.Session != ask.Session || back.Session != ask.Session {
		t.Fatal("changing approval mode replaced the agent conversation")
	}
	if back.Override != "80%" {
		t.Fatalf("default should override inherited environment: %+v", back)
	}
	for _, tc := range []struct{ id, value, want string }{
		{"custom", "800K", "800K"}, {"clear", "", "400K"},
	} {
		profile.Env = map[string]string{config.AgyCompactEnv: tc.value}
		if _, err := db.SaveAgent(profile.ID, profile); err != nil {
			t.Fatal(err)
		}
		next := report(store.ApprovalAuto, tc.id)
		if next.PID == back.PID || next.Session != ask.Session || next.Override != tc.want {
			t.Fatalf("%s: expected restart with %q in the same session, got %+v", tc.id, tc.want, next)
		}
		if again := report(store.ApprovalAuto, tc.id+"-again"); !reflect.DeepEqual(next, again) {
			t.Fatalf("unchanged settings should reuse the process: %+v, %+v", next, again)
		}
		back = next
	}
}

// Host calls share a user turn, inherit its tool policy, survive normal next
// turns, and lose access on cancellation or owned CLI shutdown.
func TestLocalAgentHostTools(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "agy")
	if output, err := exec.Command("go", "build", "-o", binary, "./testdata/acp").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, output)
	}
	ctx := WithRequestSource(context.Background(), "desktop")
	ms := storetest.New(t)
	home := t.TempDir()
	e := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithAttachmentHome(home), WithTools(tool.NewBuiltinRunner(tool.WithHomeDir(home))))
	e.localAgentPaths = []string{binary}
	e.SetLocalHostEndpoint("http://127.0.0.1:1234/local-agent-mcp")
	defer func() { e.Stop(); e.Wait() }()
	if err := ms.CreateSession(ctx, &store.Session{ID: "host", Provider: acp.Provider, Model: "flash", ActiveMode: store.ModeChat}); err != nil {
		t.Fatal(err)
	}
	submit := func(id, text string) *SubmitResult {
		t.Helper()
		out, err := e.Submit(ctx, SubmitInput{SessionID: "host", ClientMessageID: id, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := submit("one", "hold")
	secret := ""
	var turn *LocalHostTurn
	var release func()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.localMu.Lock()
		for key, host := range e.localHosts {
			if host.sessionID == "host" && host.turn != nil && host.turn.TurnID == first.TurnID {
				secret = key
			}
		}
		e.localMu.Unlock()
		var err error
		turn, release, err = e.AcquireLocalHost(secret)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if turn == nil {
		t.Fatal("host turn unavailable")
	}
	if turn.TurnID != first.TurnID {
		t.Fatal("host created an extra turn")
	}
	// This fixture calls the engine directly without an HTTP MCP transport.
	e.MarkLocalHostInitialized(secret)
	for i := 0; i < 2; i++ {
		reply, err := e.CallLocalHost(ctx, turn, tool.TimeGetCurrent, json.RawMessage(`{"timezone":"UTC"}`))
		if err != nil || !reply.Result.Ok {
			t.Fatalf("tool %d: %+v %v", i, reply.Result, err)
		}
	}
	reply, err := e.CallLocalHost(ctx, turn, "nonexistent", json.RawMessage(`{}`))
	if err != nil || reply.Result.Ok {
		t.Fatalf("unavailable tool: %+v %v", reply, err)
	}
	release()
	next := submit("two", "hello")
	if !next.Queued {
		t.Fatal("expected queue")
	}
	if err = e.Cancel("host"); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	if _, _, err = e.AcquireLocalHost(secret); err == nil {
		t.Fatal("finished turn accepts tools")
	}
	if !e.HasLocalHost(secret) {
		t.Fatal("normal cancel revoked reusable connection")
	}
	saved, err := ms.GetConversationTurn(ctx, "host", first.TurnID)
	if err != nil || saved.Status != store.TurnCancelled {
		t.Fatalf("first: %+v %v", saved, err)
	}
	count := 0
	for _, m := range saved.Messages {
		for _, part := range m.Parts {
			if part.Type == store.ContentPartToolResult && part.Name == tool.TimeGetCurrent {
				count++
			}
		}
	}
	if count != 2 {
		t.Fatalf("saved time tool calls: %d", count)
	}
	queued, _, _ := ms.LookupSubmission(ctx, "host", "two")
	if queued == nil || queued.Status != store.TurnCompleted {
		t.Fatal("queue failed")
	}
	// Both owned gateway confirmations are answered without a pending approval,
	// including a new turn after cancellation on the same connection.
	for _, text := range []string{"host-permission-tools", "host-permission-call", "host-permission-lazy-tools", "host-permission-lazy-call"} {
		sent := submit(text, text)
		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := e.WaitSession(waitCtx, "host")
		cancel()
		if err != nil {
			_ = e.Cancel("host")
			t.Fatalf("gateway confirmation did not finish: %v", err)
		}
		view, err := ms.GetConversationTurn(ctx, "host", sent.TurnID)
		if err != nil || view.Status != store.TurnCompleted || len(e.PendingApprovals("host")) != 0 {
			t.Fatalf("gateway confirmation: %+v %v", view, err)
		}
		var response string
		for _, m := range view.Messages {
			if m.Role == store.RoleAssistant {
				response += store.TextFromParts(m.Parts)
			}
		}
		if !strings.Contains(response, `"optionId":"allow-this"`) {
			t.Fatalf("did not return offered allow_once: %s", response)
		}
	}
	// Native permissions, even a Pudding-looking name, require explicit choice.
	submit("permission", "permission-test")
	var approvals []ApprovalRequest
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		approvals = e.PendingApprovals("host")
		if len(approvals) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(approvals) != 1 || approvals[0].Kind != ApprovalKindAgentPermission {
		t.Fatalf("permissions: %+v", approvals)
	}
	if _, err = e.ResolveLocalPermission(ctx, "host", approvals[0].ID, "invented"); err == nil {
		t.Fatal("accepted invented option")
	}
	if _, err = e.ResolveLocalPermission(ctx, "host", approvals[0].ID, "allow-this"); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	permissionTurn, _, _ := ms.LookupSubmission(ctx, "host", "permission")
	view, _ := ms.GetConversationTurn(ctx, "host", permissionTurn.ID)
	text := ""
	for _, message := range view.Messages {
		text += store.TextFromParts(message.Parts)
	}
	if !strings.Contains(text, "allow-this") {
		t.Fatalf("option not returned to ACP: %s", text)
	}
	submit("permission-cancel", "permission-test")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(e.PendingApprovals("host")) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = e.Cancel("host"); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	if len(e.PendingApprovals("host")) != 0 {
		t.Fatal("pending permission leaked")
	}
	if !e.LocalHostIsAntigravity(secret) {
		t.Fatal("antigravity host flag should be true")
	}
	codexSecret := e.registerLocalHost("codex", false)
	defer e.revokeLocalHost(codexSecret)
	if e.LocalHostIsAntigravity(codexSecret) {
		t.Fatal("non-antigravity host flag should be false")
	}
	e.closeLocalAgents("host")
	if e.HasLocalHost(secret) || e.LocalHostIsAntigravity(secret) {
		t.Fatal("closed CLI credential still valid")
	}
}

func TestLocalAgentHostPermissionScope(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	host := &localAgentHost{sessionID: "session", antigravity: true, turn: &LocalHostTurn{TurnID: "turn", Context: ctx}}
	e := &Engine{localHosts: map[string]*localAgentHost{"owned": host}}
	permission := acp.Permission{ToolCall: acp.Update{Name: "mcp_pudding_host_run_tool"}, Options: []acp.PermissionOption{{ID: "one", Kind: "allow_once"}, {ID: "forever", Kind: "allow_always"}}}
	if _, ok := e.localHostPermission("session", "turn", "owned", permission); ok {
		t.Fatal("a matching name without an authenticated MCP connection was accepted")
	}
	handoff := context.WithValue(ctx, orchestrationKey{}, &orchestration{})
	if out := e.requestLocalPermission(handoff, "session", "turn", "owned", permission); out.Outcome != "cancelled" {
		t.Fatalf("unverified gateway during handoff: %+v", out)
	}
	e.MarkLocalHostInitialized("owned")
	for _, tc := range []struct {
		name, sid, tid, secret, tool, rawInput string
		want                                   bool
	}{
		{"current gateway", "session", "turn", "owned", permission.ToolCall.Name, "", true},
		{"catalog", "session", "turn", "owned", "mcp_pudding_host_discover_tools", "", true},
		{"lazy current gateway", "session", "turn", "owned", "call_mcp_tool", `{"ServerName":"pudding_host","ToolName":"run_tool","Arguments":{"tool":"builtin_file_list","arguments":{}}}`, true},
		{"lazy catalog", "session", "turn", "owned", "call_mcp_tool", `{"ServerName":"pudding_host","ToolName":"discover_tools","Arguments":{}}`, true},
		{"lazy other server", "session", "turn", "owned", "call_mcp_tool", `{"ServerName":"pudding_host_old","ToolName":"run_tool"}`, false},
		{"lazy external server", "session", "turn", "owned", "call_mcp_tool", `{"ServerName":"pudding","ToolName":"run_tool"}`, false},
		{"lazy other tool", "session", "turn", "owned", "call_mcp_tool", `{"ServerName":"pudding_host","ToolName":"shell"}`, false},
		{"lazy empty input", "session", "turn", "owned", "call_mcp_tool", "", false},
		{"lazy malformed input", "session", "turn", "owned", "call_mcp_tool", "{bad", false},
		{"lazy missing fields", "session", "turn", "owned", "call_mcp_tool", `{"ServerName":"pudding_host"}`, false},
		{"lazy lowercase keys", "session", "turn", "owned", "call_mcp_tool", `{"serverName":"pudding_host","toolName":"run_tool"}`, false},
		{"non-mcp call with host payload", "session", "turn", "owned", "run_command", `{"ServerName":"pudding_host","ToolName":"run_tool"}`, false},
		{"other session", "other", "turn", "owned", permission.ToolCall.Name, "", false},
		{"previous turn", "session", "old", "owned", permission.ToolCall.Name, "", false},
		{"revoked connection", "session", "turn", "revoked", permission.ToolCall.Name, "", false},
		{"previous server", "session", "turn", "owned", "mcp_pudding_host_old_run_tool", "", false},
		{"external server", "session", "turn", "owned", "mcp_pudding_run_tool", "", false},
		{"external session gateway", "session", "turn", "owned", "mcp_pudding_pudding_session_call", "", false},
		{"other tool", "session", "turn", "owned", "mcp_pudding_host_shell", "", false},
		{"native title looks like host", "session", "turn", "owned", "run_command", "", false},
		{"empty name", "session", "turn", "owned", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := permission
			p.ToolCall.Name, p.ToolCall.Title = tc.tool, permission.ToolCall.Name
			if tc.rawInput != "" {
				p.ToolCall.RawInput = json.RawMessage(tc.rawInput)
			}
			out, ok := e.localHostPermission(tc.sid, tc.tid, tc.secret, p)
			if ok != tc.want || ok && (out.Outcome != "selected" || out.OptionID != "one") {
				t.Fatalf("outcome %+v, handled %v", out, ok)
			}
		})
	}
	t.Run("Qoder CN handoff", func(t *testing.T) {
		turn := &LocalHostTurn{TurnID: "turn", Context: ctx}
		e.localHosts["cn"] = &localAgentHost{sessionID: "session", turn: turn}
		p := permission
		p.ToolCall = acp.Update{Kind: "other", RawInput: json.RawMessage(`{"toolName":"mcp__pudding_host__run_tool","arguments":{"tool":"builtin_file_patch"}}`)}
		check := func(want bool) {
			t.Helper()
			out, ok := e.localHostPermission("session", "turn", "cn", p)
			if ok != want || ok && (out.Outcome != "selected" || out.OptionID != "one") {
				t.Fatalf("gateway permission %+v, handled %v", out, ok)
			}
		}
		flow := &orchestration{model: &executionSnapshot{Provider: acp.QoderCNProvider}}
		turn.Context = context.WithValue(ctx, executionKey{}, flow)
		check(false)
		e.MarkLocalHostInitialized("cn")
		check(true)
		turn.Context = context.WithValue(context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: acp.QoderCNProvider}), orchestrationKey{}, flow)
		check(true)
		p.ToolCall.Kind = "execute"
		check(false)
		if out := e.requestLocalPermission(turn.Context, "session", "turn", "cn", p); out.Outcome != "cancelled" {
			t.Fatalf("native planner permission: %+v", out)
		}
		p.ToolCall.Kind = "other"
		turn.Context = ctx
		check(true) // The same authenticated host is trusted in ordinary ACP chats.
		p.ToolCall.Kind = "execute"
		check(false)
		p.ToolCall.Kind = "other"
		p.ToolCall.Name = "mcp_call"
		check(true)
		p.ToolCall.Name = ""
		p.ToolCall.RawInput = json.RawMessage(`{"toolName":"mcp__pudding__run_tool","arguments":{}}`)
		check(false)
		p.ToolCall.RawInput = json.RawMessage(`{"toolName":"mcp__pudding_host__run_tool","arguments":{}}`)
		turn.Context = context.WithValue(ctx, executionKey{}, flow)
		p.ToolCall.Name = "run_command"
		check(false)
		p.ToolCall.Name = ""
		p.ToolCall.RawInput = json.RawMessage(`{"toolName":"mcp__pudding__run_tool","arguments":{}}`)
		check(false)
		p.ToolCall.RawInput = json.RawMessage(`{"toolName":"mcp__pudding_host__discover_tools","arguments":{}}`)
		check(true)
		p.Options = []acp.PermissionOption{{ID: "forever", Kind: "allow_always"}}
		check(false)
	})
	noOnce := permission
	noOnce.Options = []acp.PermissionOption{{ID: "forever", Kind: "allow_always"}}
	if _, ok := e.localHostPermission("session", "turn", "owned", noOnce); ok {
		t.Fatal("silently selected a persistent permission")
	}
	cancel()
	if _, ok := e.localHostPermission("session", "turn", "owned", permission); ok {
		t.Fatal("cancelled turn allowed gateway")
	}
	if out := e.requestLocalPermission(ctx, "session", "turn", "owned", permission); out.Outcome != "cancelled" {
		t.Fatalf("cancelled request: %+v", out)
	}
	host.turn = nil
	if _, ok := e.localHostPermission("session", "turn", "owned", permission); ok {
		t.Fatal("idle connection allowed gateway")
	}
}

func TestLocalAgentQuestionAcrossTurns(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	ms := storetest.New(t)
	home, binary := t.TempDir(), buildLocalAgentFixture(t)
	newEngine := func() *Engine {
		e := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithAttachmentHome(home), WithTools(tool.NewBuiltinRunner(tool.WithHomeDir(home))))
		e.SetLocalHostEndpoint("http://127.0.0.1:1234/local-agent-mcp")
		e.localAgentPaths = []string{binary}
		return e
	}
	e := newEngine()
	defer func() { e.Stop(); e.Wait() }()
	if err := ms.CreateSession(ctx, &store.Session{ID: "ask", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	submit := func(text string) *store.ConversationTurn {
		t.Helper()
		out, err := e.Submit(ctx, SubmitInput{SessionID: "ask", ClientMessageID: text, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		e.Wait()
		turn, err := ms.GetConversationTurn(ctx, "ask", out.TurnID)
		if err != nil || turn.Status != store.TurnCompleted {
			t.Fatalf("turn for %q: %v, %v", text, turn, err)
		}
		return turn
	}
	checkQuestion := func(turn *store.ConversationTurn, ok bool, content string) {
		t.Helper()
		for _, m := range turn.Messages {
			for _, p := range m.Parts {
				if p.Type == store.ContentPartToolResult && p.Name == agyAskQuestion && p.CallID == "acp:colour" {
					if p.Ok != ok || !strings.Contains(p.Content, content) {
						t.Fatalf("unexpected question result: %+v", p)
					}
					return
				}
			}
		}
		t.Fatal("missing native question result")
	}
	checkQuestion(submit("undelivered-question"), false, agyUnfinishedTool)
	checkQuestion(submit("ask-colour"), true, agyAwaitingAnswer)
	e.Stop()
	e.Wait()
	e = newEngine()
	checkQuestion(submit("1"), true, `"status":"completed"`)
	var next strings.Builder
	for _, m := range submit("next request").Messages {
		if m.Role == store.RoleAssistant {
			next.WriteString(m.Text)
		}
	}
	if !strings.Contains(next.String(), "You are running inside Pudding.") || !strings.Contains(next.String(), "Current Pudding working directory:") {
		t.Fatalf("normal prompt did not resume host and working-directory context: %s", next.String())
	}
}

func TestACPQuestionTypedAnswers(t *testing.T) {
	form, err := acpQuestionForm(acp.FormRequest{Message: "Setup", Schema: json.RawMessage(`{
		"type":"object","required":["enabled","count"],"properties":{
			"enabled":{"type":"boolean","title":"Enabled"},
			"count":{"type":"integer","minimum":0,"maximum":2},
			"ratio":{"type":"number","maximum":0.75},
			"name":{"type":"string"}
		}
	}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !form.Steps[0].Integer || form.Steps[0].Type != "number_input" || form.Steps[1].Type != "single_select" || form.Steps[1].Options[1].Value != false {
		t.Fatalf("wrong panel fields: %+v", form.Steps)
	}
	answers, err := form.answers(json.RawMessage(`{"title":"Setup","count":0,"ratio":0.5,"enabled":false,"name":"sample"}`))
	if err != nil || string(mustJSON(answers)) != `{"count":0,"enabled":false,"name":"sample","ratio":0.5}` {
		t.Fatalf("typed answers changed: %s %v", mustJSON(answers), err)
	}
	for _, invalid := range []string{
		`{"count":1,"enabled":"false"}`, `{"count":0.5,"enabled":true}`, `{"count":3,"enabled":false}`,
		`{"count":-1,"enabled":true}`, `{"count":2,"enabled":true,"ratio":0.8}`, `{"count":0}`,
	} {
		if _, err := form.answers(json.RawMessage(invalid)); !errors.Is(err, ErrEmptyInput) {
			t.Fatalf("accepted invalid answer: %s", invalid)
		}
	}
}

func TestLocalAgentQuestionPanel(t *testing.T) {
	binary := buildLocalAgentFixture(t)
	for _, tc := range []struct{ agent, action string }{
		{"agy", "answer"}, {"agy", "dismiss"}, {"agy", "stop"}, {"agy", "display_error"}, {"agy", "no_ui"}, {"agy", "no_panel"},
		{"custom", "answer"}, {"custom", "dismiss"}, {"custom", "stop"}, {"custom", "no_panel"}, {"session", "answer"},
	} {
		t.Run(tc.agent+"/"+tc.action, func(t *testing.T) {
			action := tc.action
			ctx := WithRequestSource(context.Background(), "desktop")
			if action != "no_ui" {
				ctx = plugin.WithRuntimeID(ctx, "question-ui")
			}
			rpcLog := filepath.Join(t.TempDir(), "rpc.log")
			t.Setenv("PUDDING_TEST_ACP_RPC_LOG", rpcLog)
			shown := make(chan tool.Call, 1)
			runner := &recordingToolRunner{result: tool.Result{Ok: action != "display_error", Content: "test panel"}, callFunc: func(call tool.Call) { shown <- call }}
			if action != "no_panel" {
				runner.defs = []provider.ToolDef{{Name: tool.RequestUserInput}}
			}
			ms := storetest.New(t)
			e := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithAttachmentHome(t.TempDir()), WithTools(runner))
			e.localAgentPaths = []string{binary}
			defer func() { e.Stop(); e.Wait() }()
			const id = "ask"
			providerID, prompt, questionName := acp.Provider, "ask-panel", agyAskQuestion
			if tc.agent == "custom" {
				t.Setenv("PUDDING_TEST_ACP_STEERING", "prompt")
			}
			if tc.agent != "agy" {
				providerID, questionName = saveTestACP(t, ms, binary), acpAskQuestion
			}
			if tc.agent == "session" {
				prompt = "session-panel"
			}
			if err := ms.CreateSession(ctx, &store.Session{ID: id, Provider: providerID, Model: "flash"}); err != nil {
				t.Fatal(err)
			}
			out, err := e.Submit(ctx, SubmitInput{SessionID: id, ClientMessageID: "start", Text: prompt})
			if err != nil {
				t.Fatal(err)
			}
			requestID := out.TurnID + ":acp:panel"
			answers := json.RawMessage(`{"type":"user_input_result","title":"Two questions","q1":"2","q2":["1","2"],"q2_other":"Triangle"}`)
			answer := UserInputAction{Action: "answer", Text: "Blue; Circle, Square, Triangle", Parts: []store.ContentPart{{Type: store.ContentPartFormResult, Result: answers}}}
			if action != "no_ui" && action != "no_panel" {
				select {
				case panel := <-shown:
					var form acpForm
					if tc.agent == "session" {
						if !strings.HasPrefix(panel.CallID, "acp:form_") {
							t.Fatalf("unbound form needs a unique ID, got %q", panel.CallID)
						}
						requestID = out.TurnID + ":" + panel.CallID
					}
					if panel.Name != tool.RequestUserInput || out.TurnID+":"+panel.CallID != requestID || panel.SessionID != id || json.Unmarshal(panel.Args, &form) != nil || len(form.Steps) != 2 ||
						form.Steps[0].Type != "single_select" || form.Steps[1].Type != "multi_select" || form.Steps[1].Options[0] != (acpFormOption{Value: "1", Title: "Circle"}) || form.Steps[1].CustomField != "q2_other" {
						t.Fatalf("wrong panel: %+v %s", panel, panel.Args)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("native question did not open the panel")
				}
			}
			if action == "answer" || action == "dismiss" || action == "stop" {
				req, err := e.UserInputRequest(ctx, id, requestID)
				if err != nil || req.Status != "waiting" || req.Deadline != nil {
					t.Fatalf("cannot reopen pending question: %+v %v", req, err)
				}
				blocked := acp.ErrSteerBlocked
				if tc.agent == "session" {
					blocked = ErrTurnNotActive
				}
				if _, err = e.Steer(ctx, SteerInput{SessionID: id, TurnID: out.TurnID, ClientMessageID: "ordinary", Text: "ordinary input"}); !errors.Is(err, blocked) {
					t.Fatalf("unexpected ordinary steer during elicitation: %v", err)
				}
				switch action {
				case "answer":
					invalid := UserInputAction{Action: "answer", Text: "invalid", Parts: []store.ContentPart{{Type: store.ContentPartFormResult, Result: json.RawMessage(`{"q1":"Blue"}`)}}}
					if _, err = e.ActOnUserInput(ctx, id, requestID, invalid); !errors.Is(err, ErrEmptyInput) {
						t.Fatalf("invalid option accepted: %v", err)
					}
					reply, err := e.ActOnUserInput(ctx, id, requestID, answer)
					if err != nil || reply.SubmitResult == nil || reply.TurnID != out.TurnID || reply.UserMessageID == "" || reply.Queued {
						t.Fatalf("answer did not stay in the original turn: %+v %v", reply, err)
					}
				case "dismiss":
					if _, err = e.ActOnUserInput(ctx, id, requestID, UserInputAction{Action: "dismiss"}); err != nil {
						t.Fatal(err)
					}
				case "stop":
					if err = e.Cancel(id); err != nil {
						t.Fatal(err)
					}
				}
			}
			e.Wait()
			turn, err := ms.GetConversationTurn(ctx, id, out.TurnID)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(rpcLog)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(raw), `"method":"session/prompt"`) != 1 {
				t.Fatalf("unexpected follow-up prompt: %s", raw)
			}
			var final string
			var order []store.ContentPartType
			for _, msg := range turn.Messages {
				if msg.Role == store.RoleAssistant {
					final += msg.Text
				}
				for _, part := range msg.Parts {
					if part.Type == store.ContentPartToolUse || part.Type == store.ContentPartToolResult || part.Type == store.ContentPartFormResult {
						if action == "answer" && part.Type != store.ContentPartFormResult && (part.Name != questionName || out.TurnID+":"+part.CallID != requestID) {
							t.Fatalf("missing native question identity: %+v", part)
						}
						order = append(order, part.Type)
					}
				}
			}
			switch action {
			case "answer":
				want := `{"action":"accept","content":{"q1":"2","q2":["1","2"],"q2_other":"Triangle"}}`
				if !strings.Contains(final, want) || !reflect.DeepEqual(order, []store.ContentPartType{store.ContentPartToolUse, store.ContentPartToolResult, store.ContentPartFormResult}) {
					t.Fatalf("wrong answer or transcript order: %s %v", final, order)
				}
				retry, err := e.ActOnUserInput(ctx, id, requestID, answer)
				if err != nil || retry.Request.Status != "answered" {
					t.Fatalf("duplicate answer: %+v %v", retry, err)
				}
			case "dismiss":
				if !strings.Contains(final, `{"action":"cancel"}`) {
					t.Fatalf("dismissal: %s", final)
				}
				if _, err = e.ActOnUserInput(ctx, id, requestID, answer); !errors.Is(err, ErrTurnNotActive) {
					t.Fatalf("closed question accepted a late answer: %v", err)
				}
			case "stop":
				if turn.Status != store.TurnCancelled {
					t.Fatalf("stop: %s", turn.Status)
				}
			case "display_error":
				if !strings.Contains(final, "could not display") || strings.Contains(final, `"action":"accept"`) {
					t.Fatalf("display failure: %s", final)
				}
			case "no_ui", "no_panel":
				if !strings.Contains(final, "Choose a color") || len(shown) != 0 {
					t.Fatalf("chat fallback: %s", final)
				}
			}
		})
	}
}

func TestLocalAgentToolCallUpdateRawInput(t *testing.T) {
	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	if output, err := exec.Command("go", "build", "-o", binary, "./testdata/acp").CombinedOutput(); err != nil {
		t.Fatalf("build fake ACP: %v: %s", err, output)
	}
	ctx := WithRequestSource(context.Background(), "desktop")
	ms := storetest.New(t)
	hub := event.NewHub()
	e := New(ms, hub, registry.Static(mock.New()), ms, WithAttachmentHome(t.TempDir()))
	e.localAgentPaths = []string{binary}
	defer func() { e.Stop(); e.Wait() }()
	if err := ms.CreateSession(ctx, &store.Session{ID: "acp-tool", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	sub, unsubscribe := hub.Subscribe("acp-tool")
	defer unsubscribe()

	decodeArgsMap := func(t *testing.T, raw []byte, label string) map[string]any {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%s invalid JSON: %q (%v)", label, string(raw), err)
		}
		return got
	}
	drainToolEvents := func(turnID string) []event.Event {
		var out []event.Event
		for {
			select {
			case ev, ok := <-sub:
				if !ok {
					return out
				}
				if ev.Kind == event.TurnTool && ev.TurnID == turnID {
					out = append(out, ev)
				}
			default:
				return out
			}
		}
	}

	// 1) tool_call (no args) -> thought -> rawInput -> full snapshot replacement (drops old key) -> null -> completed (omitted)
	out, err := e.Submit(ctx, SubmitInput{SessionID: "acp-tool", ClientMessageID: "tool-raw-input", Text: "tool-update-raw-input"})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()

	turn, err := ms.GetConversationTurn(ctx, "acp-tool", out.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Status != store.TurnCompleted {
		t.Fatalf("turn status %s: %s", turn.Status, turn.Error)
	}

	var toolUses []store.ContentPart
	var toolResults []store.ContentPart
	sawThought := false
	for _, msg := range turn.Messages {
		for _, part := range msg.Parts {
			switch part.Type {
			case store.ContentPartThought:
				if strings.Contains(part.Text, "Inspecting target file") {
					sawThought = true
				}
			case store.ContentPartToolUse:
				toolUses = append(toolUses, part)
			case store.ContentPartToolResult:
				toolResults = append(toolResults, part)
			}
		}
	}
	if !sawThought {
		t.Fatal("expected thought part to be persisted")
	}
	if len(toolUses) != 1 || len(toolResults) != 1 {
		t.Fatalf("expected 1 tool_use and 1 tool_result, got tool_use=%d tool_result=%d", len(toolUses), len(toolResults))
	}
	if toolUses[0].CallID != "acp:tool-1" || toolUses[0].Name != "antigravity.read_file" || toolUses[0].ToolKind != "read" {
		t.Fatalf("unexpected canonical tool_use identity: %+v", toolUses[0])
	}
	savedArgs := decodeArgsMap(t, toolUses[0].Args, "canonical tool_use.Args")
	if len(savedArgs) != 2 || savedArgs["path"] != "README.md" || savedArgs["startLine"] != float64(1) {
		t.Errorf("canonical tool_use.Args did not match replaced snapshot: got %s, want {\"path\":\"README.md\",\"startLine\":1}", string(toolUses[0].Args))
	}

	toolEvents := drainToolEvents(out.TurnID)
	var argsSnapshots []string
	okCount := 0
	for _, ev := range toolEvents {
		if ev.ToolKind != "read" {
			t.Errorf("lost tool kind in SSE: %+v", ev)
		}
		if ev.CallID != "acp:tool-1" {
			t.Errorf("unexpected extra tool CallID in SSE: %q", ev.CallID)
		}
		if ev.ArgsText != "" {
			argsSnapshots = append(argsSnapshots, ev.ArgsText)
		}
		if ev.Phase == "ok" && ev.Ok != nil && *ev.Ok {
			okCount++
		}
	}
	if okCount != 1 {
		t.Errorf("expected exactly 1 completed turn.tool SSE event, got %d (events=%+v)", okCount, toolEvents)
	}
	if len(argsSnapshots) != 3 {
		t.Fatalf("expected 3 SSE args snapshots (initial {}, first rawInput, replaced snapshot), got %d: %v", len(argsSnapshots), argsSnapshots)
	}
	if first := decodeArgsMap(t, []byte(argsSnapshots[0]), "first SSE ArgsText"); len(first) != 0 {
		t.Errorf("expected initial empty args snapshot, got %s", argsSnapshots[0])
	}
	if second := decodeArgsMap(t, []byte(argsSnapshots[1]), "second SSE ArgsText"); second["path"] != "OLD.md" || second["obsolete"] != true {
		t.Errorf("unexpected second SSE args snapshot: %s", argsSnapshots[1])
	}
	lastSSEArgs := decodeArgsMap(t, []byte(argsSnapshots[len(argsSnapshots)-1]), "last SSE ArgsText")
	if len(lastSSEArgs) != 2 || lastSSEArgs["path"] != "README.md" || lastSSEArgs["startLine"] != float64(1) {
		t.Errorf("SSE turn.tool did not retain replaced snapshot: got %s, want {\"path\":\"README.md\",\"startLine\":1}", argsSnapshots[len(argsSnapshots)-1])
	}

	// 2) Both missing final updates and agy's failed-on-cancel updates close once
	// with the latest input, preserving raw failures but marking their cancellation.
	for _, prompt := range []string{"tool-update-cancel", "tool-update-cancel-failed"} {
		cancelled, err := e.Submit(ctx, SubmitInput{SessionID: "acp-tool", ClientMessageID: prompt, Text: prompt})
		if err != nil {
			t.Fatal(err)
		}
		var cancelToolEvents []event.Event
		deadline := time.After(5 * time.Second)
		ready := false
		for !ready {
			select {
			case ev, ok := <-sub:
				if !ok {
					t.Fatal("event subscription closed before CANCEL_READY")
				}
				if ev.TurnID != cancelled.TurnID {
					continue
				}
				if ev.Kind == event.TurnTool {
					cancelToolEvents = append(cancelToolEvents, ev)
				}
				if ev.Kind == event.TurnDelta && ev.Delta == "CANCEL_READY" {
					ready = true
				}
			case <-deadline:
				_ = e.Cancel("acp-tool")
				t.Fatal("timed out waiting for CANCEL_READY")
			}
		}
		if err := e.Cancel("acp-tool"); err != nil {
			t.Fatal(err)
		}
		e.Wait()
		cancelToolEvents = append(cancelToolEvents, drainToolEvents(cancelled.TurnID)...)

		cancelTurn, err := ms.GetConversationTurn(ctx, "acp-tool", cancelled.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		if cancelTurn.Status != store.TurnCancelled {
			t.Fatalf("cancelled turn status %s: %s", cancelTurn.Status, cancelTurn.Error)
		}
		var cancelUses []store.ContentPart
		var cancelResults []store.ContentPart
		for _, msg := range cancelTurn.Messages {
			for _, part := range msg.Parts {
				switch part.Type {
				case store.ContentPartToolUse:
					cancelUses = append(cancelUses, part)
				case store.ContentPartToolResult:
					cancelResults = append(cancelResults, part)
				}
			}
		}
		if len(cancelUses) != 1 || len(cancelResults) != 1 {
			t.Fatalf("cancelled turn expected 1 tool_use and 1 tool_result, got tool_use=%d tool_result=%d", len(cancelUses), len(cancelResults))
		}
		if cancelUses[0].ToolKind != "read" || cancelUses[0].CallID != "acp:tool-cancel" || cancelResults[0].CallID != "acp:tool-cancel" || cancelResults[0].Ok || cancelResults[0].SummaryKind != tool.SummaryCancelled {
			t.Fatalf("unexpected cancelled tool records: use=%+v result=%+v", cancelUses[0], cancelResults[0])
		}
		if prompt == "tool-update-cancel" {
			if cancelResults[0].Content != "cancelled" {
				t.Fatalf("missing cancelled result: %+v", cancelResults[0])
			}
		} else {
			var raw acp.Update
			if json.Unmarshal([]byte(cancelResults[0].Content), &raw) != nil || raw.Status != "failed" {
				t.Fatalf("raw ACP cancellation update was lost: %+v", cancelResults[0])
			}
		}
		cancelArgs := decodeArgsMap(t, cancelUses[0].Args, "cancelled canonical tool_use.Args")
		if len(cancelArgs) != 1 || cancelArgs["path"] != "final.md" {
			t.Errorf("cancelled canonical tool_use.Args did not retain latest snapshot: got %s, want {\"path\":\"final.md\"}", string(cancelUses[0].Args))
		}

		var cancelLastArgs string
		cancelErrCount := 0
		for _, ev := range cancelToolEvents {
			if ev.CallID != "acp:tool-cancel" {
				t.Errorf("unexpected CallID in cancelled turn SSE: %q", ev.CallID)
			}
			if ev.ArgsText != "" {
				cancelLastArgs = ev.ArgsText
			}
			if ev.Phase == "error" && ev.Ok != nil && !*ev.Ok {
				if ev.SummaryKind != tool.SummaryCancelled || ev.ToolKind != "read" {
					t.Fatalf("SSE lost cancellation or late kind: %+v", ev)
				}
				cancelErrCount++
			}
		}
		if cancelErrCount != 1 {
			t.Errorf("expected exactly 1 error turn.tool SSE event on cancel, got %d (events=%+v)", cancelErrCount, cancelToolEvents)
		}
		cancelSSEArgs := decodeArgsMap(t, []byte(cancelLastArgs), "cancelled last SSE ArgsText")
		if len(cancelSSEArgs) != 1 || cancelSSEArgs["path"] != "final.md" {
			t.Errorf("cancelled SSE turn.tool did not retain latest snapshot: got %s, want {\"path\":\"final.md\"}", cancelLastArgs)
		}
	}

	// A background tool may finish after the answer. Its use must retain the
	// original position, so history merges the late result into that row.
	late, err := e.Submit(ctx, SubmitInput{SessionID: "acp-tool", ClientMessageID: "late-failure", Text: "tool-late-failure"})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	lateTurn, err := ms.GetConversationTurn(ctx, "acp-tool", late.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	failedResults := 0
	for _, msg := range lateTurn.Messages {
		for _, part := range msg.Parts {
			if part.Type == store.ContentPartToolUse {
				order = append(order, part.CallID)
			}
			if msg.Role == store.RoleAssistant && part.Type == store.ContentPartText {
				order = append(order, part.Text)
			}
			if part.Type == store.ContentPartToolResult && part.CallID == "acp:slow-command" && !part.Ok {
				failedResults++
			}
		}
	}
	if strings.Join(order, "|") != "acp:slow-command|acp:quick-read|Answer before background command finishes" || failedResults != 1 || lateTurn.Status != store.TurnCompleted {
		t.Fatalf("late failure moved the tool or lost its outcome: order=%v failures=%d status=%s", order, failedResults, lateTurn.Status)
	}
}

// Preserve one Pudding turn while agy completes each superseded prompt RPC.
// Exercise the observed wire order, direct/queued input, usage and cancellation.
func TestLocalAgentSteering(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "agy")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if output, err := exec.Command("go", "build", "-o", binary, "./testdata/acp").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, output)
	}
	for _, tc := range []struct{ mode, scenario string }{
		{"agy", "finish"}, {"agy", "cancel"}, {"agy", "permission"},
		{"none", "queue"}, {"prompt", "finish"}, {"prompt", "cancel"}, {"prompt", "permission"}, {"prompt", "refuse"},
		{"native", "finish"}, {"native", "idle"}, {"native", "refuse"},
	} {
		t.Run(tc.mode+"/"+tc.scenario, func(t *testing.T) {
			scenario := tc.scenario
			t.Setenv("PUDDING_TEST_ACP_STEERING", tc.mode)
			ctx := WithRequestSource(context.Background(), "desktop")
			ms := storetest.New(t)
			hub := event.NewHub()
			e := New(ms, hub, registry.Static(mock.New()), ms, WithAttachmentHome(t.TempDir()))
			e.localAgentPaths = []string{binary}
			defer func() { e.Stop(); e.Wait() }()
			providerID := acp.Provider
			if tc.mode != "agy" {
				providerID = saveTestACP(t, ms, binary)
				catalog, err := e.ACPCatalog(ctx, providerID, "")
				if err != nil || len(catalog.Models) == 0 || catalog.Models[0].CanSteer != (tc.mode != "none") {
					t.Fatalf("steering discovery: %+v %v", catalog, err)
				}
			}
			if err := ms.CreateSession(ctx, &store.Session{ID: "steer", Provider: providerID, Model: "flash"}); err != nil {
				t.Fatal(err)
			}
			events, unsubscribe := hub.Subscribe("steer")
			defer unsubscribe()
			wait := func(kind event.Kind, text string) {
				t.Helper()
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				for {
					select {
					case ev := <-events:
						if ev.Kind == kind && (text == "" || ev.Delta == text) {
							return
						}
					case <-timer.C:
						t.Fatalf("missing %s %s", kind, text)
					}
				}
			}
			prompt := "steering-start"
			if scenario == "permission" {
				prompt = "permission-test"
			}
			first, err := e.Submit(ctx, SubmitInput{SessionID: "steer", ClientMessageID: "first", Text: prompt})
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "permission" {
				wait(event.ApprovalRequested, "")
			} else {
				wait(event.TurnDelta, "STEERING_READY")
			}
			queued, err := e.Submit(ctx, SubmitInput{SessionID: "steer", ClientMessageID: "queued", Text: "steer-hold"})
			if err != nil || !queued.Queued {
				t.Fatalf("queue: %+v %v", queued, err)
			}
			// A request without interactive admission cannot steer a local agent.
			remote := WithRequestSource(ctx, "remote")
			if _, err := e.Steer(remote, SteerInput{SessionID: "steer", TurnID: first.TurnID, ClientMessageID: "remote", Text: "steer-finish"}); !errors.Is(err, ErrLocalAgentDesktop) {
				t.Fatalf("remote steer: %v", err)
			}
			if _, err := e.SteerQueuedInput(remote, "steer", first.TurnID, "queued"); !errors.Is(err, ErrLocalAgentDesktop) {
				t.Fatalf("remote queue steer: %v", err)
			}
			if scenario == "permission" || scenario == "queue" {
				blocked := acp.ErrSteerBlocked
				if scenario == "queue" {
					blocked = ErrTurnNotActive
				}
				if _, err := e.SteerQueuedInput(ctx, "steer", first.TurnID, "queued"); !errors.Is(err, blocked) {
					t.Fatalf("pending permission: %v", err)
				}
				if _, err := e.Steer(ctx, SteerInput{SessionID: "steer", TurnID: first.TurnID, ClientMessageID: "direct", Text: "steer-finish"}); !errors.Is(err, blocked) {
					t.Fatalf("pending permission direct: %v", err)
				}
				inputs, err := ms.ListQueuedInputs(ctx, "steer")
				if err != nil || len(inputs) != 1 || inputs[0].Status != store.QueuedInputQueued {
					t.Fatalf("lost queue: %+v %v", inputs, err)
				}
				turn, _ := ms.GetConversationTurn(ctx, "steer", first.TurnID)
				for _, msg := range turn.Messages {
					if msg.ClientMessageID == "queued" || msg.ClientMessageID == "direct" {
						t.Fatal("rejected steer entered history")
					}
				}
				// Keep the queued message from auto-running in this rejection-only case.
				cancelledStatus := store.QueuedInputCancelled
				if _, err := ms.UpdateQueuedInput(ctx, store.UpdateQueuedInputInput{SessionID: "steer", ClientMessageID: "queued", Status: &cancelledStatus}); err != nil {
					t.Fatal(err)
				}
				if err := e.Cancel("steer"); err != nil {
					t.Fatal(err)
				}
				e.Wait()
				return
			}
			steerCtx := ctx
			if scenario == "finish" {
				steerCtx = AllowRemoteConversation(remote)
			}
			result, err := e.SteerQueuedInput(steerCtx, "steer", first.TurnID, "queued")
			if err != nil || result.TurnID != first.TurnID {
				t.Fatalf("queue steer: %+v %v", result, err)
			}
			wait(event.TurnDelta, "ACCEPTED_steer-hold")
			turn, _ := ms.GetConversationTurn(ctx, "steer", first.TurnID)
			if turn.Status != store.TurnRunning {
				t.Fatalf("old RPC closed turn early: %s", turn.Status)
			}
			duplicate, err := e.SteerQueuedInput(ctx, "steer", first.TurnID, "queued")
			if err != nil || !duplicate.Duplicate {
				t.Fatalf("duplicate: %+v %v", duplicate, err)
			}
			if scenario == "cancel" {
				if err := e.Cancel("steer"); err != nil {
					t.Fatal(err)
				}
			} else {
				if scenario == "refuse" {
					if _, err := e.Steer(ctx, SteerInput{SessionID: "steer", TurnID: first.TurnID, ClientMessageID: "refused", Text: "steer-refuse"}); err != nil {
						t.Fatal(err)
					}
					wait(event.InputSteerFailed, "")
				}
				last := "steer-finish"
				if scenario == "idle" {
					last = "steer-idle"
				}
				result, err = e.Steer(steerCtx, SteerInput{SessionID: "steer", TurnID: first.TurnID, ClientMessageID: "last", Text: last})
				if err != nil || result.TurnID != first.TurnID {
					t.Fatalf("direct steer: %+v %v", result, err)
				}
				wait(event.TurnDelta, "ACCEPTED_"+last)
			}
			e.Wait()
			turns, err := ms.ListTurnsPage(ctx, "steer", "", 10)
			if err != nil || len(turns.Turns) != 1 {
				t.Fatalf("extra turns: %+v %v", turns, err)
			}
			turn = turns.Turns[0]
			want := store.TurnCompleted
			if scenario == "cancel" {
				want = store.TurnCancelled
			}
			if turn.Status != want {
				t.Fatalf("status %s: %s", turn.Status, turn.Error)
			}
			inputs, _ := ms.ListQueuedInputs(ctx, "steer")
			if len(inputs) != 0 {
				t.Fatalf("queue not consumed: %+v", inputs)
			}
			users, toolUses, toolResults := 0, 0, 0
			for _, m := range turn.Messages {
				if m.Role == store.RoleUser {
					users++
				}
				for _, p := range m.Parts {
					if p.Type == store.ContentPartToolUse {
						toolUses++
					}
					if p.Type == store.ContentPartToolResult {
						toolResults++
						if scenario == "finish" && !p.Ok {
							t.Fatalf("tool prematurely failed: %+v", p)
						}
					}
				}
			}
			wantUsers := 3
			if scenario == "refuse" {
				wantUsers = 4
			}
			if scenario == "cancel" {
				wantUsers = 2
			}
			if users != wantUsers || toolUses != 1 || toolResults != 1 {
				t.Fatalf("duplicate/missing records: users=%d tools=%d results=%d", users, toolUses, toolResults)
			}
			if scenario != "cancel" {
				usage, _ := ms.SessionUsage(ctx, "steer")
				in, out, count := 27, 7, 3
				if tc.mode == "native" {
					in, out, count = 7, 3, 1
					if scenario == "idle" {
						in, out, count = 12, 5, 2
					}
				}
				if usage.LastInputUncachedTokens != in || usage.LastOutputContentTokens != out || usage.RequestCount != count {
					t.Fatalf("lost usage: %+v", usage)
				}
			}
		})
	}
}

func TestLocalAgentRestoreClassification(t *testing.T) {
	for _, tc := range []struct {
		err      error
		recreate bool
	}{
		{acp.ErrSessionNotRestorable, true},
		{&acp.RPCError{Code: -32603, Message: "session not found"}, true},
		{&acp.RPCError{Code: -32602, Message: "session expired"}, true},
		{&acp.RPCError{Code: -32002, Message: "Session not found: saved-session-id"}, true},
		{&acp.RPCError{Code: -32002, Message: "Session not found: "}, false},
		{&acp.RPCError{Code: -32002, Message: "authentication required"}, false},
		{&acp.RPCError{Code: -32603, Message: "Failed to read session saved-session-id; retry, or load it with session/load"}, false},
		{&acp.RPCError{Code: -32000, Message: "authentication required"}, false},
		{&acp.RPCError{Code: -32603, Message: "internal error"}, false},
		{errors.New("session not found"), false},
		{context.Canceled, false}, {context.DeadlineExceeded, false}, {nil, false},
	} {
		if got := acp.IsSessionNotRestorable(tc.err); got != tc.recreate {
			t.Errorf("%v: recreate=%v", tc.err, got)
		}
	}
	if !acp.SupportsReadOnlyProjects() {
		return
	}
	t.Run("expired executor cannot start a revision with only incremental input", func(t *testing.T) {
		root, home := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "restore-fails"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		log := filepath.Join(home, "rpc.log")
		t.Setenv("PUDDING_TEST_ACP_RPC_LOG", log)
		db := storetest.New(t)
		flow := &orchestration{userCount: 1}
		ctx := context.WithValue(context.Background(), orchestrationKey{}, flow)
		ctx = context.WithValue(ctx, executionKey{}, flow)
		if err := db.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateSession(ctx, &store.Session{ID: "s", ProjectID: "p"}); err != nil {
			t.Fatal(err)
		}
		e := New(db, event.NewHub(), registry.Static(mock.New()), db, WithAttachmentHome(home))
		defer e.Stop()
		e.localAgentPaths = []string{buildLocalAgentFixture(t)}
		e.SetLocalHostEndpoint("http://localhost/local-agent-mcp")
		r := &localAgentRuntime{state: &store.LocalAgentState{AgentSessionID: "old-session", CWD: root}}
		defer r.closeExecutor(e)
		model := &resolvedModel{providerName: acp.Provider, model: "flash", config: provider.ModelConfig{
			LocalAgent: &provider.LocalAgentConfig{Source: "desktop", CWD: root},
		}}
		err := e.prepareLocal(ctx, "s", "turn", model, r)
		data, readErr := os.ReadFile(log)
		if !acp.IsSessionNotRestorable(err) || readErr != nil || !strings.Contains(string(data), "session/resume") ||
			strings.Contains(string(data), "session/new") || r.state.AgentSessionID != "old-session" {
			t.Fatalf("expected the missing executor to stop the revision: %v, log: %v", err, readErr)
		}
	})
}

func TestLocalAgentPendingHistoryVoiceCall(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	if err := db.CreateSession(ctx, &store.Session{ID: "voice"}); err != nil {
		t.Fatal(err)
	}
	note, err := db.RecordAssistantCall(ctx, store.WidgetNoticeInput{SessionID: "voice", ClientMessageID: "live_saved", Text: "preview only", Metadata: json.RawMessage(`{"assistantCall":{"seconds":20,"summary":"约好晚餐","transcript":[{"role":"user","text":"吃什么？"},{"role":"assistant","text":"青团"}]}}`)})
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{store: db}
	history, err := e.localPendingHistory(ctx, "voice", "", "", "", true)
	if err != nil || len(history) != 1 || !strings.Contains(history[0].Text, "青团") || !strings.Contains(history[0].Text, "吃什么？") || strings.Count(history[0].Text, "约好晚餐") != 1 || strings.Contains(history[0].Text, "preview only") {
		t.Fatal("missing call transcript", history, err)
	}
	history, err = e.localPendingHistory(ctx, "voice", "", note.Message.TurnID, "", true)
	if err != nil || len(history) != 0 {
		t.Fatal("replayed acknowledged call", err)
	}
}

func TestLocalAgentPendingHistoryVoiceCallAfterHandoff(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	if err := db.CreateSession(ctx, &store.Session{ID: "voice"}); err != nil {
		t.Fatal(err)
	}
	e := &Engine{store: db}
	save := func(meta string, parts ...store.ContentPart) {
		t.Helper()
		if _, err := db.RecordAssistantCall(ctx, store.WidgetNoticeInput{SessionID: "voice", ClientMessageID: "live_test", Text: "call", Metadata: json.RawMessage(meta), AssistantParts: parts}); err != nil {
			t.Fatal(err)
		}
	}
	save(`{"assistantCall":{"pending":true,"seconds":0}}`)
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: "voice", TurnID: "task", UserMessageID: "task_input", ClientMessageID: "spoken_task", UserText: "previous request"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "task", Status: store.TurnCompleted, AssistantParts: store.TextPart("previous answer")}); err != nil {
		t.Fatal(err)
	}
	save("", store.ContentPart{Type: store.ContentPartToolResult, CallID: "camera", Name: tool.CameraCapture, Ok: true, Attachments: []store.Attachment{{ID: "photo", Name: "photo.jpg", MIME: "image/jpeg", AttachmentKey: "photo-key"}}})
	save(`{"assistantCall":{"seconds":30,"turnIDs":["task"],"summary":"约定出行","transcript":[{"role":"user","text":"西湖集合"}]}}`)
	history, err := e.localPendingHistory(ctx, "voice", "", "task", "", true)
	if err != nil || len(history) != 1 || !strings.Contains(history[0].Text, "约定出行") || !strings.Contains(history[0].Text, "西湖集合") || !strings.Contains(history[0].Text, "photo-key") || strings.Contains(history[0].Text, "previous answer") {
		t.Fatal("expected only the updated call after a voice handoff", history, err)
	}
}

func TestLocalAgentPendingHistoryBounds(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	e := &Engine{store: ms}
	if err := ms.CreateSession(ctx, &store.Session{ID: "bounded"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		id := fmt.Sprintf("turn-%02d", i)
		provider := "mock"
		if i%2 == 0 {
			provider = acp.Provider
		}
		_, err := ms.BeginTurn(ctx, store.BeginTurnInput{SessionID: "bounded", TurnID: id, UserMessageID: "user-" + id, ClientMessageID: id, Provider: provider, UserText: fmt.Sprintf("marker-%02d ", i) + strings.Repeat("长", 5000)})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ms.FinishTurn(ctx, store.FinishTurnInput{TurnID: id, Status: store.TurnCompleted, AssistantParts: []store.ContentPart{{Type: store.ContentPartThought, Text: "PRIVATE_THOUGHT"}, {Type: store.ContentPartText, Text: strings.Repeat("output", 1000)}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	history, err := e.localPendingHistory(ctx, "bounded", "", "", "", true)
	if err != nil || len(history) != 1 {
		t.Fatalf("history: %v, %v", history, err)
	}
	text := history[0].Text
	if len([]rune(text)) > 25000 || !strings.Contains(text, "marker-14") || strings.Contains(text, "marker-00") || strings.Contains(text, "PRIVATE_THOUGHT") || !strings.Contains(text, "builtin_history_get_message") {
		t.Fatalf("unbounded/incomplete bridge: length=%d", len([]rune(text)))
	}
	if strings.Index(text, "marker-13") > strings.Index(text, "marker-14") {
		t.Fatal("history is not chronological")
	}
	history, err = e.localPendingHistory(ctx, "bounded", "", "turn-13", "", true)
	if err != nil || len(history) != 1 || strings.Contains(history[0].Text, "marker-13") || !strings.Contains(history[0].Text, "marker-14") {
		t.Fatal("acknowledgement boundary ignored")
	}
	history, err = e.localPendingHistory(ctx, "bounded", "", "turn-14", "", true)
	if err != nil || len(history) != 0 {
		t.Fatal("already acknowledged history was replayed")
	}
}

func TestLocalHostTurnUserInstructionsSync(t *testing.T) {
	home := t.TempDir()
	e := &Engine{attachmentHome: home}
	got, err := e.ExternalUserInstructions()
	if err != nil || got != "" {
		t.Fatalf("missing pudding.md: %q, %v", got, err)
	}
	turn := &LocalHostTurn{}
	if turn.SyncUserInstructions("") {
		t.Fatal("initial empty user instructions must be omitted")
	}
	if err := os.WriteFile(filepath.Join(home, "pudding.md"), []byte("  Prefer concise progress updates.  \n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = e.ExternalUserInstructions()
	if err != nil || got != "Prefer concise progress updates." {
		t.Fatalf("loaded pudding.md: %q, %v", got, err)
	}
	if !turn.SyncUserInstructions(got) {
		t.Fatal("first non-empty user instructions must be sent")
	}
	if turn.SyncUserInstructions(got) {
		t.Fatal("unchanged user instructions must be skipped")
	}
	if !turn.SyncUserInstructions("Updated preference.") {
		t.Fatal("changed user instructions must be sent")
	}
	if !turn.SyncUserInstructions("") {
		t.Fatal("clearing non-empty user instructions must send one empty update")
	}
	if turn.SyncUserInstructions("") {
		t.Fatal("subsequent empty user instructions must be skipped")
	}
}

func TestLocalHostPromptCodeSearchGuidanceScope(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	e := New(ms, event.NewHub(), registry.Static(mock.New()), ms, WithAttachmentHome(t.TempDir()))
	t.Cleanup(e.Stop)
	if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{t.TempDir()}}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		id          string
		mode        store.AgentMode
		projectID   string
		antigravity bool
		wantSearch  bool
	}{
		{id: "agy-code", mode: store.ModeCode, projectID: "p", antigravity: true, wantSearch: true},
		{id: "agy-chat", mode: store.ModeChat, antigravity: true, wantSearch: false},
		{id: "codex-code", mode: store.ModeCode, projectID: "p", antigravity: false, wantSearch: false},
	} {
		if err := ms.CreateSession(ctx, &store.Session{ID: tc.id, Provider: acp.Provider, Model: "flash", ProjectID: tc.projectID, ActiveMode: tc.mode}); err != nil {
			t.Fatal(err)
		}
		got, err := e.localHostPrompt(ctx, &LocalHostTurn{SessionID: tc.id, TurnID: "turn-1"}, tc.antigravity)
		if err != nil {
			t.Fatalf("%s: %v", tc.id, err)
		}
		if !strings.Contains(got, "The pudding_host MCP server") {
			t.Fatalf("%s: host instructions missing the injected server name", tc.id)
		}
		hasSearch := strings.Contains(got, "builtin_file_search") && strings.Contains(got, "builtin_code_*")
		if hasSearch != tc.wantSearch {
			t.Fatalf("%s: search guidance = %v, want %v:\n%s", tc.id, hasSearch, tc.wantSearch, got)
		}
		hasEdit := strings.Contains(got, "builtin_file_patch") && strings.Contains(got, "builtin_file_write")
		if hasEdit != tc.wantSearch {
			t.Fatalf("%s: edit guidance = %v, want %v:\n%s", tc.id, hasEdit, tc.wantSearch, got)
		}
		if strings.Contains(strings.ToLower(got), "plan mode") {
			t.Fatalf("%s: unexpected plan mode prohibition:\n%s", tc.id, got)
		}
		if !strings.Contains(got, "includeInstructions:false") {
			t.Fatalf("%s: missing includeInstructions:false guidance:\n%s", tc.id, got)
		}
	}
}

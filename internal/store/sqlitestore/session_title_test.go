package sqlitestore

import (
	"context"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/store"
)

func TestSanitizeTitle(t *testing.T) {
	tests := map[string]string{
		"“讲个古寺”":         "讲个古寺",
		"Resize Handle.": "Resize Handle",
	}
	for input, want := range tests {
		if got := sanitizeTitle(input); got != want {
			t.Fatalf("sanitizeTitle(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestProvisionalTitleFromText(t *testing.T) {
	tests := map[string]string{
		"你好啊，帮我看下这个问题。第二句不用": "你好啊，帮我看下这个问题",
		"“讲一个故事”":            "讲一个故事",
		"第一行\n第二行":           "第一行",
	}
	for input, want := range tests {
		if got := provisionalTitleFromText(input); got != want {
			t.Fatalf("provisionalTitleFromText(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestFirstTopicRespectsExplicitTitle(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)
	for _, named := range []bool{false, true} {
		sid := store.NewID("session")
		sess := &store.Session{ID: sid, Provider: "mock", Model: "model"}
		if named {
			sess.Title = "hello"
		}
		if err := st.CreateSession(ctx, sess); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			turn := store.NewID("turn")
			if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: turn, UserText: "hello", UserMessageID: store.NewID("msg"), ClientMessageID: turn}); err != nil {
				t.Fatal(err)
			}
			if !named && i == 0 {
				// Even confirming the exact same text gives ownership to the user.
				manual := "hello"
				if _, err := st.UpdateSession(ctx, sid, store.SessionUpdate{Title: &manual}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: turn, Status: store.TurnCompleted, AssistantParts: []store.ContentPart{{Type: store.ContentPartToolResult, CallID: "topic", Name: "builtin_set_turn_topic", Ok: true, Content: `{"title":"New topic"}`}}}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.GetSession(ctx, sid)
		if err != nil || got.Title != "hello" {
			t.Fatalf("manual session title: %+v %v", got, err)
		}
		topic, err := st.GetCurrentTurnTopic(ctx, sid)
		if err != nil || topic == nil || topic.Title != "New topic" {
			t.Fatalf("missing outline marker: %+v %v", topic, err)
		}
	}
}

func TestFirstUserTopicAfterSystemTurn(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "s", Provider: "mock", Model: "model"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginSystemTurn(ctx, store.BeginSystemTurnInput{SessionID: "s", TurnID: "system", ClientMessageID: "notice", SystemMessageID: "msg-notice", Text: "System notice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "system", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	title := strings.Repeat("甲", 26)
	for i := 0; i < 2; i++ {
		id := store.NewID("turn")
		if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "s", TurnID: id, ClientMessageID: id, UserMessageID: store.NewID("msg"), UserText: "question"}); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			title = "Another topic"
		}
		parts := []store.ContentPart{{Type: store.ContentPartToolResult, CallID: id, Name: "builtin_set_turn_topic", Ok: true, Content: `{"title":"` + title + `"}`}}
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: id, Status: store.TurnCompleted, AssistantParts: parts}); err != nil {
			t.Fatal(err)
		}
		session, err := st.GetSession(ctx, "s")
		if err != nil || session.Title != strings.Repeat("甲", 20) {
			t.Fatalf("list title: %+v %v", session, err)
		}
		topic, err := st.GetCurrentTurnTopic(ctx, "s")
		if err != nil || topic == nil || topic.Title != title {
			t.Fatalf("outline topic: %+v %v", topic, err)
		}
	}
}

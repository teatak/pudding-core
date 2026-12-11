//go:build sqlite_fts5

package sqlitestore

import (
	"context"
	"slices"
	"testing"

	"github.com/teatak/pudding-core/internal/store"
)

func TestSearchMessagesUsesFTS5AndSessionScope(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	createTestSession(t, st, "sess_a")
	createTestSession(t, st, "sess_b")

	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_a",
		TurnID:          "turn_a",
		UserMessageID:   "msg_a_user",
		ClientMessageID: "client_a",
		UserText:        "我们讨论过 Device Analytics Dashboard 的导入。",
	}); err != nil {
		t.Fatal(err)
	}
	finished, err := st.FinishTurn(ctx, store.FinishTurnInput{
		TurnID:         "turn_a",
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart("Dashboard 需要先解析 HTML, 再提取指标。"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_b",
		TurnID:          "turn_b",
		UserMessageID:   "msg_b_user",
		ClientMessageID: "client_b",
		UserText:        "Dashboard in another session should not leak.",
	}); err != nil {
		t.Fatal(err)
	}

	hits, err := st.SearchMessages(ctx, store.MessageSearchInput{
		SessionID: "sess_a",
		Query:     "Dashboard",
		Limit:     10,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, hit := range hits {
		got = append(got, hit.ID)
		if hit.SessionID != "sess_a" {
			t.Fatalf("search leaked another session: %+v", hit)
		}
	}
	want := []string{"msg_a_user", finished.AssistantMessage.ID}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("matched message IDs %v, want user and assistant messages %v", got, want)
	}

	literalHits, err := st.SearchMessages(ctx, store.MessageSearchInput{
		SessionID: "sess_a",
		Query:     "Device Analytics Dashboard",
		Limit:     10,
		Literal:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(literalHits) == 0 {
		t.Fatal("expected literal phrase hit")
	}

	literalHits, err = st.SearchMessages(ctx, store.MessageSearchInput{
		SessionID: "sess_a",
		Query:     `Device "Analytics" Dashboard`,
		Limit:     10,
		Literal:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(literalHits) == 0 {
		t.Fatal("punctuation in a natural-language query should not suppress matches")
	}
}

func TestLiteralSearchUsesSegmentedTermsAndMixedScript(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	createTestSession(t, st, "sess_segmented_search")

	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_segmented_search",
		TurnID:          "turn_segmented_exact",
		UserMessageID:   "msg_segmented_exact",
		ClientMessageID: "client_segmented_exact",
		UserText:        "DeepSeek模型的GPT4配置已经完成，法国队将在今晚参加一场重要比赛。",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{
		TurnID:         "turn_segmented_exact",
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart("配置完成。"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_segmented_search",
		TurnID:          "turn_segmented_partial",
		UserMessageID:   "msg_segmented_partial",
		ClientMessageID: "client_segmented_partial",
		UserText:        "比赛快开始了。",
	}); err != nil {
		t.Fatal(err)
	}

	for _, query := range []string{"DeepSeek模型GPT4", "配置DeepSeek", "法国比赛"} {
		hits, err := st.SearchMessages(ctx, store.MessageSearchInput{
			SessionID: "sess_segmented_search",
			Query:     query,
			Limit:     10,
			Literal:   true,
		})
		if err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		if len(hits) == 0 || hits[0].ID != "msg_segmented_exact" {
			t.Fatalf("search %q returned %+v, want exact segmented hit first", query, hits)
		}
	}
}

func TestDeleteSessionRepairsMessagesFTS5(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	createTestSession(t, st, "sess_fts_repair")
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_fts_repair",
		TurnID:          "turn_fts_repair",
		UserMessageID:   "msg_fts_repair_user",
		ClientMessageID: "client_fts_repair",
		UserText:        "message that should be indexed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{
		TurnID:         "turn_fts_repair",
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart("assistant indexed text"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`DROP TABLE messages_fts`); err != nil {
		t.Fatal(err)
	}

	if err := st.DeleteSession(ctx, "sess_fts_repair"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id='sess_fts_repair'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("session should be deleted after fts repair, count=%d", count)
	}
}

func TestSearchMessagesFTS5HandlesPunctuatedTokensAndSyntaxFallback(t *testing.T) {
	st, _ := openTestStore(t)
	ctx := context.Background()
	const session = "sess_fts_punct"
	createTestSession(t, st, session)
	createTestSession(t, st, "other")
	for _, msg := range []struct{ session, id, text string }{
		{session, "release", "Ship v0.23.1 to the Windows Store using scripts/notarize.mjs."},
		{session, "next", "v0.24 connects to http://localhost:3000"},
		{session, "noise", "Choose tea or coffee for 23 people."},
		{session, "auth", "Open app/(auth)/page.tsx"},
		{session, "profile", "Open app/(profile)/page.tsx"},
		{session, "signed", "C# 客户端需要签名和公证"},
		{session, "unsigned", "C# client only"},
		{session, "cpp", "C++ client only"},
		{session, "start", "deploy now"},
		{session, "near", "rollback deploy now"},
		{session, "far", "rollback after all the integration checks and then deploy"},
		{session, "example", "The query example is NEAR(cyan yellow, many)."},
		{"other", "other-match", "v0.23.1 C# 签名 app/(auth)/page.tsx"},
	} {
		turn := "turn_" + msg.id
		if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
			SessionID: msg.session, TurnID: turn, UserMessageID: msg.id, ClientMessageID: "client_" + msg.id, UserText: msg.text,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: turn, Status: store.TurnCompleted}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"v0.23.1 OR v0.24 OR Windows OR Store OR 签名 OR 公证", []string{"next", "release", "signed"}},
		{"scripts/notarize.mjs", []string{"release"}},
		{"http://localhost:3000", []string{"next"}},
		{"app/(auth)/page.tsx", []string{"auth"}},
		{"app/(missing)/page.tsx", nil},
		{`"v0.23.1`, []string{"release"}},
		{"v0.23.1 OR", []string{"release"}},
		{"^deploy OR v0.23.1", []string{"release", "start"}},
		{"^ deploy OR 签名", []string{"signed", "start"}},
		{"text:rollback OR v0.23.1", []string{"far", "near", "release"}},
		{"NEAR(rollback deploy, 5) OR v0.23.1", []string{"near", "release"}},
		{"NEAR (rollback deploy, 5) OR 签名", []string{"near", "signed"}},
		{"depl + ploy OR 签名", []string{"far", "near", "signed", "start"}},
		{"C#", []string{"signed", "unsigned"}},
		{`"C#"`, []string{"signed", "unsigned"}},
		{"签名", []string{"signed"}},
		{"v0.23.1 OR 签名", []string{"release", "signed"}},
		{"C# AND 签名", []string{"signed"}},
		{"C# NOT 签名", []string{"unsigned"}},
		{"text : (签名 OR 公证)", []string{"signed"}},
		{"(签名 OR C++) AND client", []string{"cpp"}},
		{"NEAR(rollback deploy, many)", nil},
		{"NEAR(cyan yellow, many) OR 签名", []string{"example", "signed"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			hits, err := st.SearchMessages(ctx, store.MessageSearchInput{SessionID: session, Query: tc.query})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, hit := range hits {
				got = append(got, hit.ID)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("matched message IDs %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("mixed search preserves indexed relevance before applying the limit", func(t *testing.T) {
		for _, query := range []string{"rollback", "rollback OR 签字"} {
			hits, err := st.SearchMessages(ctx, store.MessageSearchInput{SessionID: session, Query: query, Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) != 1 {
				t.Fatalf("search %q returned %d hits, want 1", query, len(hits))
			}
			if hits[0].ID != "near" {
				t.Fatalf("search %q returned %q, want the highest-ranked message %q", query, hits[0].ID, "near")
			}
		}
	})
}

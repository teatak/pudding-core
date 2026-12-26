package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
)

func TestScheduledTaskHTTPAdmissionScopeAndHistory(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	hub := event.NewHub()
	for _, id := range []string{"target", "other"} {
		if err := st.CreateSession(ctx, &store.Session{ID: id, Title: id, Provider: "mock", Model: "model"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateChildSession(ctx, "target", &store.Session{ID: "child", Provider: "mock", Model: "model"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutProviderProfile(ctx, &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "model"}}}); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(st, hub, registry.Static(mock.New()), st)
	defer eng.Stop()
	defer eng.Wait()
	handler := New(eng, st, st, hub).Handler(testToken, nil)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	body := `{"sessionID":"target","requestID":"create","name":"Check","prompt":"Check the project","schedule":{"kind":"once","timezone":"UTC"},"delaySeconds":60}`
	response := request("POST", "/scheduled-tasks", body)
	if response.Code != 201 {
		t.Fatal(response.Code, response.Body.String())
	}
	newBody := strings.Replace(body, `"sessionID":"target"`, `"newSession":{"provider":"mock","model":"model"}`, 1)
	created := request("POST", "/scheduled-tasks", newBody)
	if created.Code != 201 {
		t.Fatal(created.Code, created.Body.String())
	}
	var newTask store.ScheduledTask
	if err := json.Unmarshal(created.Body.Bytes(), &newTask); err != nil {
		t.Fatal(err)
	}
	newSession, err := st.GetSession(ctx, newTask.SessionID)
	if err != nil || newSession.Title != "Check" || newSession.ActiveMode != store.ModeChat {
		t.Fatalf("new session: %+v %v", newSession, err)
	}
	for _, invalid := range []string{
		strings.Replace(body, `"sessionID":"target",`, "", 1),
		strings.Replace(newBody, `"newSession":`, `"sessionID":"target","newSession":`, 1),
		strings.Replace(newBody, `"model":"model"`, `"model":""`, 1),
	} {
		if response := request("POST", "/scheduled-tasks", invalid); response.Code != 400 {
			t.Fatal("invalid target admitted", response.Code, response.Body.String())
		}
	}
	var task store.ScheduledTask
	if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if response = request("POST", "/scheduled-tasks", strings.Replace(body, "target", "child", 1)); response.Code != 400 {
		t.Fatal("child admission", response.Code, response.Body.String())
	}
	if response = request("PATCH", "/scheduled-tasks/"+task.ID, `{"revision":0,"enabled":false}`); response.Code != 409 {
		t.Fatal("stale edit", response.Code)
	}
	var conflict struct {
		Error           string              `json:"error"`
		CurrentRevision int64               `json:"currentRevision"`
		Current         store.ScheduledTask `json:"current"`
		Executed        bool                `json:"executed"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &conflict); err != nil || conflict.Error != "schedule_conflict" || conflict.CurrentRevision != task.Revision || conflict.Current.ID != task.ID || !conflict.Current.Enabled || conflict.Executed {
		t.Fatalf("conflict details: %s %v", response.Body.String(), err)
	}
	response = request("POST", "/scheduled-tasks/"+task.ID+"/runs", `{"requestID":"run"}`)
	if response.Code != 202 {
		t.Fatal(response.Code, response.Body.String())
	}
	var run engine.ScheduledRunView
	if err := json.Unmarshal(response.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	if response = request("GET", "/sessions/other/scheduled-task-runs/"+run.ID, ""); response.Code != 404 {
		t.Fatal("cross-session run leaked", response.Code)
	}
	response = request("GET", "/scheduled-tasks/"+task.ID+"/runs", "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"status":"completed"`) {
		t.Fatal(response.Code, response.Body.String())
	}
	// Converting a completed task changes the next trigger, not its past run.
	path := "/scheduled-tasks/" + task.ID
	start := time.Now().UTC().AddDate(0, 1, 0).Truncate(time.Minute)
	end := start.AddDate(0, 0, 8)
	for _, tc := range []struct {
		expr   string
		status int
	}{{"0 25 * * *", 400}, {"0 9,18 * * 1-5", 200}} {
		response = request("PATCH", path, `{"revision":1,"schedule":{"kind":"cron","timezone":"Asia/Shanghai","cron":"`+tc.expr+`","startsAt":"`+start.Format(time.RFC3339)+`","endsAt":"`+end.Format(time.RFC3339)+`"}}`)
		if response.Code != tc.status {
			t.Fatal(response.Code, response.Body.String())
		}
	}
	response = request("GET", path, "")
	var edited store.ScheduledTask
	if err := json.Unmarshal(response.Body.Bytes(), &edited); err != nil || edited.Schedule.Kind != "cron" || edited.Schedule.Cron != "0 9,18 * * 1-5" || edited.NextAt == nil || edited.Revision != 2 {
		t.Fatal(response.Body.String(), err)
	}
	if edited.Schedule.StartsAt == nil || edited.Schedule.EndsAt == nil || !edited.Schedule.StartsAt.Equal(start) || !edited.Schedule.EndsAt.Equal(end) || edited.NextAt.Before(start) || edited.NextAt.After(end) {
		t.Fatalf("scheduled window lost: %s", response.Body.String())
	}
	if history := request("GET", path+"/runs", ""); history.Code != 200 || !strings.Contains(history.Body.String(), `"kind":"once"`) {
		t.Fatalf("previous rule lost: %s", history.Body.String())
	}
	if _, err := st.ArchiveSession(ctx, "target"); err != nil {
		t.Fatal(err)
	}
	response = request("GET", "/scheduled-tasks", "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"state":"paused"`) || !strings.Contains(response.Body.String(), `"sessionArchived":true`) {
		t.Fatal("archived history", response.Code, response.Body.String())
	}
}

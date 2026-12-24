package codexruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/store"
)

func TestCredentialHelperIsScopedToItsProcess(t *testing.T) {
	var lookups atomic.Int32
	server, capability, err := serveAccessToken(func() (string, error) {
		lookups.Add(1)
		return "fixture-access", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	port, _, _ := strings.Cut(capability, ":")
	var out bytes.Buffer
	t.Setenv(tokenEnv, port+":wrong")
	if err := WriteAccessToken(&out); err == nil || out.Len() != 0 || lookups.Load() != 0 {
		t.Fatal("an unrelated helper accessed a turn credential")
	}
	t.Setenv(tokenEnv, capability)
	if err := WriteAccessToken(&out); err != nil || out.String() != "fixture-access" || lookups.Load() != 1 {
		t.Fatalf("per-turn helper failed: %v", err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := WriteAccessToken(&out); err == nil || out.Len() != 0 {
		t.Fatal("helper remained usable after the turn closed")
	}
}

func TestSteerAndInterruptCurrentNativeTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	c := &Client{in: w, messages: make(chan message, 10)}
	decoder := json.NewDecoder(r)
	read := func(want string) message {
		t.Helper()
		var m message
		if err := decoder.Decode(&m); err != nil || m.Method != want {
			t.Fatalf("wanted %s, received %s, %v", want, m.Method, err)
		}
		return m
	}
	steer := make(chan struct{}, 1)
	type outcome struct {
		result        Result
		err           error
		text, summary string
	}
	done := make(chan outcome, 1)
	go func() {
		var text, summary string
		result, err := c.Run(ctx, "thread-A", "chosen", "low", []Input{{Type: "text", Text: "initial"}}, Handlers{
			RequestSummary: true,
			Ready:          func() { steer <- struct{}{} }, Steering: steer,
			TakeSteers: func(seal bool) ([]Input, error) {
				if seal {
					return nil, nil
				}
				return []Input{{Type: "text", Text: "correction"}}, nil
			},
			Delta: func(thought bool, s string) error {
				if thought {
					summary += s
				} else {
					text += s
				}
				return nil
			},
		})
		done <- outcome{result, err, text, summary}
	}()
	m := read("turn/start")
	var start struct {
		ThreadID, Model, Effort, Summary string
		Input                            []Input
	}
	if err := json.Unmarshal(m.Params, &start); err != nil || start.ThreadID != "thread-A" || start.Model != "chosen" || start.Effort != "low" || start.Summary != "auto" || len(start.Input) != 1 || start.Input[0].Text != "initial" {
		t.Fatalf("unexpected start %s", m.Params)
	}
	notify := func(method, params string) { c.messages <- message{Method: method, Params: json.RawMessage(params)} }
	notify("item/agentMessage/delta", `{"threadId":"another","turnId":"native-B","delta":"wrong-thread"}`)
	notify("turn/completed", `{"threadId":"thread-A","turn":{"id":"old-turn","status":"completed"}}`)
	notify("item/reasoning/summaryTextDelta", `{"threadId":"thread-A","turnId":"native-B","delta":"outline"}`)
	notify("item/agentMessage/delta", `{"threadId":"thread-A","turnId":"native-B","delta":"partial"}`)
	c.messages <- message{ID: m.ID, Result: json.RawMessage(`{"turn":{"id":"native-B"}}`)}
	m = read("turn/steer")
	var guided struct {
		ThreadID, ExpectedTurnID string
		Input                    []Input
	}
	if err := json.Unmarshal(m.Params, &guided); err != nil || guided.ThreadID != "thread-A" || guided.ExpectedTurnID != "native-B" || len(guided.Input) != 1 || guided.Input[0].Text != "correction" {
		t.Fatalf("unexpected steer %s", m.Params)
	}
	c.messages <- message{ID: m.ID, Result: json.RawMessage(`{"turnId":"native-B"}`)}
	cancel()
	m = read("turn/interrupt")
	var interrupt struct{ ThreadID, TurnID string }
	if err := json.Unmarshal(m.Params, &interrupt); err != nil || interrupt.ThreadID != "thread-A" || interrupt.TurnID != "native-B" {
		t.Fatalf("unexpected interrupt %s", m.Params)
	}
	notify("turn/completed", `{"threadId":"thread-A","turn":{"id":"native-B","status":"interrupted"}}`)
	c.messages <- message{ID: m.ID, Result: json.RawMessage(`{}`)}
	select {
	case outcome := <-done:
		if outcome.err != nil || outcome.result.TurnID != "native-B" || outcome.result.Status != "interrupted" || outcome.text != "partial" || outcome.summary != "outline" {
			t.Fatalf("result %+v", outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("turn did not stop")
	}
}

type rpcOutput struct{ bytes.Buffer }

func (*rpcOutput) Close() error { return nil }

func TestThreadEnablesHostDiscoveryAndExecution(t *testing.T) {
	var out rpcOutput
	c := Client{in: &out, messages: make(chan message, 1)}
	c.messages <- message{ID: json.RawMessage("1"), Result: json.RawMessage(`{"thread":{"id":"thread-A"}}`)}
	if _, err := c.Thread(t.Context(), "thread-A", t.TempDir(), "model", "http://127.0.0.1/local-agent-mcp", store.ApprovalAsk); err != nil {
		t.Fatal(err)
	}
	var request struct {
		Params struct {
			Config map[string]map[string]struct {
				EnabledTools []string `json:"enabled_tools"`
			}
		}
	}
	if err := json.Unmarshal(out.Bytes(), &request); err != nil {
		t.Fatal(err)
	}
	servers := request.Params.Config["mcp_servers"]
	if len(servers) != 1 {
		t.Fatalf("unexpected MCP overrides: %v", servers)
	}
	names := servers["pudding_host"].EnabledTools
	slices.Sort(names)
	if !slices.Equal(names, []string{"discover_tools", "run_tool"}) {
		t.Fatalf("enabled host tools = %v", names)
	}
}

func TestHostedThreadRequiresConfirmedPolicy(t *testing.T) {
	for _, result := range []string{
		`{"thread":{"id":"A"}}`,
		`{"thread":{"id":"A"},"sandbox":{"type":"workspaceWrite","networkAccess":false},"approvalPolicy":"never"}`,
		`{"thread":{"id":"A"},"sandbox":{"type":"readOnly","networkAccess":true},"approvalPolicy":"never"}`,
		`{"thread":{"id":"A"},"sandbox":{"type":"readOnly","networkAccess":false},"approvalPolicy":"on-request"}`,
	} {
		for _, ephemeral := range []bool{false, true} {
			c := Client{in: &rpcOutput{}, messages: make(chan message, 1)}
			c.messages <- message{ID: json.RawMessage("1"), Result: json.RawMessage(result)}
			if id, err := c.HostedThread(t.Context(), "", t.TempDir(), "model", "http://127.0.0.1/local-agent-mcp", ephemeral); err == nil || id != "" {
				t.Fatalf("accepted orchestration policy %s", result)
			}
		}
	}
}

func TestThreadApprovalModes(t *testing.T) {
	for _, policy := range []struct {
		mode              store.ApprovalMode
		sandbox, approval string
	}{
		{store.ApprovalAsk, "read-only", "untrusted"},
		{store.ApprovalAuto, "workspace-write", "on-request"},
		{store.ApprovalFull, "danger-full-access", "never"},
	} {
		for _, prior := range []string{"", "thread-A"} {
			method := "thread/start"
			if prior != "" {
				method = "thread/resume"
			}
			t.Run(string(policy.mode)+"/"+method, func(t *testing.T) {
				var out rpcOutput
				c := Client{in: &out, messages: make(chan message, 1)}
				c.messages <- message{ID: json.RawMessage("1"), Result: json.RawMessage(`{"thread":{"id":"thread-A"}}`)}
				id, err := c.Thread(t.Context(), prior, t.TempDir(), "model", "", policy.mode)
				if err != nil || id != "thread-A" {
					t.Fatalf("thread = %q, err = %v", id, err)
				}
				var request struct {
					Method string
					Params struct{ ThreadID, Sandbox, ApprovalPolicy, ApprovalsReviewer string }
				}
				if err := json.Unmarshal(out.Bytes(), &request); err != nil {
					t.Fatal(err)
				}
				p := request.Params
				if request.Method != method || p.ThreadID != prior || p.Sandbox != policy.sandbox || p.ApprovalPolicy != policy.approval || p.ApprovalsReviewer != "user" {
					t.Fatalf("unexpected thread request: %s", out.Bytes())
				}
			})
		}
	}
}

func TestNativeToolApprovalRouting(t *testing.T) {
	for _, tc := range []struct {
		thread, turn, method string
		cancelled, ask       bool
	}{
		{"mine", "active", "item/commandExecution/requestApproval", false, true},
		{"mine", "active", "item/fileChange/requestApproval", false, true},
		{"other", "active", "item/fileChange/requestApproval", false, false},
		{"mine", "prior", "item/commandExecution/requestApproval", false, false},
		{"mine", "active", "item/commandExecution/requestApproval", true, false},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		if tc.cancelled {
			cancel()
		}
		out := new(rpcOutput)
		c := Client{in: out}
		params, _ := json.Marshal(Approval{ThreadID: tc.thread, TurnID: tc.turn, ItemID: "item-A", Command: "echo hello"})
		asked := false
		err := c.answerApproval(ctx, "mine", "active", message{ID: json.RawMessage("7"), Method: tc.method, Params: params},
			func(_ context.Context, method string, p Approval) string {
				asked = true
				if method != tc.method || p.ItemID != "item-A" {
					t.Fatal("wrong approval target")
				}
				return "decline"
			})
		cancel()
		var answer struct {
			ID     int
			Result struct{ Decision string }
		}
		want := "cancel"
		if tc.ask {
			want = "decline"
		}
		if err != nil || json.Unmarshal(out.Bytes(), &answer) != nil || asked != tc.ask || answer.ID != 7 || answer.Result.Decision != want {
			t.Errorf("%+v: %s, %v", tc, out.String(), err)
		}
	}
}

func TestApprovalAllowsCommandReview(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{"command":"echo hello"}`, true},
		{`{"kind":"command","availableDecisions":["accept","acceptForSession"],"networkApprovalContext":null,"additionalPermissions":null}`, true},
		{`{"kind":"command","availableDecisions":["acceptForSession","cancel"]}`, false},
		{`{"kind":"humanCommand","availableDecisions":["accept"]}`, false},
		{`{"kind":"writeStdin"}`, false},
		{`{"networkApprovalContext":{"host":"example.org"}}`, false},
		{`{"additionalPermissions":{"fileSystem":{"write":["/tmp/example"]}}}`, false},
		{`{"grantRoot":"/tmp/example"}`, false},
	} {
		var p Approval
		if err := json.Unmarshal([]byte(tc.raw), &p); err != nil {
			t.Fatal(err)
		}
		if p.AllowsCommandReview() != tc.want {
			t.Errorf("wrong review eligibility for %s", tc.raw)
		}
	}
}

func TestApprovalAllowsSessionDecision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		raw    string
		want   bool
	}{
		{
			name:   "command with execpolicy amendment",
			method: "item/commandExecution/requestApproval",
			raw:    `{"kind":"command","availableDecisions":["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["echo","hi"]}},"cancel"]}`,
			want:   true,
		},
		{
			name:   "command with explicit acceptForSession",
			method: "item/commandExecution/requestApproval",
			raw:    `{"kind":"command","availableDecisions":["accept","acceptForSession","decline"]}`,
			want:   true,
		},
		{
			name:   "command with omitted availableDecisions",
			method: "item/commandExecution/requestApproval",
			raw:    `{"command":"git status"}`,
			want:   true,
		},
		{
			name:   "command restricted to accept/decline/cancel",
			method: "item/commandExecution/requestApproval",
			raw:    `{"kind":"command","availableDecisions":["accept","decline","cancel"]}`,
			want:   false,
		},
		{
			name:   "managed humanCommand checkpoint",
			method: "item/commandExecution/requestApproval",
			raw:    `{"kind":"humanCommand","availableDecisions":["accept","acceptForSession","cancel"]}`,
			want:   false,
		},
		{
			name:   "writeStdin prompt",
			method: "item/commandExecution/requestApproval",
			raw:    `{"kind":"writeStdin"}`,
			want:   false,
		},
		{
			name:   "fileChange prompt",
			method: "item/fileChange/requestApproval",
			raw:    `{"grantRoot":"/tmp/proj"}`,
			want:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p Approval
			if err := json.Unmarshal([]byte(tc.raw), &p); err != nil {
				t.Fatal(err)
			}
			if got := p.AllowsSessionDecision(tc.method); got != tc.want {
				t.Fatalf("AllowsSessionDecision(%s) = %v, want %v", tc.method, got, tc.want)
			}
		})
	}
}

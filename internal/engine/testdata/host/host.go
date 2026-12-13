package host

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func Call(url, token, tool string, args any) ([]string, error) {
	raw, err := json.Marshal(map[string]any{"id": 1, "jsonrpc": "2.0", "method": "tools/call", "params": map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": tool, "arguments": args}}})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var msg struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
		Error json.RawMessage
	}
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		return nil, err
	}
	if msg.Result.IsError || len(msg.Result.Content) == 0 {
		return nil, fmt.Errorf("%s: %s %+v", tool, msg.Error, msg.Result.Content)
	}
	var contents []string
	for _, item := range msg.Result.Content {
		contents = append(contents, item.Text)
	}
	return contents, nil
}

const Plan = "# Demo\nChange notes.txt only.\n\nVerify with a read.\n"

const InspectPlan = "# Revised\nRead notes.txt without modifying it.\n"

const ReworkPlan = "# Correct notes.txt\nThe original line remains. Patch that line and verify it.\n"

func GapReceipt(input string) string {
	var gap string
	switch {
	case strings.Contains(input, ReworkPlan):
		gap = "revision failed"
	case strings.Contains(input, "handoff fixture rework"):
		gap = "request revision"
	case strings.Contains(input, "handoff fixture takeover"):
		gap = "small repair"
	default:
		return ""
	}
	return fmt.Sprintf(`{"status":"blocked","summary":"fixture gap %s","verification":[],"remaining":["patch notes"]}`, gap)
}

// Review a simulated gap in the executor's work from the original planner thread.
func ReviewGap(url, token, input string) (string, error) {
	if strings.Contains(input, "request revision") {
		if _, err := VerifyNotes(url, token, "original"); err != nil {
			return "", err
		}
		_, err := Call(url, token, "builtin_handoff_execution", map[string]string{"plan": ReworkPlan})
		return "", err
	}
	if strings.Contains(input, "revision failed") {
		if _, err := Call(url, token, "builtin_handoff_execution", map[string]string{"plan": "third attempt"}); err == nil {
			return "", fmt.Errorf("extra revision accepted")
		}
	}
	if err := Direct(url, token); err != nil {
		return "", err
	}
	if _, err := Call(url, token, "builtin_handoff_execution", map[string]string{"plan": "after repair"}); err == nil {
		return "", fmt.Errorf("handoff accepted after takeover")
	}
	return "planner verified repair", nil
}

func CheckReadOnly(url, token string) error {
	if _, err := Call(url, token, "builtin_file_write", map[string]string{"scope": "project", "path": "forbidden.txt", "content": "wrong"}); err == nil {
		return fmt.Errorf("write allowed after handoff")
	}
	return nil
}

func SubmitPlan(url, token string) error {
	if _, err := Call(url, token, "builtin_submit_review", map[string]string{"status": "blocked", "summary": "wrong role"}); err == nil {
		return fmt.Errorf("planner submitted its own review")
	}
	args := map[string]string{"plan": Plan}
	if _, err := Call(url, token, "builtin_handoff_execution", args); err != nil {
		return err
	}
	if _, err := Call(url, token, "builtin_handoff_execution", args); err == nil {
		return fmt.Errorf("duplicate plan accepted")
	}
	return CheckReadOnly(url, token)
}

func SubmitReview(url, token, receipt string) error {
	args := json.RawMessage(receipt)
	_, err := Call(url, token, "builtin_submit_review", args)
	// MCP mirrors the review status, even for a correctly submitted blocker.
	if strings.Contains(receipt, `"status":"blocked"`) {
		if err == nil || !strings.Contains(err.Error(), `"status":"blocked"`) {
			return fmt.Errorf("expected a blocked review, got %v", err)
		}
	} else if err != nil {
		return err
	}
	if _, err := Call(url, token, "builtin_submit_review", args); err == nil {
		return fmt.Errorf("duplicate review accepted")
	}
	return CheckReadOnly(url, token)
}

func patchNotes(url, token string) error {
	blocks, err := Call(url, token, "builtin_file_patch", map[string]string{"scope": "project", "path": "notes.txt", "old_text": "original", "new_text": "verified"})
	if strings.Contains(strings.Join(blocks, ""), "[verification ID: ") {
		return fmt.Errorf("patch was advertised as verification")
	}
	return err
}

func Direct(url, token string) error {
	if err := patchNotes(url, token); err != nil {
		return err
	}
	_, err := VerifyNotes(url, token, "verified")
	return err
}

func Execute(url, token, input string) (string, error) {
	if strings.HasSuffix(input, ReworkPlan) {
		if strings.Contains(input, "handoff fixture ") || strings.Contains(input, "private lead history") {
			return "", fmt.Errorf("replayed history on revision")
		}
		return GapReceipt(input), nil
	}
	if !strings.Contains(input, "handoff fixture ") || strings.Contains(input, "private lead history") || !strings.HasSuffix(input, Plan) {
		return "", fmt.Errorf("incorrect execution context")
	}
	if _, err := Call(url, token, "builtin_handoff_execution", map[string]string{"plan": "nested"}); err == nil {
		return "", fmt.Errorf("executor delegated recursively")
	}
	if receipt := GapReceipt(input); receipt != "" {
		return receipt, nil
	}
	if err := patchNotes(url, token); err != nil {
		// Only the explicit interruption scenarios expect no review.
		for _, action := range []string{"deny", "cancel", "steer", "revise"} {
			if strings.Contains(input, "handoff fixture "+action) {
				return "", nil
			}
		}
		return "", err
	}
	return VerifyNotes(url, token, "verified")
}

// A reused process already saw the user message during planning. Supply it
// from fixture memory only, never from a duplicate in the execution prompt.
func SharedInput(user, request string) string {
	if strings.Contains(request, "handoff fixture ") || strings.Contains(request, "private lead history") ||
		!strings.Contains(request, "builtin_submit_review") {
		panic("shared executor received replayed input or lacked review instructions")
	}
	if strings.HasSuffix(request, ReworkPlan) {
		return request
	}
	return user + "\n" + request
}

func VerifyNotes(url, token, want string) (string, error) {
	blocks, err := Call(url, token, "builtin_file_slice", map[string]string{"scope": "project", "path": "notes.txt"})
	if err != nil || !strings.Contains(blocks[0], want) {
		return "", fmt.Errorf("verification failed: %v", err)
	}
	_, tail, _ := strings.Cut(strings.Join(blocks, ""), "[verification ID: ")
	id, _, _ := strings.Cut(tail, "]")
	return fmt.Sprintf(`{"status":"completed","summary":"fixture verified","verification":[%q],"remaining":[]}`, id), nil
}

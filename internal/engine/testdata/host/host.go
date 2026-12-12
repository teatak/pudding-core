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

func CheckReadOnly(url, token string) error {
	if _, err := Call(url, token, "builtin_file_write", map[string]string{"scope": "project", "path": "forbidden.txt", "content": "wrong"}); err == nil {
		return fmt.Errorf("lead was allowed to write after handoff")
	}
	return nil
}

func SubmitPlan(url, token string) error {
	args := map[string]string{"plan": Plan}
	if _, err := Call(url, token, "builtin_exit_plan_mode", args); err != nil {
		return err
	}
	if _, err := Call(url, token, "builtin_exit_plan_mode", args); err == nil {
		return fmt.Errorf("duplicate plan accepted")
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
	if !strings.Contains(input, "handoff fixture ") || strings.Contains(input, "private lead history") || !strings.HasSuffix(input, Plan) {
		return "", fmt.Errorf("incorrect execution context")
	}
	if _, err := Call(url, token, "builtin_exit_plan_mode", map[string]string{"plan": "nested"}); err == nil {
		return "", fmt.Errorf("executor delegated recursively")
	}
	if err := patchNotes(url, token); err != nil {
		return `{"status":"blocked","summary":"approval denied"}`, nil
	}
	return VerifyNotes(url, token, "verified")
}

func VerifyNotes(url, token, want string) (string, error) {
	blocks, err := Call(url, token, "builtin_file_read", map[string]string{"scope": "project", "path": "notes.txt"})
	if err != nil || !strings.Contains(blocks[0], want) {
		return "", fmt.Errorf("verification failed: %v", err)
	}
	_, tail, _ := strings.Cut(strings.Join(blocks, ""), "[verification ID: ")
	id, _, _ := strings.Cut(tail, "]")
	return fmt.Sprintf(`{"status":"completed","summary":"fixture verified","verification":[%q]}`, id), nil
}

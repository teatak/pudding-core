package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/teatak/pudding-core/internal/agentprocess"
)

// Expose only credit counters. Account IDs, links and the daemon session do
// not belong in the picker. A plan expiry is not a quota reset.
type CreditQuota struct {
	Credits   []CreditBucket `json:"credits"`
	ExpiresAt *time.Time     `json:"expiresAt,omitempty"`
}

type CreditBucket struct {
	Kind      string   `json:"kind"`
	Remaining float64  `json:"remaining"`
	Total     *float64 `json:"total,omitempty"`
}

type qoderBucket struct {
	Total     *float64
	Cap       *float64
	Remaining *float64
	Available *bool
}

type qoderUsage struct {
	UserQuota, AddOnQuota, OrgResourcePackage qoderBucket
	ExpiresAt                                 int64
}

func (usage qoderUsage) snapshot() (CreditQuota, error) {
	var out CreditQuota
	add := func(kind string, b qoderBucket, total *float64) {
		if b.Remaining == nil || *b.Remaining < 0 || b.Available != nil && !*b.Available {
			return
		}
		if total != nil && *total <= 0 {
			if *b.Remaining == 0 && kind != "plan" {
				return
			}
			total = nil
		}
		out.Credits = append(out.Credits, CreditBucket{Kind: kind, Remaining: *b.Remaining, Total: total})
	}
	add("plan", usage.UserQuota, usage.UserQuota.Total)
	add("addon", usage.AddOnQuota, usage.AddOnQuota.Total)
	add("organization", usage.OrgResourcePackage, usage.OrgResourcePackage.Cap)
	if len(out.Credits) == 0 {
		return CreditQuota{}, errors.New("Qoder did not report account credits")
	}
	if usage.ExpiresAt > 0 {
		expiry := time.UnixMilli(usage.ExpiresAt).UTC()
		if expiry.Year() <= 9999 {
			out.ExpiresAt = &expiry
		}
	}
	return out, nil
}

// Qoder Agent SDK daemon protocol v2. Query the signed-in CLI directly,
// without opening an agent session, sending /usage as a prompt or loading MCP.
func (a Agent) ReadQoderQuota(ctx context.Context) (CreditQuota, error) {
	if a.Provider != QoderCNProvider && a.Provider != QoderProvider {
		return CreditQuota{}, errors.New("unsupported quota provider")
	}
	paths := a.Candidates()
	if len(paths) == 0 {
		return CreditQuota{}, ErrQuotaCLIUnavailable
	}
	dir, err := os.MkdirTemp("", "pudding-qoder-quota-")
	if err != nil {
		return CreditQuota{}, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, paths[0], "--sdk")
	cmd.Dir = dir
	a.applyEnvironment(cmd)
	cmd.Env = append(cmd.Environ(), "QODER_AGENT_SDK_DAEMON=1")
	agentprocess.Configure(cmd)
	cmd.Cancel = func() error { return agentprocess.Terminate(cmd) }
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return CreditQuota{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return CreditQuota{}, err
	}
	if err := cmd.Start(); err != nil {
		return CreditQuota{}, err
	}
	usage, err := queryQoderUsage(stdin, stdout)
	stdin.Close()
	if err != nil {
		cancel()
	}
	// On successful daemon.shutdown, let the CLI finish its own cleanup.
	waitErr := cmd.Wait()
	if err != nil {
		return CreditQuota{}, err
	}
	if waitErr != nil {
		return CreditQuota{}, waitErr
	}
	return usage.snapshot()
}

func queryQoderUsage(stdin io.Writer, stdout io.Reader) (qoderUsage, error) {
	enc, dec := json.NewEncoder(stdin), json.NewDecoder(stdout)
	call := func(id string, request map[string]any, result any) error {
		request["type"] = "daemon." + id
		if err := enc.Encode(map[string]any{"type": "control_request", "request_id": id, "request": request}); err != nil {
			return err
		}
		var frame struct {
			Type     string
			Response struct {
				Subtype  string
				ID       string `json:"request_id"`
				Response json.RawMessage
			}
		}
		if err := dec.Decode(&frame); err != nil {
			return err
		}
		if frame.Type != "control_response" || frame.Response.ID != id || frame.Response.Subtype != "success" {
			return errors.New("Qoder daemon failed " + id)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(frame.Response.Response, result)
	}
	var init struct {
		Version      int `json:"daemon_protocol_version"`
		Capabilities []string
	}
	if err := call("initialize", map[string]any{
		"daemon_protocol_version": 2, "sdk_version": "1.0.63", "capabilities": []string{"multi_session_v2"},
		"auth": map[string]string{"type": "qodercli"},
	}, &init); err != nil {
		return qoderUsage{}, err
	}
	if init.Version != 2 || !slices.Contains(init.Capabilities, "daemon_queries_v1") {
		return qoderUsage{}, errors.New("Qoder daemon does not support quota queries")
	}
	var result struct{ Usage qoderUsage }
	if err := call("get_usage_info", map[string]any{}, &result); err != nil {
		return qoderUsage{}, err
	}
	if err := call("shutdown", map[string]any{}, nil); err != nil {
		return qoderUsage{}, err
	}
	return result.Usage, nil
}

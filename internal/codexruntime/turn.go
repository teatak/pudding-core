package codexruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type Input struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
}
type Tokens struct{ TotalTokens, InputTokens, CachedInputTokens, CacheWriteInputTokens, OutputTokens, ReasoningOutputTokens int }

func (t Tokens) since(previous Tokens) Tokens {
	return Tokens{
		TotalTokens:           t.TotalTokens - previous.TotalTokens,
		InputTokens:           t.InputTokens - previous.InputTokens,
		CachedInputTokens:     t.CachedInputTokens - previous.CachedInputTokens,
		CacheWriteInputTokens: t.CacheWriteInputTokens - previous.CacheWriteInputTokens,
		OutputTokens:          t.OutputTokens - previous.OutputTokens,
		ReasoningOutputTokens: t.ReasoningOutputTokens - previous.ReasoningOutputTokens,
	}
}

type Usage struct {
	Last               Tokens
	Total              Tokens
	ModelContextWindow int
}
type Result struct {
	TurnID   string
	Status   string
	Usage    Usage
	HasUsage bool
}
type Handlers struct {
	RequestSummary      bool
	PreviousTotalTokens int
	TurnDiff            func(string)
	RecordUsage         func(Tokens)
	Tool                func(item Item, raw json.RawMessage, completed bool) error
	Approval            func(context.Context, string, Approval) string
	Ready               func()
	Delta               func(thought bool, text string) error
	Steering            <-chan struct{}
	TakeSteers          func(seal bool) ([]Input, error)
}
type turn struct {
	ID, Status string
	Error      *struct{ Message string }
}
type notification struct {
	ThreadID, TurnID, ItemID, Delta, Diff string
	Item                                  json.RawMessage
	Turn                                  turn
	TokenUsage                            Usage
}

func (c *Client) Run(ctx context.Context, thread, model, effort string, input []Input, h Handlers) (Result, error) {
	c.setActive(true)
	defer c.setActive(false)
	var res Result
	params := map[string]any{"threadId": thread, "model": model, "input": input}
	if effort != "" {
		params["effort"] = effort
	}
	if h.RequestSummary {
		params["summary"] = "auto"
	}
	var start struct{ Turn turn }
	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := c.call(startCtx, "turn/start", params, &start)
	cancel()
	if err != nil {
		return res, err
	}
	id := start.Turn.ID
	if id == "" {
		return res, errors.New("Codex did not return a turn ID")
	}
	res.TurnID = id
	h.Ready()
	// Use the returned native ID for every steer and interrupt. No request is replayed.
	steer := func() error {
		inputs, err := h.TakeSteers(false)
		if err != nil || len(inputs) == 0 {
			return err
		}
		req, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var ack struct{ TurnID string }
		err = c.call(req, "turn/steer", map[string]any{"threadId": thread, "expectedTurnId": id, "input": inputs}, &ack)
		if err == nil && ack.TurnID != id {
			return errors.New("Codex acknowledged a different turn")
		}
		return err
	}
	var stopTimer <-chan time.Time
	stopping := false
	for {
		if ctx.Err() != nil && !stopping {
			stopping = true
			limit, done := context.WithTimeout(context.Background(), 4*time.Second)
			err = c.call(limit, "turn/interrupt", map[string]string{"threadId": thread, "turnId": id}, nil)
			done()
			if err != nil {
				return res, err
			}
			stopTimer = time.After(4 * time.Second)
		}
		var m message
		if len(c.queued) > 0 {
			m = c.queued[0]
			c.queued = c.queued[1:]
		} else {
			var cancelled <-chan struct{}
			var steering <-chan struct{}
			if !stopping {
				cancelled = ctx.Done()
				steering = h.Steering
			}
			select {
			case <-cancelled:
				continue
			case <-stopTimer:
				return res, errors.New("Codex did not confirm interruption")
			case <-steering:
				if err = steer(); err != nil && ctx.Err() == nil {
					return res, err
				}
				continue
			case next, ok := <-c.messages:
				if !ok {
					return res, c.err
				}
				m = next
			}
		}
		if m.Method == "" {
			continue
		}
		if len(m.ID) > 0 {
			if err = c.answerApproval(ctx, thread, id, m, h.Approval); err != nil {
				return res, err
			}
			continue
		}
		var p notification
		switch m.Method {
		case "turn/diff/updated", "item/started", "item/completed", "item/agentMessage/delta", "item/reasoning/summaryTextDelta", "thread/tokenUsage/updated", "turn/completed":
		default:
			continue
		}
		if err = json.Unmarshal(m.Params, &p); err != nil {
			return res, err
		}
		if p.ThreadID != thread {
			continue
		}
		if m.Method == "turn/completed" {
			if p.Turn.ID != id {
				continue
			}
			remaining, err := h.TakeSteers(true)
			if err != nil {
				return res, err
			}
			res.Status = p.Turn.Status
			if len(remaining) > 0 && res.Status == "completed" {
				return res, errors.New("Codex finished before it received the last steering message")
			}
			if p.Turn.Error != nil {
				return res, fmt.Errorf("Codex: %s", p.Turn.Error.Message)
			}
			return res, nil
		}
		if p.TurnID != id {
			continue
		}
		if m.Method == "turn/diff/updated" {
			if h.TurnDiff != nil {
				h.TurnDiff(p.Diff)
			}
			continue
		}
		if m.Method == "item/started" || m.Method == "item/completed" {
			if h.Tool != nil {
				var item Item
				if err = json.Unmarshal(p.Item, &item); err != nil {
					return res, err
				}
				if err = h.Tool(item, p.Item, m.Method == "item/completed"); err != nil {
					return res, err
				}
			}
			continue
		}
		if m.Method == "thread/tokenUsage/updated" {
			// A resumed thread already has a lifetime total. Start with this
			// call, then take deltas between snapshots belonging to this turn.
			previous := h.PreviousTotalTokens
			spent := p.TokenUsage.Last
			if res.HasUsage {
				previous = res.Usage.Total.TotalTokens
				if p.TokenUsage.Total.TotalTokens > previous {
					spent = p.TokenUsage.Total.since(res.Usage.Total)
				}
			}
			if h.RecordUsage != nil && p.TokenUsage.Total.TotalTokens != previous {
				h.RecordUsage(spent)
			}
			res.Usage = p.TokenUsage
			res.HasUsage = true
			continue
		}
		if p.Delta != "" {
			if err = h.Delta(m.Method != "item/agentMessage/delta", p.Delta); err != nil {
				return res, err
			}
		}
	}
}

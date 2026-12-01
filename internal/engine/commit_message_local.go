package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/codexruntime"
)

// Drafts have their own working directory, agent context and lifetime. They
// receive only the selected diff and cannot call back through Pudding MCP.
func (e *Engine) localCommitMessage(ctx context.Context, providerID, model, prompt string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	root, err := os.MkdirTemp("", "pudding-commit-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(root)
	cwd := filepath.Join(root, "work")
	if err := os.Mkdir(cwd, 0700); err != nil {
		return "", err
	}
	var result string
	switch providerID {
	case acp.Provider:
		result, err = e.agyCommitMessage(ctx, cwd, model, prompt)
	case codexaccount.Provider:
		result, err = e.codexCommitMessage(ctx, cwd, filepath.Join(root, "codex"), model, prompt)
	default:
		return "", ErrNoModel
	}
	if err != nil {
		return "", err
	}
	result = cleanCommitMessage(result)
	if result == "" {
		return "", errors.New("agent returned an empty commit message")
	}
	return result, nil
}

func (e *Engine) agyCommitMessage(ctx context.Context, cwd, model, prompt string) (string, error) {
	paths := e.localAgentCandidates()
	if len(paths) == 0 {
		return "", ErrNoModel
	}
	c, err := acp.Open(ctx, paths, cwd, "--sandbox", "--include-default-customizations=false")
	if err != nil {
		return "", err
	}
	defer c.Close()
	session, err := c.Session(ctx, cwd, "")
	if err != nil {
		return "", err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.CloseSession(cleanup, session.SessionID)
	}()
	available := false
	for _, opt := range session.ConfigOptions {
		if opt.ID == "model" {
			for _, m := range opt.Options {
				if m.Value == model {
					available = true
					break
				}
			}
		}
	}
	if !available {
		return "", ErrNoModel
	}
	if _, err = c.Configure(ctx, session.SessionID, model, ""); err != nil {
		return "", err
	}
	var text strings.Builder
	result, err := c.Prompt(ctx, session.SessionID, []acp.Content{{Type: "text", Text: prompt}}, acp.Handlers{Update: func(u acp.Update) {
		if u.SessionUpdate == "agent_message_chunk" {
			var part acp.Content
			if json.Unmarshal(u.Content, &part) == nil && part.Type == "text" {
				text.WriteString(part.Text)
			}
		}
	}})
	if err != nil {
		return "", err
	}
	if result.StopReason != "end_turn" {
		return "", fmt.Errorf("Antigravity stopped: %s", result.StopReason)
	}
	return text.String(), nil
}

func (e *Engine) codexCommitMessage(ctx context.Context, cwd, home, model, prompt string) (string, error) {
	if e.codexAccounts == nil {
		return "", ErrNoModel
	}
	state, err := e.codexAccounts.Status()
	if err != nil {
		return "", err
	}
	if !state.Installed || state.Active == "" {
		return "", ErrNoModel
	}
	models, err := e.codexAccounts.Models(ctx, state.Active)
	if errors.Is(err, codexaccount.ErrSignedOut) || errors.Is(err, codexaccount.ErrNotInstalled) || errors.Is(err, codexaccount.ErrPlan) {
		return "", ErrNoModel
	}
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(models, func(m acp.CatalogModel) bool { return m.ID == model }) {
		return "", ErrNoModel
	}
	ctx, token, release, err := e.codexAccounts.BeginTurn(ctx, state.Active)
	if err != nil {
		return "", err
	}
	defer release()
	c, err := codexruntime.Open(ctx, codexaccount.Executable(), home, cwd, token, "")
	if err != nil {
		return "", err
	}
	defer c.Close()
	thread, err := c.Thread(ctx, "", cwd, model, "")
	if err != nil {
		return "", err
	}
	var text strings.Builder
	result, err := c.Run(ctx, thread, model, "", []codexruntime.Input{{Type: "text", Text: prompt}}, codexruntime.Handlers{
		Ready: func() {}, TakeSteers: func(bool) ([]codexruntime.Input, error) { return nil, nil },
		Delta: func(thought bool, delta string) error {
			if !thought {
				text.WriteString(delta)
			}
			return nil
		},
	})
	if err != nil {
		return "", err
	}
	if result.Status != "completed" {
		return "", fmt.Errorf("Codex stopped: %s", result.Status)
	}
	return text.String(), nil
}

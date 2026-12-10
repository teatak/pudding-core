package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/store"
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
	var message string
	err := e.withTemporaryAgySession(ctx, paths, cwd, []string{"--sandbox", "--include-default-customizations=false"}, func(c *acp.Client, session acp.SessionResult) error {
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
			return ErrNoModel
		}
		if _, err := c.Configure(ctx, session.SessionID, model, "", ""); err != nil {
			return err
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
			return err
		}
		if result.StopReason != "end_turn" {
			return fmt.Errorf("Antigravity stopped: %s", result.StopReason)
		}
		message = text.String()
		if isAntigravityWarningText(message) {
			return errors.New(strings.TrimSpace(message))
		}
		return nil
	})
	return message, err
}

var (
	antigravityOutputRetriesPattern = regexp.MustCompile(`^⚠\x{fe0f}?\s*agent executor error:\s*generating and executing:\s*A response attempt was discarded due to an unspecified provider stop reason\s+Output retries exhausted after \d+ attempts?$`)
	antigravityVerificationPattern  = regexp.MustCompile(`(?is)^⚠\x{fe0f}?\s*Verification Required(?:$|(?:[:：\-—]|\r?\n)[\s\S]*)$`)
	antigravityCreditsLowPattern    = regexp.MustCompile(`(?is)^⚠\x{fe0f}?\s*Your AI credits balance is too low to continue\.?(?:$|(?:[:：\-—]|\r?\n)[\s\S]*)$`)
)

func isAntigravityWarningText(text string) bool {
	trimmed := strings.TrimSpace(text)
	return antigravityOutputRetriesPattern.MatchString(trimmed) ||
		antigravityVerificationPattern.MatchString(trimmed) ||
		antigravityCreditsLowPattern.MatchString(trimmed)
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
	ctx, credential, release, err := e.codexAccounts.BeginTurn(ctx, state.Active)
	if err != nil {
		return "", err
	}
	defer release()
	c, err := codexruntime.Open(ctx, codexaccount.Executable(), home, cwd, credential.Token, "")
	if err != nil {
		return "", err
	}
	defer c.Close()
	thread, err := c.Thread(ctx, "", cwd, model, "", store.ApprovalAsk)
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

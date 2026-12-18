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
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
)

func (e *Engine) localCommitMessage(ctx context.Context, providerID, model, prompt string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	result, err := e.isolatedText(ctx, providerID, model, prompt, nil)
	if err != nil {
		return "", err
	}
	result = cleanCommitMessage(result)
	if result == "" {
		return "", errors.New("agent returned an empty commit message")
	}
	return result, nil
}

type localReviewRequest struct {
	accountID string
	usage     *provider.UsageInfo
	ready     chan<- time.Time
}

func (r *localReviewRequest) begin(ctx context.Context) error {
	select {
	case r.ready <- time.Now():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Drafts and reviews have their own working directory, agent context and
// lifetime. Neither can call back through the conversation's Pudding MCP.
func (e *Engine) isolatedText(ctx context.Context, providerID, model, prompt string, review *localReviewRequest) (string, error) {
	root, err := os.MkdirTemp("", "pudding-isolated-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(root)
	cwd := filepath.Join(root, "work")
	if err := os.Mkdir(cwd, 0700); err != nil {
		return "", err
	}
	switch providerID {
	case acp.Provider:
		return e.agyIsolatedText(ctx, cwd, model, prompt, review)
	case codexaccount.Provider:
		return e.codexIsolatedText(ctx, cwd, filepath.Join(root, "codex"), model, prompt, review)
	}
	if !standardACPProvider(providerID) {
		return "", ErrNoModel
	}
	adapter, err := e.agentAdapter(providerID)
	if errors.Is(err, ErrLocalAgent) {
		return "", ErrNoModel
	}
	if err != nil {
		return "", err
	}
	agent := adapter.acpAgent
	paths := e.acpPaths(agent)
	if len(paths) == 0 {
		return "", ErrNoModel
	}
	var message string
	err = e.withTemporaryACPSession(ctx, *agent, paths, cwd, model, acp.ClientOptions{TextOnly: true}, func(c *acp.Client, session acp.SessionResult) error {
		var err error
		message, err = promptIsolatedACP(ctx, c, session.SessionID, prompt, review)
		return err
	})
	return message, err
}

func hasAgyChoice(options []acp.ConfigOption, id, value string) bool {
	for _, opt := range options {
		if opt.ID == id {
			return slices.ContainsFunc(opt.Options, func(choice acp.Choice) bool { return choice.Value == value })
		}
	}
	return false
}

func (e *Engine) agyIsolatedText(ctx context.Context, cwd, model, prompt string, review *localReviewRequest) (string, error) {
	launch, err := e.agyLaunch()
	if err != nil {
		return "", err
	}
	if len(launch.paths) == 0 {
		return "", ErrNoModel
	}
	var message string
	err = e.withTemporaryAgySession(ctx, launch, cwd, &e.agyText, func(c *acp.Client, session acp.SessionResult) error {
		if !hasAgyChoice(session.ConfigOptions, "model", model) {
			return ErrNoModel
		}
		// The available thinking levels depend on the selected model.
		options, err := c.Configure(ctx, session.SessionID, model, "", "")
		if err != nil {
			return err
		}
		if hasAgyChoice(options, "thought_level", isolatedTextReasoningEffort) {
			if _, err := c.Configure(ctx, session.SessionID, "", isolatedTextReasoningEffort, ""); err != nil {
				return err
			}
		}
		message, err = promptIsolatedACP(ctx, c, session.SessionID, prompt, review)
		if err != nil {
			return err
		}
		if isAntigravityWarningText(message) {
			return errors.New(strings.TrimSpace(message))
		}
		return nil
	})
	return message, err
}

func promptIsolatedACP(ctx context.Context, c *acp.Client, sessionID, prompt string, review *localReviewRequest) (string, error) {
	noTools := review != nil || c.Agent.Provider != acp.Provider
	var text strings.Builder
	promptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	handlers := acp.Handlers{Update: func(u acp.Update) {
		if noTools && (u.SessionUpdate == "tool_call" || u.SessionUpdate == "tool_call_update") {
			cancel()
			return
		}
		if u.SessionUpdate == "agent_message_chunk" {
			var part acp.Content
			if json.Unmarshal(u.Content, &part) == nil && part.Type == "text" {
				text.WriteString(part.Text)
			}
		}
	}}
	if noTools {
		handlers.Permission = func(context.Context, acp.Permission) acp.Outcome {
			cancel()
			return acp.Outcome{Outcome: "cancelled"}
		}
	}
	if review != nil {
		if err := review.begin(promptCtx); err != nil {
			return "", err
		}
	}
	result, err := c.Prompt(promptCtx, sessionID, []acp.Content{{Type: "text", Text: prompt}}, handlers)
	if u := result.Usage; u != nil && review != nil {
		*review.usage = provider.UsageInfo{InputUncachedTokens: u.Input, InputCachedTokens: u.CachedRead, CacheCreationTokens: u.CachedWrite, OutputContentTokens: u.Output, OutputReasoningTokens: u.Thought}
	}
	if err != nil {
		return "", err
	}
	if err := promptCtx.Err(); err != nil {
		return "", err
	}
	if result.StopReason != "end_turn" {
		return "", fmt.Errorf("%s stopped: %s", c.Agent.Name, result.StopReason)
	}
	return text.String(), nil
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

func (e *Engine) codexIsolatedText(ctx context.Context, cwd, home, model, prompt string, review *localReviewRequest) (string, error) {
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
	if review != nil {
		// The active turn has already selected its model and account.
		if state.Active != review.accountID {
			return "", codexaccount.ErrAccountChanged
		}
	} else {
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
	}
	ctx, credential, release, err := e.codexAccounts.BeginTurn(ctx, state.Active)
	if err != nil {
		return "", err
	}
	defer release()
	c, err := codexruntime.Open(ctx, e.auxCtx, codexaccount.Executable(), home, cwd, credential.Token, "")
	if err != nil {
		return "", err
	}
	defer c.Close()
	var thread string
	if review != nil {
		thread, err = c.ReviewThread(ctx, cwd, model)
	} else {
		thread, err = c.Thread(ctx, "", cwd, model, "", store.ApprovalAsk)
	}
	if err != nil {
		return "", err
	}
	var text strings.Builder
	handlers := codexruntime.Handlers{
		Ready: func() {}, TakeSteers: func(bool) ([]codexruntime.Input, error) { return nil, nil },
		Delta: func(thought bool, delta string) error {
			if !thought {
				text.WriteString(delta)
			}
			return nil
		},
	}
	if review != nil {
		handlers.Tool = func(item codexruntime.Item, _ json.RawMessage, _ bool) error {
			switch item.Type {
			case "userMessage", "agentMessage", "reasoning":
				return nil
			}
			return errors.New("unexpected review tool")
		}
		if err := review.begin(ctx); err != nil {
			return "", err
		}
	}
	result, err := c.Run(ctx, thread, model, isolatedTextReasoningEffort, []codexruntime.Input{{Type: "text", Text: prompt}}, handlers)
	if review != nil && result.HasUsage {
		*review.usage = codexUsageInfo(result.Usage.Total)
	}
	if err != nil {
		return "", err
	}
	if result.Status != "completed" {
		return "", fmt.Errorf("Codex stopped: %s", result.Status)
	}
	return text.String(), nil
}

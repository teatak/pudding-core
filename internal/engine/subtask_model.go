package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
)

type childDispatch struct {
	Title    string `json:"title"`
	Prompt   string `json:"prompt"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type parentTurnModelKey struct{}

func parentTurnModel(ctx context.Context) *resolvedModel {
	resolved, _ := ctx.Value(parentTurnModelKey{}).(*resolvedModel)
	return resolved
}

func childOrigin(cfg provider.ModelConfig) string {
	if cfg.LocalAgent != nil {
		return cfg.LocalAgent.Source
	}
	return cfg.ConversationSource
}

// The local ACP connection reuses agy's login without selecting a billing method.
// Only direct user turns may use it. Configured API profiles are separate targets.
var errAntigravityInteractiveOnly = fmt.Errorf("%w: choose a configured API model for delegated work; Antigravity with the local login only accepts direct user messages", ErrLocalAgentDesktop)

func (e *Engine) useDefaultAPIForDelegation(ctx context.Context, child *store.Session) error {
	fallback, err := e.fallbackModel(ctx, nil)
	if errors.Is(err, ErrNoModel) {
		return fmt.Errorf("%w: configure an API model for delegated work", ErrNoModel)
	}
	if err != nil {
		return err
	}
	child.Provider, child.Model = fallback.providerName, fallback.model
	child.ReasoningModelKey, child.ReasoningEffort = "", ""
	return nil
}

// A host MCP tool executes on the accepted parent turn. Its HTTP caller and
// model-supplied arguments cannot grant an interactive request source.
func (e *Engine) childLocalContext(ctx context.Context, parentID string) (context.Context, error) {
	parent := parentTurnModel(ctx)
	if parent == nil {
		return nil, ErrLocalAgentDesktop
	}
	local := WithRequestSource(ctx, childOrigin(parent.config))
	if err := e.CheckLocalAgentConversation(local, parentID); err != nil {
		return nil, err
	}
	return local, nil
}

func (e *Engine) childModelChoices(ctx context.Context, parentID, id string) ([]string, error) {
	ids := []string{}
	if id == "*" {
		profiles, err := e.config.ListProviderProfiles(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range profiles {
			if len(p.Models) > 0 {
				ids = append(ids, p.ProfileID())
			}
		}
		if _, err := e.childLocalContext(ctx, parentID); err == nil {
			if e.codexAccounts != nil {
				state, err := e.codexAccounts.Status()
				if err != nil {
					return nil, err
				}
				if state.Installed && slices.ContainsFunc(state.Accounts, func(a codexaccount.Account) bool { return a.ID == state.Active && a.SignedIn && a.PlanEnabled }) {
					ids = append(ids, codexaccount.Provider)
				}
			}
		} else if !errors.Is(err, ErrLocalAgentDesktop) {
			return nil, err
		}
		return ids, nil
	}
	if id == acp.Provider {
		return nil, errAntigravityInteractiveOnly
	}
	if !acp.IsProvider(id) {
		profile, err := e.config.GetProviderProfile(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("load provider %q (list providers with model_provider=*): %w", id, err)
		}
		for _, m := range profile.Models {
			ids = append(ids, m.ID)
		}
		return ids, nil
	}
	local, err := e.childLocalContext(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if id != codexaccount.Provider {
		return nil, fmt.Errorf("unknown local provider %q; list providers with model_provider=*", id)
	}
	if e.codexAccounts == nil {
		return nil, codexaccount.ErrNotInstalled
	}
	state, err := e.codexAccounts.Status()
	if err != nil {
		return nil, err
	}
	models, err := e.codexAccounts.Models(local, state.Active)
	if err != nil {
		return nil, err
	}
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

func (e *Engine) validateChildSelection(ctx context.Context, parentID string, args childDispatch) error {
	if args.Provider == "" && args.Model == "" {
		return nil
	}
	if strings.TrimSpace(args.Provider) == "" || strings.TrimSpace(args.Model) == "" || args.Provider == "*" {
		return errors.New("supply both provider and model, or omit both to inherit; discover providers with builtin_subsession_list(model_provider=*)")
	}
	models, err := e.childModelChoices(ctx, parentID, args.Provider)
	if err != nil {
		return err
	}
	if !slices.Contains(models, args.Model) {
		return fmt.Errorf("unknown model %q for provider %q; available models: %s", args.Model, args.Provider, strings.Join(models, ", "))
	}
	return nil
}

func (e *Engine) childModel(ctx context.Context, parentID string, child *store.Session) (*resolvedModel, error) {
	if child.Provider == acp.Provider {
		return nil, errAntigravityInteractiveOnly
	}
	r, err := e.resolveSessionModel(ctx, child, true)
	if err != nil {
		return nil, err
	}
	r.mode = initialMode(child)
	if acp.IsProvider(r.providerName) {
		local, err := e.childLocalContext(ctx, parentID)
		if err != nil {
			return nil, err
		}
		if r.providerName == codexaccount.Provider {
			if r.localAccountID == "" {
				return nil, codexaccount.ErrSignedOut
			}
			parent := parentTurnModel(ctx)
			if parent.providerName == codexaccount.Provider && (parent.config.LocalAgent == nil || parent.config.LocalAgent.AccountID != r.localAccountID) {
				return nil, codexaccount.ErrAccountChanged
			}
			if _, err := e.checkCodexChildDispatch(ctx, child.ID, r.localAccountID); err != nil {
				return nil, err
			}
		}
		source, _ := local.Value(requestSourceKey{}).(string)
		if err := e.configureLocalTurn(local, child, r, source, ""); err != nil {
			return nil, err
		}
	} else {
		if err := r.applyReasoningEffort(activeReasoningEffort("", child, r)); err != nil {
			return nil, err
		}
		if err := r.normalizeReasoningOptions(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// A desktop user may switch a dispatched child to Codex. If it started on
// Codex, follow-ups and retries must still use the original registration.
func (e *Engine) checkCodexChildDispatch(ctx context.Context, childID, accountID string) (bool, error) {
	originalProvider, raw, err := e.store.ChildDispatchModelConfig(ctx, childID)
	if err != nil || originalProvider == "" {
		return false, err
	}
	if originalProvider != codexaccount.Provider {
		return true, nil
	}
	var cfg provider.ModelConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, err
	}
	if cfg.LocalAgent == nil {
		return false, nil
	}
	if cfg.LocalAgent.AccountID != accountID {
		return false, codexaccount.ErrAccountChanged
	}
	return isInteractiveAgentSource(cfg.LocalAgent.Source), nil
}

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
			if len(acp.Candidates()) > 0 || len(e.localAgentPaths) > 0 {
				ids = append(ids, acp.Provider)
			}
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
	var models []acp.CatalogModel
	switch id {
	case acp.Provider:
		catalog, err := e.LocalAgentCatalog(local)
		if err != nil {
			return nil, err
		}
		models = catalog.Models
	case codexaccount.Provider:
		if e.codexAccounts == nil {
			return nil, codexaccount.ErrNotInstalled
		}
		state, err := e.codexAccounts.Status()
		if err != nil {
			return nil, err
		}
		models, err = e.codexAccounts.Models(local, state.Active)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown local provider %q; list providers with model_provider=*", id)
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
			if _, err := e.dispatchedLocalAgent(ctx, child.ID, r); err != nil {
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

// The first dispatch pins the local account across follow-ups, retries and context resets.
func (e *Engine) dispatchedLocalAgent(ctx context.Context, childID string, r *resolvedModel) (*provider.LocalAgentConfig, error) {
	raw, err := e.store.ChildDispatchModelConfig(ctx, childID, r.providerName)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var cfg provider.ModelConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, err
	}
	if cfg.LocalAgent != nil && cfg.LocalAgent.AccountID != r.localAccountID {
		return nil, codexaccount.ErrAccountChanged
	}
	return cfg.LocalAgent, nil
}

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
	"github.com/teatak/pudding-core/internal/tool"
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

func inheritedWorkModel(ctx context.Context, parent *store.Session) (string, string) {
	if running := parentTurnModel(ctx); running != nil {
		return running.providerName, running.model
	}
	return parent.Provider, parent.Model
}

// Use the accepted turn even if the user has changed the next turn's account.
func workCodexAccount(ctx context.Context, fallback string) string {
	if parent := parentTurnModel(ctx); parent != nil && parent.providerName == codexaccount.Provider && parent.config.LocalAgent != nil {
		return parent.config.LocalAgent.AccountID
	}
	return fallback
}

func childOrigin(cfg provider.ModelConfig) string {
	if cfg.LocalAgent != nil {
		return cfg.LocalAgent.Source
	}
	return cfg.ConversationSource
}

// A host MCP tool executes on the accepted parent turn. Its HTTP caller and
// model-supplied arguments cannot grant an interactive request source.
func (e *Engine) childLocalContext(ctx context.Context, parentID, providerName string) (context.Context, error) {
	parent := parentTurnModel(ctx)
	if parent == nil {
		return nil, ErrLocalAgentDesktop
	}
	source := childOrigin(parent.config)
	// The provider list is filtered per profile below.
	if !isAgentSource(source) || providerName != "" && !agentSourceAllowed(source, providerName) {
		return nil, ErrLocalAgentDesktop
	}
	local := WithRequestSource(ctx, source)
	if err := e.checkLocalAgentOwner(local, parentID); err != nil {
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
		if local, err := e.childLocalContext(ctx, parentID, ""); err == nil {
			agents, err := e.config.ListAgents()
			if err != nil {
				return nil, err
			}
			for _, agent := range agents {
				if !agent.Enabled || !isACPProvider(agent.ID) {
					continue
				}
				if agent.ID == acp.Provider {
					// Preserve AGY's local installation check without reloading profiles.
					agy := agent.Agent().WithSearchPath(tool.AgentSearchPath())
					if len(e.acpPaths(&agy)) == 0 {
						continue
					}
				}
				ids = append(ids, agent.ID)
			}
			if interactiveAgentRequest(local) && e.codexAccounts != nil {
				state, err := e.codexAccounts.Status()
				if err != nil {
					return nil, err
				}
				if state.Installed && state.CanUse(workCodexAccount(ctx, state.Active)) {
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
	local, err := e.childLocalContext(ctx, parentID, id)
	if err != nil {
		return nil, err
	}
	if id != codexaccount.Provider {
		catalog, err := e.agentCatalog(local, id, "")
		if err != nil {
			return nil, err
		}
		for _, m := range catalog.Models {
			ids = append(ids, m.ID)
		}
		return ids, nil
	}
	if e.codexAccounts == nil {
		return nil, codexaccount.ErrNotInstalled
	}
	state, err := e.codexAccounts.Status()
	if err != nil {
		return nil, err
	}
	models, err := e.codexAccounts.Models(local, workCodexAccount(ctx, state.Active))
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
		return errors.New("supply both provider and model, or omit both to inherit; discover providers with builtin_subagent_list(model_provider=*)")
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
	if err := e.configureWorkModel(ctx, parentID, child, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (e *Engine) configureWorkModel(ctx context.Context, parentID string, child *store.Session, r *resolvedModel) error {
	r.mode = initialMode(child)
	if acp.IsProvider(r.providerName) {
		local, err := e.childLocalContext(ctx, parentID, r.providerName)
		if err != nil {
			return err
		}
		if r.providerName == codexaccount.Provider {
			if _, err := e.codexAccountID(r.localAccountID, true); err != nil {
				return err
			}
			if err := checkWorkCodexAccount(ctx, r.localAccountID); err != nil {
				return err
			}
			if _, err := e.CheckCodexChildDispatch(ctx, child.ID, r.localAccountID); err != nil {
				return err
			}
		}
		source, _ := local.Value(requestSourceKey{}).(string)
		return e.configureLocalTurn(local, child, r, source, "")
	}
	if err := r.applyReasoningEffort(activeReasoningEffort("", child, r)); err != nil {
		return err
	}
	return r.normalizeReasoningOptions()
}

func checkWorkCodexAccount(ctx context.Context, accountID string) error {
	if accountID == "" {
		return codexaccount.ErrSignedOut
	}
	parent := parentTurnModel(ctx)
	if parent.providerName == codexaccount.Provider && (parent.config.LocalAgent == nil || parent.config.LocalAgent.AccountID != accountID) {
		return codexaccount.ErrAccountChanged
	}
	return nil
}

// A desktop user may switch a dispatched child to Codex. If it started on
// Codex, follow-ups and retries must still use the original registration.
func (e *Engine) CheckCodexChildDispatch(ctx context.Context, childID, accountID string) (bool, error) {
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

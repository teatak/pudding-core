package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type Choice struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type CatalogModel struct {
	CostMultiplier   *float64 `json:"costMultiplier,omitempty"`
	CanPlan          bool     `json:"canPlan,omitempty"`
	CanExecute       bool     `json:"canExecute,omitempty"`
	ID               string   `json:"id"`
	DisplayName      string   `json:"displayName"`
	ReasoningOptions []Choice `json:"reasoningOptions"`
	DefaultReasoning string   `json:"defaultReasoning"`
}

type Catalog struct {
	// Standard ACP only. A missing current model means the peer didn't
	// advertise a matching choice. Keep the ordering supplied by the peer.
	CurrentModelID  string         `json:"currentModelId,omitempty"`
	SessionRestore  string         `json:"sessionRestore,omitempty"`
	Status          string         `json:"status"`
	Models          []CatalogModel `json:"models"`
	Image           bool           `json:"image"`
	Audio           bool           `json:"audio"`
	EmbeddedContext bool           `json:"embeddedContext"`
}

// SessionCatalog reads the model selector and its expanded presets from one
// session/new or session/load reply. It never changes the selected model.
func SessionCatalog(session SessionResult, capabilities Capabilities) (Catalog, error) {
	out := Catalog{
		SessionRestore: strings.TrimPrefix(capabilities.restoreMethod(), "session/"),
		Models:         []CatalogModel{}, Image: capabilities.Prompt.Image,
		Audio: capabilities.Prompt.Audio, EmbeddedContext: capabilities.Prompt.EmbeddedContext,
	}
	var selector, thoughtLevel ConfigOption
	for _, opt := range session.ConfigOptions {
		if opt.Type == "select" {
			switch opt.ID {
			case "model":
				selector = opt
			case "thought_level":
				thoughtLevel = opt
			}
		}
	}
	if len(selector.Options) == 0 {
		return out, errors.New("Antigravity returned no selectable models")
	}
	modelIDs := make(map[string]bool, len(selector.Options))
	for _, m := range selector.Options {
		if m.Value == "" {
			return out, errors.New("ACP model option has an empty value")
		}
		modelIDs[m.Value] = true
	}
	for _, m := range selector.Options {
		entry := CatalogModel{ID: m.Value, DisplayName: m.Name, ReasoningOptions: []Choice{}}
		if m.Value == selector.CurrentValue {
			entry.ReasoningOptions = append(entry.ReasoningOptions, thoughtLevel.Options...)
			entry.DefaultReasoning = thoughtLevel.CurrentValue
		} else {
			for _, preset := range session.Models.AvailableModels {
				// An exact selector ID identifies a standalone model. In particular
				// Orchestrator (Neon) and (Argon) are siblings of (Carbon).
				if modelIDs[preset.ID] {
					continue
				}
				effort, hasID := strings.CutPrefix(preset.ID, m.Value+"-")
				label, hasName := strings.CutPrefix(preset.Name, m.Name+" (")
				label, closed := strings.CutSuffix(label, ")")
				if hasID && hasName && closed && effort != "" && label != "" {
					entry.ReasoningOptions = append(entry.ReasoningOptions, Choice{Value: effort, Name: label})
				}
			}
			// The expanded presets are listed in catalog order rather than by intensity.
			slices.SortStableFunc(entry.ReasoningOptions, func(a, b Choice) int {
				return effortRank(a.Value) - effortRank(b.Value)
			})
		}
		out.Models = append(out.Models, entry)
	}
	out.Status = "ready"
	return out, nil
}

func effortRank(value string) int {
	order := [...]string{"low", "medium", "high", "xhigh", "max"}
	if i := slices.Index(order[:], value); i >= 0 {
		return i
	}
	return len(order)
}

// Config values may be booleans or grouped selects. Only selects belong to
// the model picker. Keep the wire ID, even if it differs from the category.
func (o *ConfigOption) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID, Name, Category, Type string
		CurrentValue             json.RawMessage
		Options                  []struct {
			Choice
			Options []Choice
		}
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*o = ConfigOption{ID: raw.ID, Name: raw.Name, Category: raw.Category, Type: raw.Type}
	if raw.Type != "select" {
		return nil
	}
	if len(raw.CurrentValue) > 0 {
		if err := json.Unmarshal(raw.CurrentValue, &o.CurrentValue); err != nil {
			return err
		}
	}
	for _, v := range raw.Options {
		if v.Options != nil {
			o.Options = append(o.Options, v.Options...)
		} else {
			o.Options = append(o.Options, v.Choice)
		}
	}
	return nil
}

func (s SessionResult) selector(category string) ConfigOption {
	for _, opt := range s.ConfigOptions {
		if opt.Type == "select" && (opt.Category == category || opt.Category == "" && opt.ID == category) {
			return opt
		}
	}
	return ConfigOption{}
}

// CurrentReasoningEffort reads the selected model's session-wide setting.
func (s SessionResult) CurrentReasoningEffort() string {
	return s.selector("thought_level").CurrentValue
}

const DefaultModel = "default"

// Standard ACP peers can expose a model selector, the older models list,
// or just their CLI default. Never infer agent-specific presets from IDs.
func (s SessionResult) Catalog(caps Capabilities, provider string) (Catalog, error) {
	out := Catalog{Status: "ready", Image: caps.Prompt.Image, Audio: caps.Prompt.Audio, EmbeddedContext: caps.Prompt.EmbeddedContext}
	out.SessionRestore = strings.TrimPrefix(caps.restoreMethod(), "session/")
	if out.SessionRestore == "" {
		out.SessionRestore = "history"
	}
	models, level := s.selector("model"), s.selector("thought_level")
	if len(models.Options) == 0 {
		models.CurrentValue = s.Models.CurrentModelID
		for _, m := range s.Models.AvailableModels {
			models.Options = append(models.Options, Choice{Value: m.ID, Name: m.Name, Description: m.Description})
		}
	}
	if len(models.Options) == 0 {
		models.CurrentValue = ""
		models.Options = []Choice{{Value: DefaultModel}}
	}
	for _, m := range models.Options {
		if m.Value == "" {
			return Catalog{}, errors.New("ACP model option has an empty value")
		}
		item := CatalogModel{ID: m.Value, DisplayName: m.Name, ReasoningOptions: []Choice{}}
		if provider == QoderProvider || provider == QoderCNProvider {
			item.CostMultiplier = qoderMultiplier(m.Description)
		}
		if m.Value == models.CurrentValue || len(models.Options) == 1 && models.CurrentValue == "" {
			out.CurrentModelID = models.CurrentValue
			item.DefaultReasoning = level.CurrentValue
			item.ReasoningOptions = append(item.ReasoningOptions, level.Options...)
		}
		out.Models = append(out.Models, item)
	}
	return out, nil
}

// Qoder includes the credit factor among other model tags, e.g. "Vision · 0.30x Credit".
var qoderCreditTag = regexp.MustCompile(`(?i)(?:^|·)\s*([0-9]+(?:\.[0-9]+)?)x\s+credits?\s*(?:·|$)`)

func qoderMultiplier(description string) *float64 {
	match := qoderCreditTag.FindStringSubmatch(description)
	if match == nil {
		return nil
	}
	value, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return nil
	}
	return &value
}

// ConfigureSelection changes only advertised choices. Mode and permission
// settings are owned by the agent and are never guessed.
func (c *Client) ConfigureSelection(ctx context.Context, s *SessionResult, model, effort string) error {
	for _, target := range [][2]string{{"model", model}, {"thought_level", effort}} {
		category, value := target[0], target[1]
		if value == "" {
			continue
		}
		selector := s.selector(category)
		if category == "model" && len(selector.Options) == 0 {
			if len(s.Models.AvailableModels) == 0 && value == DefaultModel {
				continue
			}
			found := false
			for _, m := range s.Models.AvailableModels {
				if m.ID == value {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("ACP model %q is unavailable", value)
			}
			if value != s.Models.CurrentModelID {
				if err := c.Call(ctx, "session/set_model", map[string]string{"sessionId": s.SessionID, "modelId": value}, nil); err != nil {
					return err
				}
				s.Models.CurrentModelID = value
			}
			continue
		}
		if selector.ID == "" || !slices.ContainsFunc(selector.Options, func(choice Choice) bool { return choice.Value == value }) {
			return fmt.Errorf("ACP %s=%q is unavailable", category, value)
		}
		if selector.CurrentValue == value {
			continue
		}
		var result SessionResult
		if err := c.Call(ctx, "session/set_config_option", map[string]string{"sessionId": s.SessionID, "configId": selector.ID, "value": value}, &result); err != nil {
			return err
		}
		if result.selector(category).CurrentValue != value {
			return fmt.Errorf("ACP did not confirm %s=%s", category, value)
		}
		s.ConfigOptions = result.ConfigOptions
	}
	return nil
}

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
	CanSteer         bool     `json:"canSteer"`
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

// Antigravity expands non-current models into named presets. A standalone
// model (including an Orchestrator variant) can share the same ID prefix.
func (s SessionResult) addAntigravityPresets(models []CatalogModel, current string) {
	standalone := make(map[string]bool, len(models))
	for _, m := range models {
		standalone[m.ID] = true
	}
	for i := range models {
		m := &models[i]
		if m.ID == current {
			continue
		}
		for _, preset := range s.Models.AvailableModels {
			if standalone[preset.ID] {
				continue
			}
			effort, hasID := strings.CutPrefix(preset.ID, m.ID+"-")
			label, hasName := strings.CutPrefix(preset.Name, m.DisplayName+" (")
			label, closed := strings.CutSuffix(label, ")")
			if hasID && hasName && closed && effort != "" && label != "" {
				m.ReasoningOptions = append(m.ReasoningOptions, Choice{Value: effort, Name: label})
			}
		}
		slices.SortStableFunc(m.ReasoningOptions, func(a, b Choice) int {
			return effortRank(a.Value) - effortRank(b.Value)
		})
	}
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

func (s SessionResult) selector(provider, category string) ConfigOption {
	for _, opt := range s.ConfigOptions {
		if opt.Type != "select" {
			continue
		}
		if provider == Provider || opt.Category == "" {
			if opt.ID == category {
				return opt
			}
		} else if opt.Category == category {
			return opt
		}
	}
	return ConfigOption{}
}

// HasChoice checks the same selector used for configuration.
func (s SessionResult) HasChoice(provider, category, value string) bool {
	return s.selector(provider, category).hasValue(value)
}

func (o ConfigOption) hasValue(value string) bool {
	return slices.ContainsFunc(o.Options, func(choice Choice) bool { return choice.Value == value })
}

// CurrentReasoningEffort reads the selected model's session-wide setting.
func (s SessionResult) CurrentReasoningEffort(provider string) string {
	return s.selector(provider, "thought_level").CurrentValue
}

const DefaultModel = "default"

// Catalog reads one session response without changing the user's model.
func (s SessionResult) Catalog(caps Capabilities, provider string) (Catalog, error) {
	out := Catalog{Status: "ready", Image: caps.Prompt.Image, Audio: caps.Prompt.Audio, EmbeddedContext: caps.Prompt.EmbeddedContext}
	out.SessionRestore = strings.TrimPrefix(caps.restoreMethod(), "session/")
	if out.SessionRestore == "" && provider != Provider {
		out.SessionRestore = "history"
	}
	models, level := s.selector(provider, "model"), s.selector(provider, "thought_level")
	if provider == Provider && len(models.Options) == 0 {
		// AGY's legacy list contains expanded presets, not standalone models.
		return Catalog{}, errors.New("Antigravity returned no selectable models")
	}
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
		if m.Value == models.CurrentValue || provider != Provider && len(models.Options) == 1 && models.CurrentValue == "" {
			out.CurrentModelID = models.CurrentValue
			item.DefaultReasoning = level.CurrentValue
			item.ReasoningOptions = append(item.ReasoningOptions, level.Options...)
		}
		out.Models = append(out.Models, item)
	}
	if provider == Provider {
		s.addAntigravityPresets(out.Models, models.CurrentValue)
		// The complete AGY catalog needs no per-model probes.
		out.CurrentModelID = ""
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

// ConfigureSelection applies options in order. Selecting a model can replace
// the available levels. Only AGY uses Pudding's default/auto mode mapping.
func (c *Client) ConfigureSelection(ctx context.Context, s *SessionResult, model, effort, mode string) error {
	for _, target := range [][2]string{{"model", model}, {"thought_level", effort}, {"mode", mode}} {
		category, value := target[0], target[1]
		if value == "" {
			continue
		}
		selector := s.selector(c.Agent.Provider, category)
		if c.Agent.Provider == Provider {
			// Reassert AGY's fixed IDs, even on a resumed or shared session.
			selector.ID = category
		} else if category == "model" && len(selector.Options) == 0 {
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
		} else {
			if selector.ID == "" || !selector.hasValue(value) {
				return fmt.Errorf("ACP %s=%q is unavailable", category, value)
			}
			if selector.CurrentValue == value {
				continue
			}
		}
		var result SessionResult
		if err := c.Call(ctx, "session/set_config_option", map[string]string{"sessionId": s.SessionID, "configId": selector.ID, "value": value}, &result); err != nil {
			return err
		}
		if result.selector(c.Agent.Provider, category).CurrentValue != value {
			return fmt.Errorf("ACP did not confirm %s=%s", category, value)
		}
		s.ConfigOptions = result.ConfigOptions
	}
	return nil
}

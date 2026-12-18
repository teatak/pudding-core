package acp

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestACPSteeringCapabilities(t *testing.T) {
	for _, tc := range []struct {
		reply string
		want  steeringMode
	}{
		{`{}`, ""},
		{`{"_meta":{"steering":{"supported":false}},"agentCapabilities":{"_meta":{"vendor":{"promptQueueing":false}}}}`, ""},
		{`{"agentCapabilities":{"_meta":{"vendor":{"promptQueueing":"true"}}}}`, ""},
		{`{"agentCapabilities":{"_meta":{"unknown":3,"another-agent":{"promptQueueing":true}}}}`, steeringPrompt},
		{`{"_meta":{"steering":{"supported":true}},"agentCapabilities":{"_meta":{"other":{"promptQueueing":true}}}}`, steeringNative},
	} {
		var init Initialization
		if err := json.Unmarshal([]byte(tc.reply), &init); err != nil {
			t.Fatal(err)
		}
		if got := init.steeringMode(); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.reply, got, tc.want)
		}
	}
}

func TestSessionCatalogUsesAdvertisedPresets(t *testing.T) {
	// In agy 1.5.21 the expanded presets share ID prefixes with standalone
	// Orchestrator choices. Only the current model has a thought_level selector.
	var session SessionResult
	err := json.Unmarshal([]byte(`{
	  "configOptions": [
	    {"id":"model","type":"select","currentValue":"gemini-4-neon","options":[
	      {"value":"gemini-4-neon","name":"Gemini 4 Neon"},{"value":"claude-opus-5-5","name":"Claude Opus 5.5"},
	      {"value":"gemini-pro-orchestrator","name":"Orchestrator (Carbon)"},{"value":"gemini-pro-orchestrator-neon","name":"Orchestrator (Neon)"},
	      {"value":"gemini-pro-orchestrator-argon","name":"Orchestrator (Argon)"},{"value":"gpt-oss-120b-medium","name":"GPT-OSS 120B (Medium)"}
	    ]},
	    {"id":"thought_level","type":"select","currentValue":"xhigh","options":[{"value":"high","name":"High"},{"value":"xhigh","name":"Extra"}]}
	  ],
	  "models":{"availableModels":[
	    {"modelId":"gemini-4-neon-xhigh","name":"Gemini 4 Neon (XHigh)"},
	    {"modelId":"claude-opus-5-5-high","name":"Claude Opus 5.5 (High)"},{"modelId":"claude-opus-5-5-low","name":"Claude Opus 5.5 (Low)"},
	    {"modelId":"gemini-pro-orchestrator-neon","name":"Orchestrator (Neon)"},{"modelId":"gemini-pro-orchestrator","name":"Orchestrator (Carbon)"},
	    {"modelId":"gemini-pro-orchestrator-argon","name":"Orchestrator (Argon)"},{"modelId":"gpt-oss-120b-medium","name":"GPT-OSS 120B (Medium)"}
	  ]}
	}`), &session)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := session.Catalog(Capabilities{}, Provider)
	if err != nil || len(catalog.Models) != 6 {
		t.Fatalf("catalog: %+v, %v", catalog, err)
	}
	neon, opus := catalog.Models[0], catalog.Models[1]
	if neon.DefaultReasoning != "xhigh" || !reflect.DeepEqual(neon.ReasoningOptions, []Choice{{Value: "high", Name: "High"}, {Value: "xhigh", Name: "Extra"}}) {
		t.Errorf("current selector: %+v", neon)
	}
	if opus.DefaultReasoning != "" || !reflect.DeepEqual(opus.ReasoningOptions, []Choice{{Value: "low", Name: "Low"}, {Value: "high", Name: "High"}}) {
		t.Errorf("other model's presets: %+v", opus)
	}
	for i, id := range []string{"gemini-pro-orchestrator", "gemini-pro-orchestrator-neon", "gemini-pro-orchestrator-argon", "gpt-oss-120b-medium"} {
		model := catalog.Models[i+2]
		if model.ID != id || model.DefaultReasoning != "" || model.ReasoningOptions == nil || len(model.ReasoningOptions) != 0 {
			t.Errorf("standalone preset %s: %+v", id, model)
		}
	}
	other, err := session.Catalog(Capabilities{}, "custom")
	if err != nil || len(other.Models) != 6 || other.CurrentModelID != "gemini-4-neon" || len(other.Models[1].ReasoningOptions) != 0 {
		t.Fatalf("AGY presets leaked into a standard catalog: %+v %v", other, err)
	}
	session.ConfigOptions = nil
	if _, err := session.Catalog(Capabilities{}, Provider); err == nil {
		t.Fatal("AGY expanded presets presented as selectable models")
	}
}

func TestStandardAgentCatalog(t *testing.T) {
	var result SessionResult
	err := json.Unmarshal([]byte(`{"configOptions":[
 {"type":"boolean","id":"fast","currentValue":true},
 {"type":"select","id":"engine","category":"model","currentValue":"x","options":[{"group":"g","options":[{"name":"X","value":"x"},{"name":"Y","value":"y"}]}]},
 {"type":"select","id":"effort","category":"thought_level","currentValue":"low","options":[{"name":"Low","value":"low"}]}]}`), &result)
	if err != nil {
		t.Fatal(err)
	}
	caps := Capabilities{LoadSession: true}
	caps.Prompt.Image = true
	caps.Prompt.EmbeddedContext = true
	catalog, err := result.Catalog(caps, "custom")
	if err != nil || catalog.CurrentModelID != "x" || catalog.SessionRestore != "load" || !catalog.Image || !catalog.EmbeddedContext || catalog.Audio || len(catalog.Models) != 2 || catalog.Models[0].DefaultReasoning != "low" || len(catalog.Models[1].ReasoningOptions) != 0 {
		t.Fatalf("selectors: %+v, %v", catalog, err)
	}
	caps.Session.Resume = &struct{}{}
	var legacy SessionResult
	if err := json.Unmarshal([]byte(`{"models":{"currentModelId":"second","availableModels":[{"modelId":"first"},{"modelId":"second"}]}}`), &legacy); err != nil {
		t.Fatal(err)
	}
	catalog, err = legacy.Catalog(caps, "custom")
	if err != nil || catalog.SessionRestore != "resume" || catalog.CurrentModelID != "second" || len(catalog.Models) != 2 || catalog.Models[0].ID != "first" {
		t.Fatalf("legacy ACP selection or restore changed: %+v, %v", catalog, err)
	}
	result = SessionResult{}
	catalog, err = result.Catalog(Capabilities{}, "custom")
	if err != nil || catalog.SessionRestore != "history" || catalog.CurrentModelID != "" || len(catalog.Models) != 1 || catalog.Models[0].ID != DefaultModel {
		t.Fatalf("default: %+v, %v", catalog, err)
	}
	var c Client
	if err := c.ConfigureSelection(t.Context(), &result, DefaultModel, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.ConfigureSelection(t.Context(), &result, "removed", "", ""); err == nil {
		t.Fatal("silently changed model")
	}
}

func TestQoderCatalogCreditMultipliers(t *testing.T) {
	for _, data := range []string{
		`{"configOptions":[{"type":"select","id":"model","options":[{"value":"a","description":"Reasoning · Vision · 0.30x Credit"},{"value":"b","description":"2x faster"}]}]}`,
		`{"models":{"availableModels":[{"modelId":"a","description":"0.30x Credit"},{"modelId":"b"}]}}`,
	} {
		var session SessionResult
		if err := json.Unmarshal([]byte(data), &session); err != nil {
			t.Fatal(err)
		}
		for _, provider := range []string{QoderProvider, QoderCNProvider, "custom"} {
			catalog, err := session.Catalog(Capabilities{}, provider)
			if err != nil || len(catalog.Models) != 2 || catalog.Models[1].CostMultiplier != nil {
				t.Fatalf("catalog %+v, error %v", catalog, err)
			}
			m := catalog.Models[0].CostMultiplier
			if provider == "custom" && m != nil || provider != "custom" && (m == nil || *m != 0.3) {
				t.Errorf("%s: multiplier = %v", provider, m)
			}
		}
	}
}

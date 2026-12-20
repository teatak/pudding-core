package live

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/store"
)

func TestLiveThinkingAndAsyncTools(t *testing.T) {
	for _, model := range []string{"gemini-live-1", "gemini-4-live"} {
		for _, invalid := range []string{"turbo", "none", "xhigh"} {
			if ValidThinkingLevel(model, invalid) {
				t.Fatalf("%s accepted unsupported thinking level %q", model, invalid)
			}
		}
		for level, want := range map[string]string{"": "MEDIUM", "minimal": "", "low": "LOW", "medium": "MEDIUM", "high": "HIGH"} {
			if !ValidThinkingLevel(model, level) {
				t.Fatalf("rejected level %q", level)
			}
			c := New("test", model, "Bodi", level, "zh-CN")
			if err := c.AddTool("capture", "Take photo", json.RawMessage(`{"type":"object"}`)); err != nil {
				t.Fatal(err)
			}
			for _, handle := range []string{"", "resume"} {
				raw, err := json.Marshal(c.setup("", "", handle))
				if err != nil {
					t.Fatal(err)
				}
				var wire struct {
					Setup struct {
						InputAudioTranscription struct{ LanguageCodes []string }
						GenerationConfig        struct {
							ThinkingConfig *struct{ ThinkingLevel string }
							SpeechConfig   struct {
								LanguageCode string
								VoiceConfig  struct{ PrebuiltVoiceConfig struct{ VoiceName string } }
							}
						}
						Tools []struct {
							FunctionDeclarations []struct {
								Name, Behavior string
								Parameters     struct {
									Properties map[string]struct{ Type string }
								}
							}
						}
					}
				}
				if err := json.Unmarshal(raw, &wire); err != nil {
					t.Fatal(err)
				}
				if got := wire.Setup.InputAudioTranscription.LanguageCodes; len(got) != 1 || got[0] != "zh-CN" {
					t.Fatalf("wrong input language for %s/%s: %v", model, handle, got)
				}
				speech := wire.Setup.GenerationConfig.SpeechConfig
				if speech.LanguageCode != "zh-Hans" || speech.VoiceConfig.PrebuiltVoiceConfig.VoiceName != "Bodi" {
					t.Fatalf("wrong speech config for %s/%s: %+v", model, handle, speech)
				}
				thinking := wire.Setup.GenerationConfig.ThinkingConfig
				if want == "" && thinking != nil || want != "" && (thinking == nil || thinking.ThinkingLevel != want) {
					t.Fatalf("wrong thinking config %v for %s/%q", thinking, model, level)
				}
				wantBehavior := ""
				if want != "" {
					wantBehavior = "NON_BLOCKING"
				}
				names := map[string]bool{}
				for _, group := range wire.Setup.Tools {
					for _, fn := range group.FunctionDeclarations {
						names[fn.Name] = true
						if fn.Name == "handoff" {
							for _, key := range []string{"title", "discussion", "view"} {
								if fn.Parameters.Properties[key].Type != "STRING" {
									t.Fatalf("%s: missing handoff parameter %s", model, key)
								}
							}
						}
						if fn.Behavior != wantBehavior {
							t.Fatalf("%s/%q: wrong behavior %q for %s", model, level, fn.Behavior, fn.Name)
						}
					}
				}
				if !names["capture"] || !names["handoff"] || !names["end_call"] {
					t.Fatalf("missing tools %v", names)
				}
			}
			if _, ok := c.generation()["thinkingConfig"]; ok {
				t.Fatal("call thinking leaked into preview")
			}
		}
	}
}

func TestLiveSpeechLocaleWithDefaultVoice(t *testing.T) {
	for locale, want := range map[string]string{"zh-TW": "zh-Hant", "en": "en", "ja": "ja", "ko": "ko", "de": "de", "es": "es", "fr": "fr", "": "", "system": "", "auto": ""} {
		c := New("test", "gemini-4-live", "", "minimal", locale)
		cfg := c.generation()
		if want == "" {
			raw, err := json.Marshal(c.setup("", "", ""))
			if err != nil || !strings.Contains(string(raw), `"inputAudioTranscription":{}`) {
				t.Errorf("locale %q: expected automatic transcription, err=%v", locale, err)
			}
		}
		speech, _ := cfg["speechConfig"].(map[string]any)
		if want == "" && speech != nil || want != "" && speech["languageCode"] != want {
			t.Errorf("locale %q: wrong speech config %v", locale, speech)
		}
	}
}

func TestLiveOnlyUsesDirectGoogleProfilesAndExplicitContext(t *testing.T) {
	p := &store.ProviderProfile{Protocol: "google", APIKey: "test-api-secret"}
	if !Eligible(p) {
		t.Fatal("official API unavailable")
	}
	p.BaseURL = "https://proxy.example.com"
	if Eligible(p) {
		t.Fatal("a proxy credential must not go to Google")
	}
	p.BaseURL = ""
	p.APIKey = ""
	if Eligible(p) || Supported("gemini-chat") || ValidVoice("voice_custom") || !ValidVoice("") {
		t.Fatal("accepted missing credentials or non-live model")
	}
	seen := map[string]bool{}
	for _, group := range Voices() {
		for _, voice := range group.Names {
			if seen[voice] || !ValidVoice(voice) {
				t.Fatalf("invalid voice %q", voice)
			}
			seen[voice] = true
		}
	}
	if len(seen) != 70 || len(Voices()) != 10 {
		t.Fatal("incomplete featured voice list")
	}
	client := New("test-api-secret", "gemini-4-live", "", "", "")
	defaults, err := json.Marshal(client.setup("", "", ""))
	if err != nil || !strings.Contains(string(defaults), "小布") || !strings.Contains(string(defaults), "Puddy") {
		t.Fatal("a new assistant should know its default names")
	}
	custom, err := json.Marshal(client.setup("Momo", "", ""))
	if err != nil || !strings.Contains(string(custom), "Momo") || strings.Contains(string(custom), "Puddy") {
		t.Fatal("a custom name should replace the defaults")
	}
	for _, model := range []string{"gemini-4-live", "gemini-live-1"} {
		c := New("test-api-secret", model, "Bodi", "", "")
		for _, history := range []string{"", "remember the weather"} {
			raw, err := json.Marshal(c.setup("Puddy", history, ""))
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.Contains(text, `"voiceName":"Bodi"`) || !Supported(model) || !strings.Contains(text, "models/"+model) || strings.Contains(text, "test-api-secret") || strings.Contains(text, "remember the weather") != (history != "") {
				t.Fatalf("bad setup for %s", model)
			}
		}
	}
}

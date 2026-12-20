package live

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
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
			if _, ok := c.previewGeneration()["thinkingConfig"]; ok {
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

type modelTransport func(*http.Request) (*http.Response, error)

func (rt modelTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func TestLiveModelDiscovery(t *testing.T) {
	google := &store.ProviderProfile{Protocol: "google", APIKey: "google-key"}
	oa := &store.ProviderProfile{Protocol: "openai-responses", BaseURL: "https://api.openai.com/v1", APIKey: "oa-key"}
	calls := 0
	client := &http.Client{Transport: modelTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 3 || r.Method != "GET" || r.URL.Scheme != "https" {
			t.Fatal("unexpected request", r.URL)
		}
		var body string
		switch r.URL.Host + r.URL.Path {
		case "generativelanguage.googleapis.com/v1beta/models":
			if r.Header.Get("X-Goog-Api-Key") != "google-key" || r.Header.Get("Authorization") != "" {
				t.Fatal("wrong Google credentials")
			}
			switch r.URL.Query().Get("pageToken") {
			case "":
				body = `{"models":[{"name":"models/gemini-live-1"},{"name":"models/gemini-5-live","supportedGenerationMethods":["bidiGenerateContent"]},{"name":"models/gemini-live-duplex-1"},{"name":"models/gemini-4-live-translate","supportedGenerationMethods":["bidiGenerateContent"]},{"name":"models/gemini-4-pro"},{"name":"models/gemini-transcribe-live-1"}],"nextPageToken":"p+2"}`
			case "p+2":
				body = `{"models":[{"name":"models/gemini-5-live"},{"name":"models/gemini-3.8-live"},{"name":"models/gemini-6-live","supportedGenerationMethods":["generateContent"]},{"name":"models/gpt-live-1.2"}]}`
			default:
				t.Fatal("wrong page")
			}
		case "api.openai.com/v1/models":
			if r.Header.Get("Authorization") != "Bearer oa-key" || r.Header.Get("X-Goog-Api-Key") != "" {
				t.Fatal("wrong OpenAI credentials")
			}
			body = `{"data":[{"id":"gpt-live-1.1"},{"id":"gpt-live-1.3"},{"id":"gpt-live-transcribe"},{"id":"gpt-realtime"},{"id":"gpt-6-luna"},{"id":"gemini-4-live"}]}`
		default:
			t.Fatal("unexpected host", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	for _, tc := range []struct {
		p   *store.ProviderProfile
		ids []string
	}{
		{google, []string{"gemini-live-1", "gemini-5-live", "gemini-3.8-live"}},
		{oa, []string{"gpt-live-1.1", "gpt-live-1.3"}},
	} {
		models, err := listModels(t.Context(), tc.p, client)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range models {
			got = append(got, m.ID)
			if m.Video == (m.ID == "gpt-live-1.1") || (m.ID == "gemini-3.8-live") != (len(m.ThinkingLevels) == 0) {
				t.Fatalf("incorrect capabilities: %+v", m)
			}
		}
		if !slices.Equal(got, tc.ids) {
			t.Fatal("wrong Live catalog", got)
		}
	}
	oa.BaseURL = "https://proxy.example/v1"
	if _, err := listModels(t.Context(), oa, client); err != ErrCredentials || calls != 3 {
		t.Fatal("unauthorized discovery")
	}
}

func TestLiveDiscoveredModelSettings(t *testing.T) {
	if ValidThinkingLevel("gemini-3.8-live", "medium") || ValidThinkingLevel("gemini-3.8-live-extended-thinking", "minimal") {
		t.Fatal("unsupported thinking levels")
	}
	if ValidModelVoice("gemini-3.1-flash-live-preview", "Lumi") || !ValidModelVoice("gemini-3.1-flash-live-preview", "Achird") {
		t.Fatal("wrong voice catalog")
	}
	for _, tc := range []struct {
		id              string
		thinking, async bool
	}{
		{"gemini-3.8-live", false, false}, {"gemini-3.8-live-extended-thinking", true, true},
		{"gemini-3.1-flash-live-preview", true, false}, {"gemini-5-live", true, true},
	} {
		c := New("", tc.id, "Achird", "", "zh-CN")
		preview, _ := c.previewGeneration()["thinkingConfig"].(map[string]string)
		if tc.id == "gemini-3.8-live-extended-thinking" {
			if preview["thinkingLevel"] != "LOW" {
				t.Fatal("extended preview needs the lowest supported level")
			}
		} else if preview != nil {
			t.Fatalf("unexpected preview thinking for %s", tc.id)
		}
		setup := c.setup("", "", "")["setup"].(map[string]any)
		cfg := setup["generationConfig"].(map[string]any)
		tools := setup["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]map[string]any)
		if setup["model"] != "models/"+tc.id || (cfg["thinkingConfig"] != nil) != tc.thinking || (tools[0]["behavior"] == "NON_BLOCKING") != tc.async {
			t.Fatalf("wrong settings for %s", tc.id)
		}
	}
}

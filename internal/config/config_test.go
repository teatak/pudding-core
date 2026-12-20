package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/store"
)

func TestManagerPersistsSettingsAndProfiles(t *testing.T) {
	home := t.TempDir()
	m := newTestManager(home)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	settings, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings[SettingCompactTailInputTurns] != "2" ||
		settings[SettingCompactAutoThresholdPercent] != "80" ||
		settings["agy_auto_compact_override"] != "" ||
		settings[SettingShowCompactSummary] != "true" ||
		settings[SettingShowReasoning] != "true" ||
		settings[SettingShowRawToolInfo] != "true" ||
		settings[SettingShowPluginPreviewVersions] != "false" ||
		settings[SettingEditorFontFamily] != DefaultEditorFontFamily ||
		settings[SettingEditorFontSize] != "12" ||
		settings[SettingEditorLineHeight] != "20" {
		t.Fatalf("unexpected settings: %+v", settings)
	}

	if err := m.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "openai",
		DisplayName: "OpenAI",
		Protocol:    "openai-responses",
		BaseURL:     "https://api.openai.com/v1",
		APIKey:      "secret",
		Models: []store.ProviderModel{
			{ID: "gpt-5.5", DisplayName: "GPT 5.5", ContextWindow: 1050000, Capabilities: &store.ModelCaps{Image: true, Audio: false, Tools: true}, Limits: &store.ModelLimits{MaxOutputTokens: 8192}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	p, err := m.GetProviderProfile(ctx, "openai")
	if err != nil {
		t.Fatal(err)
	}
	if p.DisplayLabel() != "OpenAI" || len(p.Models) != 1 || p.Models[0].ID != "gpt-5.5" || EffectiveAPIKey(p) != "secret" {
		t.Fatalf("unexpected profile: %+v", p)
	}
	profilesPath := home + "/config/profiles.yaml"
	if _, err := os.Stat(profilesPath); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(profilesPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "audio: false") {
		t.Fatalf("expected explicit false capability in profiles.yaml:\n%s", b)
	}
	if !strings.Contains(string(b), "display_name: OpenAI") || !strings.Contains(string(b), "protocol: openai-responses") || !strings.Contains(string(b), "max_output_tokens: 8192") {
		t.Fatalf("expected renamed provider keys in profiles.yaml:\n%s", b)
	}

	audio, err := m.Audio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if audio.Driver.Type != "portaudio" ||
		audio.ASR.Engine != "sherpa-sensevoice" ||
		audio.ASR.Language != "zh" ||
		audio.ASRSaveAudio() ||
		audio.ASRUseITN() ||
		audio.ASR.VAD.Threshold != 0.6 ||
		audio.ASR.VAD.PrerollMillis != 640 ||
		audio.ASR.VAD.MinEnergy != 0.01 ||
		audio.ASR.VAD.MinSpeechMillis != 96 ||
		!audio.AECEnabled() ||
		audio.AEC.Model != "webrtc" ||
		!audio.NSEnabled() ||
		audio.NS.Model != "webrtc" ||
		audio.NS.Level != "moderate" {
		t.Fatalf("unexpected audio config: %+v", audio)
	}
	audioPath := home + "/config/audio.yaml"
	b, err = os.ReadFile(audioPath)
	if err != nil {
		t.Fatal(err)
	}
	audioYAML := string(b)
	if strings.Contains(audioYAML, "\ntts:") || strings.Contains(audioYAML, "playback_min_energy:") {
		t.Fatalf("audio.yaml contains removed TTS settings:\n%s", audioYAML)
	}
	for _, want := range []string{
		"type: portaudio",
		"engine: sherpa-sensevoice",
		"save_audio: false",
		"language: zh",
		"use_itn: false",
		"preroll_millis: 640",
		"min_energy: 0.01",
		"min_speech_millis: 96",
		"level: moderate",
	} {
		if !strings.Contains(audioYAML, want) {
			t.Fatalf("expected %q in audio.yaml:\n%s", want, audioYAML)
		}
	}

	useITN := true
	audio.ASR.Language = "en"
	audio.ASR.UseInverseTextNormalization = &useITN
	audio.ASR.VAD.Threshold = 0.55
	audio.ASR.VAD.PrerollMillis = 650
	audio.NS.Level = "high"
	updatedAudio, err := m.SetAudio(ctx, audio)
	if err != nil {
		t.Fatal(err)
	}
	if updatedAudio.ASR.Language != "en" || !updatedAudio.ASRUseITN() || updatedAudio.ASR.VAD.Threshold != 0.55 || updatedAudio.ASR.VAD.PrerollMillis != 650 || updatedAudio.NS.Level != "high" {
		t.Fatalf("unexpected updated audio config: %+v", updatedAudio)
	}
	b, err = os.ReadFile(audioPath)
	if err != nil {
		t.Fatal(err)
	}
	audioYAML = string(b)
	for _, want := range []string{
		"language: en",
		"use_itn: true",
		"threshold: 0.55",
		"preroll_millis: 650",
		"level: high",
	} {
		if !strings.Contains(audioYAML, want) {
			t.Fatalf("expected %q in updated audio.yaml:\n%s", want, audioYAML)
		}
	}
}

func TestManagerPersistsPluginEnablement(t *testing.T) {
	home := t.TempDir()
	manager := newTestManager(home)
	if err := manager.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := manager.SetPluginEnabled(ctx, "browser", false); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetPluginEnabled(ctx, "terminal", true); err != nil {
		t.Fatal(err)
	}

	reloaded := newTestManager(home)
	enabled, err := reloaded.ListPluginEnablement(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := enabled["browser"]; !ok || value {
		t.Fatalf("browser enablement = %v, present = %v", value, ok)
	}
	if !enabled["terminal"] {
		t.Fatalf("terminal enablement = %v", enabled["terminal"])
	}
	data, err := os.ReadFile(home + "/config/settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "browser: false") || !strings.Contains(string(data), "terminal: true") {
		t.Fatalf("app enablement missing from settings.yaml:\n%s", data)
	}
	if err := manager.DeletePluginEnablement(ctx, "browser"); err != nil {
		t.Fatal(err)
	}
	enabled, err = manager.ListPluginEnablement(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := enabled["browser"]; ok {
		t.Fatalf("browser enablement should be removed: %+v", enabled)
	}
	if !enabled["terminal"] {
		t.Fatalf("unrelated app enablement changed: %+v", enabled)
	}
}

func TestManagerPersistsSettingsAndUserPrompt(t *testing.T) {
	home := t.TempDir()
	m := newTestManager(home)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := m.SetSettings(ctx, map[string]string{
		SettingCompactTailInputTurns:       "3",
		SettingCompactAutoThresholdPercent: "70",
		SettingShowCompactSummary:          "false",
		SettingShowReasoning:               "false",
		SettingShowRawToolInfo:             "false",
		SettingShowPluginPreviewVersions:   "true",
		SettingEditorFontFamily:            "JetBrains Mono, monospace",
		SettingEditorFontSize:              "14",
		SettingEditorLineHeight:            "0",
	}); err != nil {
		t.Fatal(err)
	}
	settings, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings[SettingCompactTailInputTurns] != "3" ||
		settings[SettingCompactAutoThresholdPercent] != "70" ||
		settings[SettingShowCompactSummary] != "false" ||
		settings[SettingShowReasoning] != "false" ||
		settings[SettingShowRawToolInfo] != "false" ||
		settings[SettingShowPluginPreviewVersions] != "true" ||
		settings[SettingEditorFontFamily] != "JetBrains Mono, monospace" ||
		settings[SettingEditorFontSize] != "14" ||
		settings[SettingEditorLineHeight] != "0" {
		t.Fatalf("unexpected settings: %+v", settings)
	}
	settingsPath := home + "/config/settings.yaml"
	b, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	settingsYAML := string(b)
	if !strings.Contains(settingsYAML, "tail_input_turns: 3") ||
		!strings.Contains(settingsYAML, "auto_threshold_percent: 70") ||
		!strings.Contains(settingsYAML, "reasoning: false") ||
		!strings.Contains(settingsYAML, "raw_tool_info: false") ||
		!strings.Contains(settingsYAML, "font_family: JetBrains Mono, monospace") ||
		!strings.Contains(settingsYAML, "font_size: 14") ||
		!strings.Contains(settingsYAML, "line_height: 0") ||
		!strings.Contains(settingsYAML, "show_preview_versions: true") {
		t.Fatalf("expected settings in settings.yaml:\n%s", settingsYAML)
	}
	reloaded := newTestManager(home)
	reloadedSettings, err := reloaded.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reloadedSettings[SettingShowPluginPreviewVersions] != "true" {
		t.Fatalf("reloaded preview setting = %q", reloadedSettings[SettingShowPluginPreviewVersions])
	}
	if err := reloaded.SetSettings(ctx, map[string]string{SettingShowPluginPreviewVersions: "false"}); err != nil {
		t.Fatal(err)
	}
	reloadedSettings, err = reloaded.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reloadedSettings[SettingShowPluginPreviewVersions] != "false" ||
		reloadedSettings[SettingCompactTailInputTurns] != "3" {
		t.Fatalf("unexpected settings after preview toggle: %+v", reloadedSettings)
	}

	initialPrompt, err := m.UserPrompt(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if initialPrompt.Exists || initialPrompt.Content != "" || initialPrompt.Path != filepath.Join(home, "pudding.md") {
		t.Fatalf("unexpected initial prompt: %+v", initialPrompt)
	}
	updatedPrompt, err := m.SetUserPrompt(ctx, "short replies")
	if err != nil {
		t.Fatal(err)
	}
	if !updatedPrompt.Exists || updatedPrompt.Content != "short replies" || updatedPrompt.Path != filepath.Join(home, "pudding.md") {
		t.Fatalf("unexpected updated prompt: %+v", updatedPrompt)
	}
	b, err = os.ReadFile(filepath.Join(home, "pudding.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "short replies" {
		t.Fatalf("unexpected pudding.md content: %q", b)
	}
}

// The system prompt comes from <home>/pudding.md, never from a setting.
func TestManagerRejectsUnknownSettings(t *testing.T) {
	m := newTestManager(t.TempDir())
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSettings(context.Background(), map[string]string{"system_prompt": "override"}); !errors.Is(err, ErrInvalidSetting) {
		t.Fatalf("SetSettings(system_prompt) err = %v, want ErrInvalidSetting", err)
	}
}

func TestManagerMigratesExistingAgyProfile(t *testing.T) {
	m := newTestManager(t.TempDir())
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	settings := defaultSettingsYAML()
	legacy := "75%"
	settings.Compact.LegacyAgyAutoCompactOverride = &legacy
	if err := m.writeSettings(settings); err != nil {
		t.Fatal(err)
	}
	profile := AgentProfile{
		ID: "local_agent:antigravity", DisplayName: "My AGY", Enabled: false,
		Command: filepath.Join(t.TempDir(), "agy"), Args: []string{"acp"},
		Env: map[string]string{"EXISTING": "keep"},
	}
	if err := writeYAML(m.path(agentsFile), agentsYAML{Version: 1, Agents: []AgentProfile{profile}}, true); err != nil {
		t.Fatal(err)
	}
	if err := m.PrepareAgents(context.Background(), func(context.Context, string) (bool, error) {
		t.Fatal("existing profiles must take precedence over usage history")
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
	profile.Env[AgyCompactEnv] = legacy
	if agents, err := m.ListAgents(); err != nil || !reflect.DeepEqual(agents, []AgentProfile{profile}) {
		t.Fatalf("unexpected migrated profiles: %+v, %v", agents, err)
	}
	if saved, err := m.readSettings(); err != nil || saved.Compact.LegacyAgyAutoCompactOverride != nil {
		t.Fatalf("legacy setting not retired: %+v, %v", saved.Compact, err)
	}
}

func TestWindowsAgentLaunchersKeepProfileIDs(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows filenames")
	}
	for _, a := range []acp.Agent{acp.Antigravity, acp.Qoder, acp.QoderCN} {
		t.Run(a.Name, func(t *testing.T) {
			home := t.TempDir()
			m := newTestManager(home)
			if err := m.Prepare(); err != nil {
				t.Fatal(err)
			}
			p, err := m.SaveAgent("", AgentProfile{DisplayName: a.Name, Command: a.Programs[0], Args: a.Args, Enabled: true})
			if err != nil || p.ID != a.Provider {
				t.Fatal(p, err)
			}
			for _, ext := range []string{".EXE", ".CmD", ".bat"} {
				p.Command = filepath.Join(home, "Agent Tools", strings.ToUpper(a.Programs[0])+ext)
				if _, err = m.SaveAgent(p.ID, p); err != nil {
					t.Fatal(err)
				}
				loaded, err := newTestManager(home).ListAgents()
				if err != nil || len(loaded) != 1 || !reflect.DeepEqual(loaded[0], p) || loaded[0].Agent().Provider != a.Provider {
					t.Fatal(loaded, err)
				}
				if _, err = m.SaveAgent("", AgentProfile{DisplayName: "another", Command: p.Command, Args: a.Args}); !errors.Is(err, ErrAgentConflict) {
					t.Fatalf("duplicate: %v", err)
				}
			}
			// A file written by a version that did not recognize this launcher
			// must still open under its original, generic ACP provider.
			p.ID = "local_agent:acp_existing"
			if err = writeYAML(m.path(agentsFile), agentsYAML{agentsVersion, []AgentProfile{p}}, true); err != nil {
				t.Fatal(err)
			}
			p.Command = a.Programs[0]
			saved, err := m.SaveAgent(p.ID, p)
			if err != nil || saved.ID != p.ID {
				t.Fatal(saved, err)
			}
			loaded, err := newTestManager(home).ListAgents()
			if err != nil || len(loaded) != 1 || loaded[0].Agent().Provider != p.ID {
				t.Fatal(loaded, err)
			}
			p.Command = "unrelated"
			if _, err = m.SaveAgent(p.ID, p); !errors.Is(err, ErrInvalidSetting) {
				t.Fatalf("allowed a different agent: %v", err)
			}
		})
	}
}

func TestManagerAgyAutoCompactOverride(t *testing.T) {
	m := newTestManager(t.TempDir())
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	profile := AgentProfile{DisplayName: "AGY", Command: "agy", Args: []string{"acp"}, Enabled: true}
	set := func(value string) error {
		profile.Env = map[string]string{AgyCompactEnv: value, "SAMPLE": "foo=bar"}
		saved, err := m.SaveAgent(profile.ID, profile)
		if err == nil {
			profile = saved
		}
		return err
	}
	check := func(want string) {
		t.Helper()
		agents, err := m.ListAgents()
		if err != nil || len(agents) != 1 || agents[0].Env[AgyCompactEnv] != want || agents[0].Env["SAMPLE"] != "foo=bar" {
			t.Fatalf("want AGY %q, got %+v %v", want, agents, err)
		}
		if _, set := agents[0].Env[AgyCompactEnv]; set != (want != "") {
			t.Fatal("blank override must inherit")
		}
		got, err := m.Settings(ctx)
		if err != nil || got[SettingCompactAutoThresholdPercent] != "80" {
			t.Fatalf("API threshold changed: %v, %v", got, err)
		}
	}
	for _, value := range []string{"1%", "100%", " 800k ", "800000", "0.5M", "1048576", ""} {
		if err := set(value); err != nil {
			t.Fatalf("SaveAgent(%q): %v", value, err)
		}
		check(strings.ToUpper(strings.TrimSpace(value)))
	}
	for _, value := range []string{"0", "-1", "0%", "101%", "1.5%", "1.5", "800 K", "0K", "1048577", "2M", "1e5", "NaN"} {
		if err := set(value); !errors.Is(err, ErrInvalidSetting) {
			t.Fatalf("SaveAgent(%q) = %v, want ErrInvalidSetting", value, err)
		}
	}
	check("")
	for _, env := range []map[string]string{{"BAD=KEY": "1"}, {"1INVALID": "2"}, {"LINE": "bad\nvalue"}, {"PUDDING_HOSTED_AGY": "0"}} {
		profile.Env = env
		if _, err := m.SaveAgent(profile.ID, profile); !errors.Is(err, ErrAgentEnv) {
			t.Fatalf("invalid env: %v", err)
		}
	}
	check("")
}

func TestManagerRejectsInvalidEditorSettings(t *testing.T) {
	home := t.TempDir()
	m := newTestManager(home)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for key, value := range map[string]string{
		SettingEditorFontFamily: "\n",
		SettingEditorFontSize:   "9",
		SettingEditorLineHeight: "11",
	} {
		if err := m.SetSettings(ctx, map[string]string{key: value}); err == nil {
			t.Fatalf("SetSettings(%s=%q) succeeded", key, value)
		}
	}
	settings, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings[SettingEditorFontFamily] != DefaultEditorFontFamily ||
		settings[SettingEditorFontSize] != "12" ||
		settings[SettingEditorLineHeight] != "20" {
		t.Fatalf("invalid updates changed editor settings: %+v", settings)
	}
}

func TestManagerResetSettingsOnlyRewritesSettingsYAML(t *testing.T) {
	home := t.TempDir()
	m := newTestManager(home)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := m.SetSettings(ctx, map[string]string{
		SettingCompactTailInputTurns:       "9",
		SettingCompactAutoThresholdPercent: "65",
		SettingShowCompactSummary:          "false",
		SettingShowReasoning:               "false",
		SettingShowRawToolInfo:             "false",
		SettingToolOutputTextEnabled:       "false",
		SettingShowPluginPreviewVersions:   "true",
		SettingEditorFontFamily:            "Fira Code, monospace",
		SettingEditorFontSize:              "16",
		SettingEditorLineHeight:            "24",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetUserPrompt(ctx, "keep this prompt"); err != nil {
		t.Fatal(err)
	}
	audio, err := m.Audio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	audio.ASR.Language = "en"
	if _, err := m.SetAudio(ctx, audio); err != nil {
		t.Fatal(err)
	}

	if _, err := m.SaveAgent("", AgentProfile{DisplayName: "AGY", Command: "agy", Args: []string{"acp"}, Env: map[string]string{AgyCompactEnv: "700K"}}); err != nil {
		t.Fatal(err)
	}
	reset, err := m.ResetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if agents, err := m.ListAgents(); err != nil || len(agents) != 1 || agents[0].Env[AgyCompactEnv] != "700K" {
		t.Fatal("general reset changed agent settings", agents, err)
	}
	if reset[SettingCompactTailInputTurns] != "2" ||
		reset[SettingCompactAutoThresholdPercent] != "80" ||
		reset["agy_auto_compact_override"] != "" ||
		reset[SettingShowCompactSummary] != "true" ||
		reset[SettingShowReasoning] != "true" ||
		reset[SettingShowRawToolInfo] != "true" ||
		reset[SettingToolOutputTextEnabled] != "true" ||
		reset[SettingShowPluginPreviewVersions] != "false" ||
		reset[SettingEditorFontFamily] != DefaultEditorFontFamily ||
		reset[SettingEditorFontSize] != "12" ||
		reset[SettingEditorLineHeight] != "20" {
		t.Fatalf("unexpected reset settings: %+v", reset)
	}
	reloaded, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reset, reloaded) {
		t.Fatalf("persisted settings differ from reset result: reset=%+v reloaded=%+v", reset, reloaded)
	}
	prompt, err := m.UserPrompt(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !prompt.Exists || prompt.Content != "keep this prompt" {
		t.Fatalf("settings reset must preserve pudding.md: %+v", prompt)
	}
	persistedAudio, err := m.Audio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if persistedAudio.ASR.Language != "en" {
		t.Fatalf("settings reset must preserve audio.yaml: %+v", persistedAudio.ASR)
	}
	b, err := os.ReadFile(home + "/config/settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	settingsYAML := string(b)
	if !strings.Contains(settingsYAML, "version: 1") ||
		strings.Contains(settingsYAML, "tail_input_turns: 9") ||
		strings.Contains(settingsYAML, "show_preview_versions: true") {
		t.Fatalf("settings.yaml was not rewritten to defaults:\n%s", settingsYAML)
	}
}

func TestSharedVADUpgradePreservesUserSettings(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(t.TempDir())
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	old := DefaultAudioConfig()
	old.Version = 1
	old.ASR.Language = "en"
	old.NS.Level = "high"
	old.ASR.VAD.PrerollMillis = 500
	old.ASR.VAD.MinSpeechMillis = 300
	for _, key := range []string{"defaults", "preroll", "energy", "min_speech"} {
		t.Run(key, func(t *testing.T) {
			before := old
			switch key {
			case "preroll":
				before.ASR.VAD.PrerollMillis = 720
			case "energy":
				before.ASR.VAD.MinEnergy = 0.025
			case "min_speech":
				before.ASR.VAD.MinSpeechMillis = 220
			}
			if err := writeYAML(m.path(audioFile), before); err != nil {
				t.Fatal(err)
			}
			got, err := m.Audio(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := before
			want.Version = DefaultAudioConfig().Version
			if key == "defaults" {
				want.ASR.VAD = DefaultAudioConfig().ASR.VAD
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("unexpected upgrade: %+v, want %+v", got, want)
			}
			// Explicitly entering the old numbers must work after upgrading.
			got.ASR.VAD = old.ASR.VAD
			if _, err := m.SetAudio(ctx, got); err != nil {
				t.Fatal(err)
			}
			saved, err := m.Audio(ctx)
			if err != nil || !reflect.DeepEqual(saved, got) {
				t.Fatalf("explicit choice lost: %+v, %v", saved, err)
			}
		})
	}
}

func TestManagerResetAudioOnlyRewritesAudioYAML(t *testing.T) {
	home := t.TempDir()
	m := newTestManager(home)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := m.SetSettings(ctx, map[string]string{SettingCompactTailInputTurns: "9"}); err != nil {
		t.Fatal(err)
	}
	audio, err := m.Audio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	audio.ASR.Language = "en"
	audio.ASR.SaveAudio = &enabled
	audio.ASR.VAD.Threshold = 0.42
	if _, err := m.SetAudio(ctx, audio); err != nil {
		t.Fatal(err)
	}

	reset, err := m.ResetAudio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultAudioConfig()
	if !reflect.DeepEqual(reset, want) {
		t.Fatalf("unexpected reset audio:\n got: %+v\nwant: %+v", reset, want)
	}
	reloaded, err := m.Audio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloaded, want) {
		t.Fatalf("persisted audio differs from defaults:\n got: %+v\nwant: %+v", reloaded, want)
	}
	settings, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if settings[SettingCompactTailInputTurns] != "9" {
		t.Fatalf("audio reset must preserve settings.yaml: %+v", settings)
	}
}

func TestManagerResetReportsWriteErrors(t *testing.T) {
	tests := []struct {
		name  string
		file  string
		reset func(*Manager) error
	}{
		{
			name: "settings",
			file: settingsFile,
			reset: func(m *Manager) error {
				_, err := m.ResetSettings(context.Background())
				return err
			},
		},
		{
			name: "audio",
			file: audioFile,
			reset: func(m *Manager) error {
				_, err := m.ResetAudio(context.Background())
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			m := newTestManager(home)
			if err := m.Prepare(); err != nil {
				t.Fatal(err)
			}
			path := home + "/config/" + tt.file
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := tt.reset(m); err == nil {
				t.Fatal("reset succeeded despite an unwritable destination")
			}
		})
	}
}

func TestManagerPersistsWebTools(t *testing.T) {
	home := t.TempDir()
	m := newTestManager(home)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	initial, err := m.WebTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if initial.SearchProvider != "" || initial.FetchProvider != "" || len(initial.Providers) != 2 {
		t.Fatalf("unexpected initial web tools: %+v", initial)
	}
	if initial.Providers[0].Name != "tavily" || initial.Providers[0].APIKeySet || initial.Providers[0].APIKey != "" {
		t.Fatalf("unexpected initial tavily provider: %+v", initial.Providers[0])
	}

	key := "  tvly-secret  "
	updated, err := m.PatchWebTools(ctx, WebToolsUpdate{
		Providers: map[string]WebToolProviderUpdate{
			"tavily": {APIKey: &key},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.SearchProvider != "" || updated.FetchProvider != "" {
		t.Fatalf("saving a key must not select a provider: %+v", updated)
	}
	selected := "tavily"
	updated, err = m.PatchWebTools(ctx, WebToolsUpdate{SearchProvider: &selected, FetchProvider: &selected})
	if err != nil {
		t.Fatal(err)
	}
	if got := updated.Providers[0].APIKey; got != "tvly-secret" {
		t.Fatalf("api key should be trimmed, got %q", got)
	}
	if ok := updated.Providers[0].APIKeySet; !ok {
		t.Fatalf("api key should be marked configured: %+v", updated.Providers[0])
	}
	stored, ok, err := m.TavilyAPIKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || stored != "tvly-secret" {
		t.Fatalf("unexpected tavily api key: %q %v", stored, ok)
	}
	webToolsPath := home + "/config/plugin-connections.yaml"
	b, err := os.ReadFile(webToolsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "tvly-secret") || !strings.Contains(string(b), "credential_ref:") || !strings.Contains(string(b), "method_id: tavily") {
		t.Fatal("expected encrypted tavily credential reference")
	}

	empty := ""
	cleared, err := m.PatchWebTools(ctx, WebToolsUpdate{
		Providers: map[string]WebToolProviderUpdate{
			"tavily": {APIKey: &empty},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Providers[0].APIKeySet || cleared.Providers[0].APIKey != "" {
		t.Fatalf("clear should remove tavily api key: %+v", cleared.Providers[0])
	}
	if cleared.SearchProvider != "" || cleared.FetchProvider != "" {
		t.Fatalf("clear should disable tavily providers: %+v", cleared)
	}
	stored, ok, err = m.TavilyAPIKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ok || stored != "" {
		t.Fatalf("cleared tavily api key should be empty: %q %v", stored, ok)
	}
	b, err = os.ReadFile(webToolsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "tvly-secret") || strings.Contains(string(b), "token:") {
		t.Fatalf("cleared web.yaml must not keep api key:\n%s", b)
	}
}

func TestWriteYAMLDoesNotFollowPredictableTempSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.yaml")
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path+".tmp"); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := writeYAML(path, map[string]any{"version": 1}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep" {
		t.Fatalf("predictable temp target changed: %q", data)
	}
}

func TestToolOutputTextSettingDefaultsOnAndPersists(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	m := newTestManager(home)
	if err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	settings, err := m.Settings(ctx)
	if err != nil || settings[SettingToolOutputTextEnabled] != "true" {
		t.Fatalf("default: %v %v", settings, err)
	}
	if err := m.SetSettings(ctx, map[string]string{SettingToolOutputTextEnabled: "false"}); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSettings(ctx, map[string]string{SettingShowReasoning: "false"}); err != nil {
		t.Fatal(err)
	}
	reloaded := newTestManager(home)
	if err := reloaded.Prepare(); err != nil {
		t.Fatal(err)
	}
	settings, err = reloaded.Settings(ctx)
	if err != nil || settings[SettingToolOutputTextEnabled] != "false" {
		t.Fatal("setting did not persist")
	}
	if err := reloaded.SetSettings(ctx, map[string]string{SettingToolOutputTextEnabled: "true"}); err != nil {
		t.Fatal(err)
	}
	settings, err = newTestManager(home).Settings(ctx)
	if err != nil || settings[SettingToolOutputTextEnabled] != "true" {
		t.Fatal("enabling did not persist")
	}
	if err := reloaded.SetSettings(ctx, map[string]string{SettingToolOutputTextEnabled: "not a boolean"}); err == nil {
		t.Fatal("invalid flag accepted")
	}
}

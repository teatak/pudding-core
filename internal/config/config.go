// Package config owns user-editable YAML configuration under the Pudding home.
package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/store"
	"gopkg.in/yaml.v3"
)

const (
	settingsFile = "settings.yaml"
	profilesFile = "profiles.yaml"
)

const (
	SettingToolResultCoolingEnabled     = "tool_result_cooling_enabled"
	SettingToolResultCoolingKeepTurns   = "tool_result_cooling_keep_turns"
	SettingCompactTailInputTurns        = "compact_tail_input_turns"
	SettingCompactAutoThresholdPercent  = "compact_auto_threshold_percent"
	SettingAgyAutoCompactOverride       = "agy_auto_compact_override"
	SettingShowCompactSummary           = "show_compact_summary"
	SettingShowReasoning                = "show_reasoning"
	SettingShowRawToolInfo              = "show_raw_tool_info"
	SettingShowPluginPreviewVersions    = "show_plugin_preview_versions"
	SettingShowWidgetPreviewVersions    = "show_widget_preview_versions"
	SettingToolOutputTextEnabled        = "tool_output_text_enabled"
	SettingDeveloperApprovalDiagnostics = "developer_approval_diagnostics"
	SettingEditorFontFamily             = "editor_font_family"
	SettingEditorFontSize               = "editor_font_size"
	SettingEditorLineHeight             = "editor_line_height"
)

const (
	DefaultToolResultCoolingKeepTurns  = 2
	DefaultCompactTailInputTurns       = 2
	DefaultCompactAutoThresholdPercent = 80
	DefaultAgyAutoCompactOverride      = "80%"
	DefaultEditorFontFamily            = "ui-monospace, SFMono-Regular, Menlo, Monaco, Cascadia Code, Consolas, monospace"
	DefaultEditorFontSize              = 12
	DefaultEditorLineHeight            = 20
)

var ErrInvalidSetting = errors.New("config: invalid setting")

type Manager struct {
	credentials        *credentialstore.Store
	profileCredentials *credentialstore.Store
	homeDir            string
	dir                string
	mu                 sync.Mutex
}

func NewManager(homeDir string) *Manager {
	cipher := credentialstore.NewBridge(homeDir)
	return &Manager{
		homeDir:            homeDir,
		dir:                filepath.Join(homeDir, "config"),
		credentials:        credentialstore.New(homeDir, cipher),
		profileCredentials: credentialstore.NewScoped(homeDir, "providers", cipher),
	}
}

// WithCredentialCipher is configured before use (tests or a native host backend).
func (m *Manager) WithCredentialCipher(cipher credentialstore.Cipher) *Manager {
	m.credentials = credentialstore.New(m.homeDir, cipher)
	m.profileCredentials = credentialstore.NewScoped(m.homeDir, "providers", cipher)
	return m
}

func (m *Manager) Prepare() error {
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return fmt.Errorf("config: mkdir %s: %w", m.dir, err)
	}
	if _, err := os.Stat(m.path(settingsFile)); errors.Is(err, os.ErrNotExist) {
		if err := m.writeSettings(defaultSettingsYAML()); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if _, err := os.Stat(m.path(profilesFile)); errors.Is(err, os.ErrNotExist) {
		if err := m.writeProfiles(profilesYAML{Version: 1, Profiles: map[string]*store.ProviderProfile{}}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if _, err := os.Stat(m.path(audioFile)); errors.Is(err, os.ErrNotExist) {
		if err := m.writeAudio(DefaultAudioConfig()); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return nil
}

func (m *Manager) Settings(_ context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readSettings()
	if err != nil {
		return nil, err
	}
	return cfg.asMap(), nil
}

func (m *Manager) SetSettings(_ context.Context, kv map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readSettings()
	if err != nil {
		return err
	}
	for k, v := range kv {
		if err := cfg.set(k, v); err != nil {
			return err
		}
	}
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	return m.writeSettings(cfg)
}

// ResetSettings restores settings.yaml to the defaults owned by this manager.
// Other configuration files, including pudding.md, are intentionally untouched.
func (m *Manager) ResetSettings(_ context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := defaultSettingsYAML()
	if err := m.writeSettings(cfg); err != nil {
		return nil, err
	}
	return cfg.asMap(), nil
}

type UserPromptView struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Exists  bool   `json:"exists"`
}

func (m *Manager) UserPrompt(_ context.Context) (*UserPromptView, error) {
	path := prompt.UserInstructionPath(m.homeDir)
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &UserPromptView{Path: path}, nil
		}
		return nil, fmt.Errorf("config: read user prompt %s: %w", path, err)
	}
	return &UserPromptView{Path: path, Content: string(b), Exists: true}, nil
}

func (m *Manager) SetUserPrompt(_ context.Context, content string) (*UserPromptView, error) {
	if err := os.MkdirAll(m.homeDir, 0o700); err != nil {
		return nil, fmt.Errorf("config: mkdir %s: %w", m.homeDir, err)
	}
	path := prompt.UserInstructionPath(m.homeDir)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return nil, fmt.Errorf("config: write user prompt %s: %w", path, err)
	}
	return &UserPromptView{Path: path, Content: content, Exists: true}, nil
}

func (m *Manager) ListProviderProfiles(_ context.Context) ([]*store.ProviderProfile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readProfiles()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(cfg.Profiles))
	for id := range cfg.Profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*store.ProviderProfile, 0, len(ids))
	for _, id := range ids {
		out = append(out, cloneProfile(id, cfg.Profiles[id]))
	}
	return out, nil
}

func (m *Manager) GetProviderProfile(_ context.Context, id string) (*store.ProviderProfile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readProfiles()
	if err != nil {
		return nil, err
	}
	p, ok := cfg.Profiles[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return cloneProfile(id, p), nil
}

func (m *Manager) PutProviderProfile(_ context.Context, p *store.ProviderProfile) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := strings.TrimSpace(p.ProfileID())
	if id == "" {
		return store.ErrNotFound
	}
	cfg, err := m.readProfiles()
	if err != nil {
		return err
	}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]*store.ProviderProfile{}
	}
	cp := cloneProfile(id, p)
	cp.ID = ""
	cp.CredentialRef = ""
	if old := cfg.Profiles[id]; old != nil {
		cp.CredentialRef = old.CredentialRef
	}
	cp.CreatedAt = time.Time{}
	cp.UpdatedAt = time.Time{}
	cfg.Profiles[id] = cp
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	return m.writeProfiles(cfg)
}

func (m *Manager) DeleteProviderProfile(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readProfiles()
	if err != nil {
		return err
	}
	if _, ok := cfg.Profiles[id]; !ok {
		return store.ErrNotFound
	}
	delete(cfg.Profiles, id)
	return m.writeProfiles(cfg)
}

// UpdateProviderProfile reads and updates an existing profile under one lock.
// The callback must not perform I/O; upstream requests belong before this step.
func (m *Manager) UpdateProviderProfile(_ context.Context, id string, update func(*store.ProviderProfile) error) (*store.ProviderProfile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readProfiles()
	if err != nil {
		return nil, err
	}
	p, ok := cfg.Profiles[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	p = cloneProfile(id, p)
	if err := update(p); err != nil {
		return nil, err
	}
	cfg.Profiles[id] = p
	if err := m.writeProfiles(cfg); err != nil {
		return nil, err
	}
	return p, nil
}

func EffectiveAPIKey(p *store.ProviderProfile) string {
	if p == nil {
		return ""
	}
	if p.APIKey != "" {
		return p.APIKey
	}
	return ""
}

func (m *Manager) path(name string) string { return filepath.Join(m.dir, name) }

type settingsYAML struct {
	Developer developerSettingsYAML `yaml:"developer,omitempty"`
	Version   int                   `yaml:"version"`
	Compact   compactSettingsYAML   `yaml:"compact,omitempty"`
	Display   displaySettingsYAML   `yaml:"display,omitempty"`
	Editor    editorSettingsYAML    `yaml:"editor,omitempty"`
	Plugins   pluginsSettingsYAML   `yaml:"plugins,omitempty"`
	Widgets   widgetsSettingsYAML   `yaml:"widgets,omitempty"`
}

type developerSettingsYAML struct {
	ToolOutputTextEnabled *bool `yaml:"tool_output_text_enabled,omitempty"`
	ApprovalDiagnostics   bool  `yaml:"approval_diagnostics,omitempty"`
}

type compactSettingsYAML struct {
	ToolResultCoolingEnabled   *bool   `yaml:"tool_result_cooling_enabled,omitempty"`
	ToolResultCoolingKeepTurns *int    `yaml:"tool_result_cooling_keep_turns,omitempty"`
	TailInputTurns             int     `yaml:"tail_input_turns,omitempty"`
	AutoThresholdPercent       *int    `yaml:"auto_threshold_percent,omitempty"`
	AgyAutoCompactOverride     *string `yaml:"agy_auto_compact_override,omitempty"`
}

type displaySettingsYAML struct {
	CompactSummary *bool `yaml:"compact_summary,omitempty"`
	Reasoning      *bool `yaml:"reasoning,omitempty"`
	RawToolInfo    *bool `yaml:"raw_tool_info,omitempty"`
}

type editorSettingsYAML struct {
	FontFamily string `yaml:"font_family,omitempty"`
	FontSize   int    `yaml:"font_size,omitempty"`
	LineHeight *int   `yaml:"line_height,omitempty"`
}

type pluginsSettingsYAML struct {
	ContentPluginsSplit bool            `yaml:"content_plugins_split,omitempty"`
	ShowPreviewVersions *bool           `yaml:"show_preview_versions,omitempty"`
	Enabled             map[string]bool `yaml:"enabled,omitempty"`
}

type widgetsSettingsYAML struct {
	ShowPreviewVersions *bool `yaml:"show_preview_versions,omitempty"`
}

func (m *Manager) ListPluginEnablement(_ context.Context) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readSettings()
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(cfg.Plugins.Enabled))
	for id, enabled := range cfg.Plugins.Enabled {
		out[id] = enabled
	}
	return out, nil
}

func (m *Manager) SetPluginEnabled(_ context.Context, id string, enabled bool) error {
	id = store.CurrentPluginID(id)
	if id == "" {
		return fmt.Errorf("%w %q", ErrInvalidSetting, id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readSettings()
	if err != nil {
		return err
	}
	if cfg.Plugins.Enabled == nil {
		cfg.Plugins.Enabled = make(map[string]bool)
	}
	cfg.Plugins.Enabled[id] = enabled
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	return m.writeSettings(cfg)
}

func (m *Manager) DeletePluginEnablement(_ context.Context, id string) error {
	id = store.CurrentPluginID(id)
	if id == "" {
		return fmt.Errorf("%w %q", ErrInvalidSetting, id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg, err := m.readSettings()
	if err != nil {
		return err
	}
	if _, ok := cfg.Plugins.Enabled[id]; !ok {
		return nil
	}
	delete(cfg.Plugins.Enabled, id)
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	return m.writeSettings(cfg)
}

func defaultSettingsYAML() settingsYAML {
	return settingsYAML{Version: 1}
}

func (s settingsYAML) asMap() map[string]string {
	return map[string]string{
		SettingToolOutputTextEnabled:        formatBoolSetting(s.Developer.ToolOutputTextEnabled == nil || *s.Developer.ToolOutputTextEnabled),
		SettingDeveloperApprovalDiagnostics: formatBoolSetting(s.Developer.ApprovalDiagnostics),
		SettingToolResultCoolingEnabled:     formatBoolSetting(s.Compact.ToolResultCoolingEnabled == nil || *s.Compact.ToolResultCoolingEnabled),
		SettingToolResultCoolingKeepTurns:   strconv.Itoa(s.toolResultCoolingKeepTurns()),
		SettingCompactTailInputTurns:        strconv.Itoa(s.compactTailInputTurns()),
		SettingCompactAutoThresholdPercent:  strconv.Itoa(s.compactAutoThresholdPercent()),
		SettingAgyAutoCompactOverride:       s.agyAutoCompactOverride(),
		SettingShowCompactSummary:           formatBoolSetting(s.showCompactSummary()),
		SettingShowReasoning:                formatBoolSetting(s.showReasoning()),
		SettingShowRawToolInfo:              formatBoolSetting(s.showRawToolInfo()),
		SettingShowPluginPreviewVersions:    formatBoolSetting(s.showPluginPreviewVersions()),
		SettingShowWidgetPreviewVersions:    formatBoolSetting(s.Widgets.ShowPreviewVersions != nil && *s.Widgets.ShowPreviewVersions),
		SettingEditorFontFamily:             s.editorFontFamily(),
		SettingEditorFontSize:               strconv.Itoa(s.editorFontSize()),
		SettingEditorLineHeight:             strconv.Itoa(s.editorLineHeight()),
	}
}

func (s *settingsYAML) set(key, raw string) error {
	switch key {
	case SettingToolOutputTextEnabled:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Developer.ToolOutputTextEnabled = &v
	case SettingDeveloperApprovalDiagnostics:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Developer.ApprovalDiagnostics = v
	case SettingToolResultCoolingEnabled:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Compact.ToolResultCoolingEnabled = &v
	case SettingToolResultCoolingKeepTurns:
		n, err := parseIntSetting(raw, 0, 50)
		if err != nil {
			return err
		}
		s.Compact.ToolResultCoolingKeepTurns = &n
	case SettingCompactTailInputTurns:
		n, err := parseIntSetting(raw, 1, 50)
		if err != nil {
			return err
		}
		s.Compact.TailInputTurns = n
	case SettingCompactAutoThresholdPercent:
		n, err := parseIntSetting(raw, 0, 100)
		if err != nil {
			return err
		}
		s.Compact.AutoThresholdPercent = &n
	case SettingAgyAutoCompactOverride:
		value := strings.ToUpper(strings.TrimSpace(raw))
		if !validAgyAutoCompactOverride(value) {
			return fmt.Errorf("%w: expected an empty value, 1-100%% or 1-1048576 tokens (e.g. 800K)", ErrInvalidSetting)
		}
		s.Compact.AgyAutoCompactOverride = &value
	case SettingShowCompactSummary:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Display.CompactSummary = &v
	case SettingShowReasoning:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Display.Reasoning = &v
	case SettingShowRawToolInfo:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Display.RawToolInfo = &v
	case SettingShowPluginPreviewVersions:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Plugins.ShowPreviewVersions = &v
	case SettingShowWidgetPreviewVersions:
		v, err := parseBoolSetting(raw)
		if err != nil {
			return err
		}
		s.Widgets.ShowPreviewVersions = &v
	case SettingEditorFontFamily:
		v := strings.TrimSpace(raw)
		if v == "" || len(v) > 256 || strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("%w: expected non-empty font family up to 256 bytes", ErrInvalidSetting)
		}
		s.Editor.FontFamily = v
	case SettingEditorFontSize:
		n, err := parseIntSetting(raw, 10, 24)
		if err != nil {
			return err
		}
		s.Editor.FontSize = n
	case SettingEditorLineHeight:
		n, err := parseIntSetting(raw, 0, 40)
		if err != nil || (n > 0 && n < 12) {
			return fmt.Errorf("%w: expected 0 or integer 12..40", ErrInvalidSetting)
		}
		s.Editor.LineHeight = &n
	default:
		return fmt.Errorf("%w %q", ErrInvalidSetting, key)
	}
	return nil
}

func (s settingsYAML) toolResultCoolingKeepTurns() int {
	if s.Compact.ToolResultCoolingKeepTurns != nil {
		return *s.Compact.ToolResultCoolingKeepTurns
	}
	return DefaultToolResultCoolingKeepTurns
}

func (s settingsYAML) compactTailInputTurns() int {
	if s.Compact.TailInputTurns > 0 {
		return s.Compact.TailInputTurns
	}
	return DefaultCompactTailInputTurns
}

func (s settingsYAML) compactAutoThresholdPercent() int {
	if s.Compact.AutoThresholdPercent != nil {
		return *s.Compact.AutoThresholdPercent
	}
	return DefaultCompactAutoThresholdPercent
}

func (s settingsYAML) agyAutoCompactOverride() string {
	// An explicit empty value leaves agy's own environment untouched.
	if s.Compact.AgyAutoCompactOverride != nil {
		return *s.Compact.AgyAutoCompactOverride
	}
	return DefaultAgyAutoCompactOverride
}

func (s settingsYAML) showCompactSummary() bool {
	if s.Display.CompactSummary != nil {
		return *s.Display.CompactSummary
	}
	return true
}

func (s settingsYAML) showReasoning() bool {
	if s.Display.Reasoning != nil {
		return *s.Display.Reasoning
	}
	return true
}

func (s settingsYAML) showRawToolInfo() bool {
	if s.Display.RawToolInfo != nil {
		return *s.Display.RawToolInfo
	}
	return true
}

func (s settingsYAML) showPluginPreviewVersions() bool {
	if s.Plugins.ShowPreviewVersions != nil {
		return *s.Plugins.ShowPreviewVersions
	}
	return false
}

func (s settingsYAML) editorFontFamily() string {
	if value := strings.TrimSpace(s.Editor.FontFamily); value != "" {
		return value
	}
	return DefaultEditorFontFamily
}

func (s settingsYAML) editorFontSize() int {
	if s.Editor.FontSize >= 10 && s.Editor.FontSize <= 24 {
		return s.Editor.FontSize
	}
	return DefaultEditorFontSize
}

func (s settingsYAML) editorLineHeight() int {
	if s.Editor.LineHeight != nil {
		return *s.Editor.LineHeight
	}
	return DefaultEditorLineHeight
}

var agyCompactValue = regexp.MustCompile(`^([0-9]{1,7})(?:[.]([0-9]{1,6}))?([%KM]?)$`)

func validAgyAutoCompactOverride(value string) bool {
	if value == "" {
		return true
	}
	parts := agyCompactValue.FindStringSubmatch(value)
	if parts == nil {
		return false
	}
	// agy uses decimal K/M units. Only allow fractions that give whole tokens.
	scale := map[string]int{"K": 3, "M": 6}[parts[3]]
	if len(parts[2]) > scale {
		return false
	}
	n, err := strconv.Atoi(parts[1] + parts[2] + strings.Repeat("0", scale-len(parts[2])))
	limit := 1 << 20
	if parts[3] == "%" {
		limit = 100
	}
	return err == nil && n > 0 && n <= limit
}

func parseIntSetting(raw string, min, max int) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%w: expected integer %d..%d", ErrInvalidSetting, min, max)
	}
	return n, nil
}

func parseBoolSetting(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%w: expected boolean", ErrInvalidSetting)
	}
}

func formatBoolSetting(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

type profilesYAML struct {
	Version  int                               `yaml:"version"`
	Profiles map[string]*store.ProviderProfile `yaml:"profiles"`
}

func (m *Manager) readSettings() (settingsYAML, error) {
	var cfg settingsYAML
	if err := readYAML(m.path(settingsFile), &cfg); err != nil {
		return cfg, err
	}
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	// Migrate saved enablement once. Explicit canonical settings win. Sorting
	// also gives the newer legacy "artifacts" switch precedence over "studio"
	// when neither has an explicit "artifact" setting; map order must not decide.
	// Likewise, the newer "subsession" switch takes precedence over "collaboration".
	changed := false
	ids := make([]string, 0, len(cfg.Plugins.Enabled))
	for id := range cfg.Plugins.Enabled {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if (ids[i] == "subsession") != (ids[j] == "subsession") {
			return ids[i] == "subsession"
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		enabled := cfg.Plugins.Enabled[id]
		current := store.CurrentPluginID(id)
		if current == id {
			continue
		}
		if _, exists := cfg.Plugins.Enabled[current]; !exists {
			cfg.Plugins.Enabled[current] = enabled
		}
		delete(cfg.Plugins.Enabled, id)
		changed = true
	}
	// Inherit the former all-content switch only on upgrade. Subsequent toggles
	// are independent; loading the old plugin never loads the new capabilities.
	if !cfg.Plugins.ContentPluginsSplit {
		if enabled, exists := cfg.Plugins.Enabled["artifact"]; exists {
			for _, id := range []string{"page-authoring", "sheet-authoring"} {
				if _, explicit := cfg.Plugins.Enabled[id]; !explicit {
					cfg.Plugins.Enabled[id] = enabled
				}
			}
		}
		cfg.Plugins.ContentPluginsSplit = true
		changed = true
	}
	if changed {
		if err := m.writeSettings(cfg); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

func (m *Manager) writeSettings(cfg settingsYAML) error {
	if cfg.Version == 0 {
		cfg.Version = 1
	}
	return writeYAML(m.path(settingsFile), cfg)
}

func readYAML(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil
	}
	if err := yaml.Unmarshal(b, v); err != nil {
		return fmt.Errorf("config: parse %s: %w", path, err)
	}
	return nil
}

func writeYAML(path string, v any, durable ...bool) error {
	b, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if len(durable) > 0 && durable[0] {
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	if len(durable) > 0 && durable[0] {
		return credentialstore.SyncDirectory(filepath.Dir(path))
	}
	return nil
}

func cloneProfile(id string, p *store.ProviderProfile) *store.ProviderProfile {
	if p == nil {
		return nil
	}
	cp := *p
	cp.ID = id
	cp.Models = append([]store.ProviderModel(nil), p.Models...)
	return &cp
}

package config

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/store"
)

const (
	agentsFile    = "agents.yaml"
	agentsVersion = 2
	AgyCompactEnv = "AGY_CLI_AUTO_COMPACT_OVERRIDE"
)

var agentEnvKey = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*$")
var ErrAgentEnv = fmt.Errorf("%w: invalid agent environment", ErrInvalidSetting)
var ErrAgentThreshold = fmt.Errorf("%w: invalid AGY auto-compaction threshold", ErrInvalidSetting)

var ErrAgentConflict = errors.New("agent already configured")

type AgentProfile struct {
	ID          string            `yaml:"id" json:"id"`
	DisplayName string            `yaml:"display_name" json:"displayName"`
	Command     string            `yaml:"command" json:"command"`
	Args        []string          `yaml:"args" json:"args"`
	Env         map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Enabled     bool              `yaml:"enabled" json:"enabled"`
}

type agentsYAML struct {
	Version int            `yaml:"version"`
	Agents  []AgentProfile `yaml:"agents"`
}

// The original CLI identities also key saved native sessions and model preferences.
// Only the exact agy ACP invocation can opt into the specialized AGY runtime.
func (p AgentProfile) legacyID() string {
	program := filepath.Base(p.Command)
	if runtime.GOOS == "windows" {
		program = strings.ToLower(program)
		switch filepath.Ext(program) {
		case ".exe", ".cmd", ".bat":
			program = strings.TrimSuffix(program, filepath.Ext(program))
		}
	} else {
		program = strings.TrimSuffix(program, ".exe")
	}
	if program == "agy" && slices.Equal(p.Args, []string{"acp"}) {
		return acp.Provider
	}
	if slices.Equal(p.Args, []string{"--acp"}) {
		switch program {
		case "qodercli", "qoder":
			return acp.QoderProvider
		case "qoderclicn":
			return acp.QoderCNProvider
		}
	}
	return ""
}

func (p AgentProfile) Agent() acp.Agent {
	programs := []string{p.Command}
	if p.Command == "qodercli" && p.legacyID() == acp.QoderProvider {
		programs = acp.Qoder.Programs
	}
	if p.ID == "" {
		p.ID = p.legacyID()
	}
	return acp.Agent{Provider: p.ID, Name: p.DisplayName, Programs: programs, Args: p.Args, Env: p.Env}
}

func (p *AgentProfile) Normalize() error {
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	p.Command = strings.TrimSpace(p.Command)
	if p.DisplayName == "" || p.Command == "" || strings.ContainsAny(p.Command, "\x00\r\n") ||
		!filepath.IsAbs(p.Command) && (strings.ContainsAny(p.Command, "/\\ \t") || p.Command == "." || p.Command == "..") {
		return ErrInvalidSetting
	}
	if p.Args == nil {
		p.Args = []string{}
	}
	for _, arg := range p.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return ErrInvalidSetting
		}
	}
	for key, value := range p.Env {
		if !agentEnvKey.MatchString(key) || strings.EqualFold(key, acp.HostedProcessEnv) || strings.ContainsAny(value, "\x00\r\n") {
			return ErrAgentEnv
		}
	}
	// Older Windows launchers such as agy.cmd were saved as generic ACP
	// profiles. Their stored IDs also key native sessions and must keep
	// selecting the generic runtime. SaveAgent checks changes of type.
	kind := p.legacyID()
	if strings.HasPrefix(p.ID, "local_agent:acp_") && (kind == "" || runtime.GOOS == "windows") {
		return nil
	}
	if p.ID != "" && p.ID != kind {
		return fmt.Errorf("%w: incompatible agent identity", ErrInvalidSetting)
	}
	if value, ok := p.Env[AgyCompactEnv]; ok && kind == acp.Provider {
		value = strings.ToUpper(strings.TrimSpace(value))
		if !validAgyAutoCompactOverride(value) {
			return ErrAgentThreshold
		}
		if value == "" {
			delete(p.Env, AgyCompactEnv)
		} else {
			p.Env[AgyCompactEnv] = value
		}
	}
	return nil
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

// An existing file, even an empty list, records the user's choice after upgrade.
// Persist the migrated profiles before retiring the legacy settings entry.
func (m *Manager) PrepareAgents(ctx context.Context, used func(context.Context, string) (bool, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cfg agentsYAML
	err := readYAML(m.path(agentsFile), &cfg)
	first := errors.Is(err, os.ErrNotExist)
	if !first && err != nil {
		return err
	}
	if !first && cfg.Version >= agentsVersion {
		return nil
	}
	settings, err := m.readSettings()
	if err != nil {
		return err
	}
	legacy := settings.Compact.LegacyAgyAutoCompactOverride
	if first {
		for _, agent := range []acp.Agent{acp.Antigravity, acp.Qoder, acp.QoderCN} {
			found, err := used(ctx, agent.Provider)
			if err != nil {
				return err
			}
			if found || agent.Provider == acp.Provider && legacy != nil {
				cfg.Agents = append(cfg.Agents, AgentProfile{ID: agent.Provider, DisplayName: agent.Name, Command: agent.Programs[0], Args: agent.Args, Enabled: true})
			}
		}
	}
	for i := range cfg.Agents {
		p := &cfg.Agents[i]
		if p.ID != acp.Provider {
			continue
		}
		// Missing previously meant 80%. Explicitly empty inherits the shell's value.
		value := "80%"
		if legacy != nil {
			value = *legacy
		}
		if _, set := p.Env[AgyCompactEnv]; !set && value != "" {
			if p.Env == nil {
				p.Env = map[string]string{}
			}
			p.Env[AgyCompactEnv] = value
		}
	}
	cfg.Version = agentsVersion
	if err := writeYAML(m.path(agentsFile), cfg, true); err != nil {
		return err
	}
	if legacy != nil {
		settings.Compact.LegacyAgyAutoCompactOverride = nil
		return m.writeSettings(settings)
	}
	return nil
}

func (m *Manager) readAgents() ([]AgentProfile, error) {
	var cfg agentsYAML
	if err := readYAML(m.path(agentsFile), &cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if cfg.Agents == nil {
		return []AgentProfile{}, nil
	}
	seen := map[string]bool{}
	for i := range cfg.Agents {
		p := &cfg.Agents[i]
		if p.ID == "" || seen[p.ID] || p.Normalize() != nil {
			return nil, fmt.Errorf("invalid agent %q in %s", p.ID, agentsFile)
		}
		seen[p.ID] = true
	}
	return cfg.Agents, nil
}

func (m *Manager) ListAgents() ([]AgentProfile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readAgents()
}

func (m *Manager) SaveAgent(id string, p AgentProfile) (AgentProfile, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	agents, err := m.readAgents()
	if err != nil {
		return p, err
	}
	p.ID = id
	if err = p.Normalize(); err != nil {
		return p, err
	}
	if id == "" {
		p.ID = p.legacyID()
		if p.ID == "" {
			p.ID = store.NewID("local_agent:acp")
		}
	}
	index := -1
	for i, old := range agents {
		if old.ID == id {
			if old.legacyID() != p.legacyID() {
				return p, fmt.Errorf("%w: incompatible agent identity", ErrInvalidSetting)
			}
			index = i
			continue
		}
		if old.ID == p.ID || strings.EqualFold(p.DisplayName, old.DisplayName) || old.Command == p.Command && slices.Equal(old.Args, p.Args) && maps.Equal(old.Env, p.Env) {
			return p, ErrAgentConflict
		}
	}
	if id == "" {
		agents = append(agents, p)
	} else if index < 0 {
		return p, store.ErrNotFound
	} else {
		agents[index] = p
	}
	return p, writeYAML(m.path(agentsFile), agentsYAML{agentsVersion, agents}, true)
}

func (m *Manager) DeleteAgent(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	agents, err := m.readAgents()
	if err != nil {
		return err
	}
	for i, p := range agents {
		if p.ID == id {
			return writeYAML(m.path(agentsFile), agentsYAML{agentsVersion, slices.Delete(agents, i, i+1)}, true)
		}
	}
	return store.ErrNotFound
}

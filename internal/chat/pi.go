package chat

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"

	agent "github.com/saanuregh/agent-cli-connector"
	"github.com/saanuregh/agent-cli-connector/pi"
)

type piBackend struct{ provider *pi.Provider }
func Pi() backend { return piBackend{provider: pi.New(pi.Options{})} }
func (piBackend) Name() string               { return "Pi" }
func (piBackend) Product() string            { return "Pi" }
func (piBackend) Command() string            { return "tpi" }
func (b piBackend) Provider() agent.Provider { return b.provider }

type piSettingsFile struct {
	DefaultProvider      string            `json:"defaultProvider"`
	DefaultModel         string            `json:"defaultModel"`
	DefaultThinkingLevel string            `json:"defaultThinkingLevel"`
	ModelThinkingLevels  map[string]string `json:"modelThinkingLevels"`
}

func readPiSettings() piSettingsFile {
	home, err := os.UserHomeDir()
	if err != nil || home == "" { return piSettingsFile{} }
	data, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "settings.json"))
	if err != nil { return piSettingsFile{} }
	var cfg piSettingsFile
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

func (piBackend) DefaultModel() string { return readPiSettings().DefaultModel }

func (piBackend) Defaults(string) (agent.PermissionMode, agent.Effort) {
	cfg := readPiSettings()
	effort := cfg.DefaultThinkingLevel
	if cfg.DefaultProvider != "" && cfg.DefaultModel != "" {
		if lvl, ok := cfg.ModelThinkingLevels[cfg.DefaultProvider+"/"+cfg.DefaultModel]; ok && lvl != "" {
			effort = lvl
		}
	}
	return agent.PermissionBypass, agent.Effort(effort)
}

func (piBackend) Prepare(*agent.Config) {}
func (piBackend) Flags(*flag.FlagSet) func(*agent.Config) { return func(*agent.Config) {} }
func (b piBackend) Start(ctx context.Context, cfg agent.Config) (agent.Session, error) { return b.provider.Start(ctx, cfg) }
func (piBackend) Warm(context.Context, agent.Config) { go fastListPiSessions(500) }
func (piBackend) Close()                             {}
func (piBackend) Efforts() []agent.Effort {
	return []agent.Effort{agent.EffortNone, agent.EffortMinimal, agent.EffortLow, agent.EffortMedium, agent.EffortHigh, agent.EffortXHigh, agent.EffortMax}
}
func (piBackend) Has(f feature) bool { return f == featExport }
func (b piBackend) SessionExists(ctx context.Context, id, cwd string) error {
	_, err := b.provider.ReadHistory(ctx, id, agent.ReadHistoryOptions{Cwd: cwd, Limit: 1})
	return err
}
func (piBackend) FileSuggestions(context.Context, agent.Session, string, string) ([]string, error) { return nil, agent.ErrUnsupported }
func (b piBackend) Models(ctx context.Context, _ agent.Session) []agent.Model {
	if models := readPiModels(); len(models) > 0 {
		return models
	}
	models, err := b.provider.ListModels(ctx)
	if err != nil { return nil }
	return models
}

type piModelsFile struct {
	Providers map[string]struct {
		Models []struct {
			ID               string             `json:"id"`
			Name             string             `json:"name"`
			Reasoning        bool               `json:"reasoning"`
			ContextWindow    int64              `json:"contextWindow"`
			ThinkingLevelMap map[string]*string `json:"thinkingLevelMap"`
		} `json:"models"`
	} `json:"providers"`
}

func piPreferredEffort(model string) agent.Effort {
	cfg := readPiSettings()
	if len(cfg.ModelThinkingLevels) == 0 {
		return ""
	}
	if lvl, ok := cfg.ModelThinkingLevels[model]; ok && lvl != "" {
		return normalizePiEffort(lvl)
	}
	short := shortModel(model)
	if cfg.DefaultProvider != "" {
		if lvl, ok := cfg.ModelThinkingLevels[cfg.DefaultProvider+"/"+short]; ok && lvl != "" {
			return normalizePiEffort(lvl)
		}
	}
	for k, lvl := range cfg.ModelThinkingLevels {
		if lvl != "" && shortModel(k) == short {
			return normalizePiEffort(lvl)
		}
	}
	return ""
}

func normalizePiEffort(lvl string) agent.Effort {
	s := strings.ToLower(strings.TrimSpace(lvl))
	if s == "off" {
		return agent.EffortNone
	}
	return agent.Effort(s)
}

func parsePiEfforts(m map[string]*string, reasoning bool) []agent.Effort {
	if len(m) == 0 {
		if !reasoning {
			return nil
		}
		return []agent.Effort{agent.EffortLow, agent.EffortMedium, agent.EffortHigh}
	}
	order := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	var out []agent.Effort
	for _, k := range order {
		if v, ok := m[k]; ok && v != nil && strings.TrimSpace(*v) != "" {
			eff := normalizePiEffort(*v)
			if !slices.Contains(out, eff) {
				out = append(out, eff)
			}
		}
	}
	return out
}

// readPiModels reads ~/.pi/agent/models.json directly so tpi's model picker
// is ready immediately at startup without waiting for a Pi CLI subprocess,
// and carries each model's exact supported thinking levels from thinkingLevelMap.
func readPiModels() []agent.Model {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "models.json"))
	if err != nil {
		return nil
	}
	var mf piModelsFile
	if err := json.Unmarshal(data, &mf); err != nil {
		return nil
	}
	cfg := readPiSettings()
	var provNames []string
	for p := range mf.Providers {
		provNames = append(provNames, p)
	}
	slices.Sort(provNames)
	// Put defaultProvider first for stable, predictable ordering.
	if cfg.DefaultProvider != "" {
		if idx := slices.Index(provNames, cfg.DefaultProvider); idx > 0 {
			provNames = append([]string{cfg.DefaultProvider}, append(provNames[:idx], provNames[idx+1:]...)...)
		}
	}
	var out []agent.Model
	for _, prov := range provNames {
		for _, m := range mf.Providers[prov].Models {
			if m.ID == "" {
				continue
			}
			fullID := prov + "/" + m.ID
			isDef := m.ID == cfg.DefaultModel || fullID == cfg.DefaultModel
			out = append(out, agent.Model{
				ID:            fullID,
				ResolvedID:    m.ID,
				DisplayName:   firstNonEmpty(m.Name, m.ID),
				IsDefault:     isDef,
				Efforts:       parsePiEfforts(m.ThinkingLevelMap, m.Reasoning),
				ContextWindow: m.ContextWindow,
			})
		}
	}
	return out
}

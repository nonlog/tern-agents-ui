package chat

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"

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
func (piBackend) Warm(context.Context, agent.Config) {}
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
	models, err := b.provider.ListModels(ctx)
	if err != nil { return nil }
	return models
}

package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agent "github.com/saanuregh/agent-cli-connector"
	"github.com/saanuregh/agent-cli-connector/providerkit"
)

type droidBackend struct{ provider *droidProvider }

// Droid returns the Factory Droid backend for tdroid.
func Droid() backend { return droidBackend{provider: &droidProvider{}} }

func (droidBackend) Name() string               { return "Droid" }
func (droidBackend) Product() string            { return "Droid" }
func (droidBackend) Command() string            { return "tdroid" }
func (b droidBackend) Provider() agent.Provider { return b.provider }

type factorySettingsFile struct {
	Model                        string         `json:"model"`
	CompactionTokenLimitPerModel map[string]int `json:"compactionTokenLimitPerModel"`
	CustomModels                 []struct {
		Model           string `json:"model"`
		DisplayName     string `json:"displayName"`
		Provider        string `json:"provider"`
		MaxContextLimit int    `json:"maxContextLimit"`
		ReasoningEffort string `json:"reasoningEffort"`
		EnableThinking  bool   `json:"enableThinking"`
	} `json:"customModels"`
	SessionDefaultSettings struct {
		AutonomyLevel   string `json:"autonomyLevel"`
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoningEffort"`
	} `json:"sessionDefaultSettings"`
}

func readFactorySettings() factorySettingsFile {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return factorySettingsFile{}
	}
	data, err := os.ReadFile(filepath.Join(home, ".factory", "settings.json"))
	if err != nil {
		return factorySettingsFile{}
	}
	var cfg factorySettingsFile
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

func (droidBackend) DefaultModel() string {
	cfg := readFactorySettings()
	if cfg.SessionDefaultSettings.Model != "" {
		return cfg.SessionDefaultSettings.Model
	}
	return cfg.Model
}

func (droidBackend) Defaults(string) (agent.PermissionMode, agent.Effort) {
	cfg := readFactorySettings()
	mode := agent.PermissionDefault
	switch strings.ToLower(cfg.SessionDefaultSettings.AutonomyLevel) {
	case "high":
		mode = agent.PermissionBypass
	case "medium", "low":
		mode = agent.PermissionAcceptEdits
	}
	return mode, agent.Effort(cfg.SessionDefaultSettings.ReasoningEffort)
}

func (droidBackend) Prepare(*agent.Config) {}
func (droidBackend) Flags(*flag.FlagSet) func(*agent.Config) {
	return func(*agent.Config) {}
}
func (b droidBackend) Start(ctx context.Context, cfg agent.Config) (agent.Session, error) {
	return b.provider.Start(ctx, cfg)
}
func (droidBackend) Warm(context.Context, agent.Config) {}
func (droidBackend) Close()                             {}
func (droidBackend) Efforts() []agent.Effort {
	return []agent.Effort{agent.EffortNone, agent.EffortLow, agent.EffortMedium, agent.EffortHigh, agent.EffortXHigh, agent.EffortMax}
}
func (droidBackend) Has(f feature) bool { return f == featExport }
func (droidBackend) SessionExists(context.Context, string, string) error {
	return nil
}
func (droidBackend) FileSuggestions(context.Context, agent.Session, string, string) ([]string, error) {
	return nil, agent.ErrUnsupported
}
func (b droidBackend) Models(ctx context.Context, _ agent.Session) []agent.Model {
	models, err := b.provider.ListModels(ctx)
	if err != nil {
		return nil
	}
	return models
}

// droidProvider implements agent.Provider + agent.ModelLister on top of "droid exec -o stream-json".
type droidProvider struct{}

func (*droidProvider) Name() string { return "droid" }

func (*droidProvider) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Streaming:      true,
		SetModel:       true,
		SetEffort:      true,
		Interrupt:      true,
		Resume:         true,
		ReasoningStream: true,
		PermissionModes: []agent.PermissionMode{
			agent.PermissionBypass,
			agent.PermissionAcceptEdits,
			agent.PermissionPlan,
			agent.PermissionDefault,
		},
	}
}

func (*droidProvider) ListModels(context.Context) ([]agent.Model, error) {
	cfg := readFactorySettings()
	def := cfg.SessionDefaultSettings.Model
	if def == "" {
		def = cfg.Model
	}
	var out []agent.Model
	seen := map[string]bool{}
	for _, cm := range cfg.CustomModels {
		id := "custom:" + strings.ReplaceAll(cm.DisplayName, " ", "-") + "-0"
		if cm.DisplayName == "" {
			id = cm.Model
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, agent.Model{
			ID:                id,
			DisplayName:       firstNonEmpty(cm.DisplayName, cm.Model),
			IsDefault:         id == def,
			Efforts: []agent.Effort{agent.EffortNone, agent.EffortLow, agent.EffortMedium, agent.EffortHigh, agent.EffortXHigh, agent.EffortMax},
			ContextWindow:     int64(cm.MaxContextLimit),
		})
	}
	builtins := []struct{ id, name string }{
		{"claude-opus-5-5", "Opus 5.5"},
		{"gpt-6.1-sol", "GPT-6.1 Sol"},
		{"gemini-3.1-pro-preview", "Gemini 3.1 Pro"},
		{"deepseek-v4.1-flash", "DeepSeek V4.1 Flash"},
		{"glm-5.3-flash", "GLM-5.3-Flash"},
		{"muse-spark-1.3", "Muse Spark 1.3"},
	}
	for _, b := range builtins {
		if seen[b.id] {
			continue
		}
		out = append(out, agent.Model{
			ID:             b.id,
			DisplayName:    b.name,
			IsDefault:      b.id == def,
			Efforts: []agent.Effort{agent.EffortNone, agent.EffortLow, agent.EffortMedium, agent.EffortHigh, agent.EffortXHigh, agent.EffortMax},
		})
	}
	return out, nil
}

func (p *droidProvider) Start(_ context.Context, cfg agent.Config) (agent.Session, error) {
	if _, err := findDroidBinary(); err != nil {
		return nil, err
	}
	cwd := cfg.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	model := cfg.Model
	if model == "" {
		model = (droidBackend{}).DefaultModel()
	}
	effort := cfg.Effort
	if effort == "" {
		_, effort = (droidBackend{}).Defaults(cwd)
	}
	mode := cfg.PermissionMode
	if mode == "" {
		mode, _ = (droidBackend{}).Defaults(cwd)
	}
	rt := providerkit.NewRuntime("droid", cfg)
	s := &droidSession{
		rt:        rt,
		caps:      p.Capabilities(),
		cwd:       cwd,
		model:     model,
		effort:    effort,
		mode:      mode,
		sessionID: cfg.Resume,
	}
	if s.sessionID != "" {
		rt.SetSessionID(s.sessionID)
	}
	rt.Started(&agent.SessionStarted{
		Info:         s.Info(),
	})
	return s, nil
}

func findDroidBinary() (string, error) {
	if p, err := exec.LookPath("droid"); err == nil {
		return p, nil
	}
	if p, err := exec.LookPath("droid.cmd"); err == nil {
		return p, nil
	}
	// Scoop nodejs-lts fallback
	for _, cand := range []string{
		`D:ProgramsScoopapps
odejs-ltscurrentindroid.cmd`,
		`D:ProgramsScoopshimsdroid.cmd`,
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	return "", errors.New("droid CLI not found in PATH")
}

type droidSession struct {
	rt        *providerkit.Runtime
	caps      agent.Capabilities
	mu        sync.Mutex
	cwd       string
	model     string
	effort    agent.Effort
	mode      agent.PermissionMode
	sessionID string
	activeCmd *exec.Cmd
	turnSeq   atomic.Int64
	closed    bool
}

func (s *droidSession) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}
func (s *droidSession) Provider() string               { return "droid" }
func (s *droidSession) Capabilities() agent.Capabilities { return s.caps }
func (s *droidSession) Events() <-chan agent.Event     { return s.rt.Events() }
func (s *droidSession) PendingRequests() []agent.Request { return s.rt.PendingRequests() }
func (s *droidSession) Done() <-chan struct{}          { return s.rt.Done() }
func (s *droidSession) Err() error                     { return s.rt.Err() }

func (s *droidSession) Info() agent.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return agent.SessionInfo{
		ID:             s.sessionID,
		Provider:       "droid",
		Cwd:            s.cwd,
		Model:          s.model,
		Effort:         s.effort,
		PermissionMode: s.mode,
	}
}

func (s *droidSession) SetModel(_ context.Context, model string) error {
	s.mu.Lock()
	s.model = model
	info := agent.SessionInfo{ID: s.sessionID, Provider: "droid", Cwd: s.cwd, Model: s.model, Effort: s.effort, PermissionMode: s.mode}
	s.mu.Unlock()
	s.rt.Emit(&agent.SessionUpdated{Info: info})
	return nil
}

func (s *droidSession) SetEffort(_ context.Context, effort agent.Effort) error {
	s.mu.Lock()
	s.effort = effort
	info := agent.SessionInfo{ID: s.sessionID, Provider: "droid", Cwd: s.cwd, Model: s.model, Effort: s.effort, PermissionMode: s.mode}
	s.mu.Unlock()
	s.rt.Emit(&agent.SessionUpdated{Info: info})
	return nil
}

func (s *droidSession) SetPermissionMode(_ context.Context, mode agent.PermissionMode) error {
	s.mu.Lock()
	s.mode = mode
	info := agent.SessionInfo{ID: s.sessionID, Provider: "droid", Cwd: s.cwd, Model: s.model, Effort: s.effort, PermissionMode: s.mode}
	s.mu.Unlock()
	s.rt.Emit(&agent.SessionUpdated{Info: info})
	return nil
}

func (s *droidSession) Interrupt(_ context.Context) error {
	s.mu.Lock()
	cmd := s.activeCmd
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return nil
}

func (s *droidSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cmd := s.activeCmd
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	s.rt.Finish(nil)
	return nil
}

func (s *droidSession) Run(ctx context.Context, in agent.Input) (*agent.TurnResult, error) {
	return providerkit.Run(ctx, s, in)
}

func (s *droidSession) Send(_ context.Context, in agent.Input) (*agent.Turn, error) {
	var sb strings.Builder
	for _, p := range in.Parts {
		if p.Text != "" {
			if sb.Len() > 0 { sb.WriteByte('\n') }
			sb.WriteString(p.Text)
		}
	}
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return nil, errors.New("empty prompt")
	}
	turnID := fmt.Sprintf("droid-turn-%d", s.turnSeq.Add(1))
	turn, err := s.rt.NewTurn(turnID)
	if err != nil {
		return nil, err
	}
	go s.runTurn(turnID, text)
	return turn, nil
}

func (s *droidSession) runTurn(turnID, prompt string) {
	started := time.Now()
	s.rt.Emit(&agent.StatusChanged{Status: agent.StatusRunning})
	s.rt.Emit(&agent.TurnStarted{EventMeta: agent.EventMeta{TurnID: turnID}})
	s.rt.Emit(&agent.ItemCompleted{
		EventMeta: agent.EventMeta{TurnID: turnID},
		Item:      agent.Item{ID: turnID + "-user", TurnID: turnID, Kind: agent.ItemUserMessage, Status: agent.ItemDone, Text: prompt, Time: started},
	})

	s.mu.Lock()
	model, effort, mode, cwd, sid := s.model, s.effort, s.mode, s.cwd, s.sessionID
	s.mu.Unlock()

	args := []string{"exec", "-o", "stream-json", "--cwd", cwd}
	if model != "" {
		args = append(args, "-m", model)
	}
	if effort != "" {
		r := string(effort)
		if r == "none" {
			r = "off"
		}
		args = append(args, "-r", r)
	}
	switch mode {
	case agent.PermissionBypass:
		args = append(args, "--skip-permissions-unsafe")
	case agent.PermissionAcceptEdits:
		args = append(args, "--auto", "medium")
	case agent.PermissionPlan:
		args = append(args, "--use-spec")
	default:
		args = append(args, "--auto", "high")
	}
	if sid != "" {
		args = append(args, "-s", sid)
	}
	args = append(args, prompt)

	bin, err := findDroidBinary()
	if err != nil {
		s.finishTurn(turnID, started, err)
		return
	}
	var cmd *exec.Cmd
	if strings.HasSuffix(strings.ToLower(bin), ".cmd") {
		nodeBin := filepath.Join(filepath.Dir(filepath.Dir(bin)), "node.exe")
		droidJS := filepath.Join(filepath.Dir(bin), "node_modules", "droid", "bin", "droid")
		if _, err := os.Stat(nodeBin); err == nil {
			if _, err := os.Stat(droidJS); err == nil {
				cmd = exec.CommandContext(s.rt.Context(), nodeBin, append([]string{droidJS}, args...)...)
			}
		}
	}
	if cmd == nil {
		cmd = exec.CommandContext(s.rt.Context(), bin, args...)
	}
	cmd.Dir = cwd
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.finishTurn(turnID, started, err)
		return
	}
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		s.finishTurn(turnID, started, err)
		return
	}
	s.mu.Lock()
	s.activeCmd = cmd
	s.mu.Unlock()

	var errBuf strings.Builder
	if stderr != nil {
		go func() {
			_, _ = io.Copy(&errBuf, io.LimitReader(stderr, 8192))
		}()
	}

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var seq int
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev struct {
			Type       string          `json:"type"`
			Subtype    string          `json:"subtype"`
			SessionID  string          `json:"session_id"`
			Role       string          `json:"role"`
			ID         string          `json:"id"`
			Text       string          `json:"text"`
			Thinking   string          `json:"thinking"`
			FinalText  string          `json:"finalText"`
			ToolName   string          `json:"toolName"`
			ToolID     string          `json:"toolId"`
			Parameters json.RawMessage `json:"parameters"`
			Value      any             `json:"value"`
			IsError    bool            `json:"isError"`
			Error      string          `json:"error"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.SessionID != "" {
			s.mu.Lock()
			changed := s.sessionID != ev.SessionID
			s.sessionID = ev.SessionID
			info := agent.SessionInfo{ID: s.sessionID, Provider: "droid", Cwd: s.cwd, Model: s.model, Effort: s.effort, PermissionMode: s.mode}
			s.mu.Unlock()
			if changed {
				s.rt.SetSessionID(ev.SessionID)
				s.rt.Emit(&agent.SessionUpdated{Info: info})
			}
		}
		seq++
		itemID := firstNonEmpty(ev.ID, ev.ToolID, fmt.Sprintf("%s-i%d", turnID, seq))
		switch ev.Type {
		case "message":
			if ev.Role == "assistant" && strings.TrimSpace(ev.Text) != "" {
				s.rt.Emit(&agent.ItemCompleted{
					EventMeta: agent.EventMeta{TurnID: turnID},
					Item:      agent.Item{ID: itemID, TurnID: turnID, Kind: agent.ItemAssistantMessage, Status: agent.ItemDone, Text: ev.Text, Time: time.Now()},
				})
			}
		case "reasoning", "thinking":
			txt := firstNonEmpty(ev.Thinking, ev.Text)
			if strings.TrimSpace(txt) != "" {
				s.rt.Emit(&agent.ItemCompleted{
					EventMeta: agent.EventMeta{TurnID: turnID},
					Item:      agent.Item{ID: itemID, TurnID: turnID, Kind: agent.ItemReasoning, Status: agent.ItemDone, Text: txt, Time: time.Now()},
				})
			}
		case "tool_call":
			s.rt.Emit(&agent.ItemStarted{
				EventMeta: agent.EventMeta{TurnID: turnID},
				Item: agent.Item{
					ID:     itemID,
					TurnID: turnID,
					Kind:   agent.ItemToolCall,
					Status: agent.ItemRunning,
					Time:   time.Now(),
					Tool:   &agent.ToolCall{Name: ev.ToolName, Input: ev.Parameters},
				},
			})
		case "tool_result":
			outStr := ""
			if ev.Value != nil {
				switch v := ev.Value.(type) {
				case string:
					outStr = v
				default:
					if b, err := json.Marshal(v); err == nil {
						outStr = string(b)
					}
				}
			}
			st := agent.ItemDone
			if ev.IsError {
				st = agent.ItemFailed
			}
			s.rt.Emit(&agent.ItemCompleted{
				EventMeta: agent.EventMeta{TurnID: turnID},
				Item: agent.Item{
					ID:     itemID,
					TurnID: turnID,
					Kind:   agent.ItemToolCall,
					Status: st,
					Time:   time.Now(),
					Tool:   &agent.ToolCall{Name: ev.ToolName, Output: outStr, IsError: ev.IsError},
				},
			})
		case "completion":
			if ev.FinalText != "" && seq == 1 {
				s.rt.Emit(&agent.ItemCompleted{
					EventMeta: agent.EventMeta{TurnID: turnID},
					Item:      agent.Item{ID: turnID + "-final", TurnID: turnID, Kind: agent.ItemAssistantMessage, Status: agent.ItemDone, Text: ev.FinalText, Time: time.Now()},
				})
			}
		}
	}

	waitErr := cmd.Wait()
	s.mu.Lock()
	if s.activeCmd == cmd {
		s.activeCmd = nil
	}
	s.mu.Unlock()
	if waitErr != nil && errBuf.Len() > 0 {
		waitErr = fmt.Errorf("droid: %v (%s)", waitErr, firstLine(errBuf.String()))
	}
	s.finishTurn(turnID, started, waitErr)
}

func (s *droidSession) finishTurn(turnID string, started time.Time, err error) {
	res := &agent.TurnResult{
		TurnID:   turnID,
		Duration: time.Since(started),
		Err:      err,
	}
	s.rt.Emit(&agent.TurnCompleted{EventMeta: agent.EventMeta{TurnID: turnID}, Result: res})
	s.rt.Emit(&agent.StatusChanged{Status: agent.StatusIdle})
	s.rt.FinishTurn(turnID, res)
}

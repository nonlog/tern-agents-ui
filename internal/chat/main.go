// Package chat is a chat with a coding agent drawn natively by Tern. It
// speaks the Tern Surface Protocol on its terminal (an inline surface:
// transcript above, composer and status docked below) and drives the
// agent's CLI through agent-cli-connector.
package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agent "github.com/saanuregh/agent-cli-connector"
	"github.com/saanuregh/agent-cli-connector/claude"
	"github.com/stencil-hq/tern-sdk/go/tern"
)

// version is this program's version, reported to Tern and the agent.
const version = "0.3.0"

// command is the running program's name, for messages printed outside Tern.
var command = "tclaude"

// Main runs the chat with agent b; it parses the command line and exits on
// failure.
func Main(b backend) {
	command = b.Command()
	modelHelp := "model to use"
	if b.DefaultModel() == "" {
		modelHelp += " (default: your " + b.Name() + " settings)"
	}
	model := flag.String("model", b.DefaultModel(), modelHelp)
	mode := flag.String("mode", "", "permission mode: "+joinModes(b.Provider().Capabilities().PermissionModes)+" (default: your "+b.Name()+" settings)")
	effort := flag.String("effort", "", "reasoning effort, such as low or high (default: the model's)")
	resume := flag.String("resume", "", "session id to resume")
	cont := flag.Bool("continue", false, "resume the most recent conversation in the directory")
	cwd := flag.String("cwd", "", "working directory (default: the current one)")
	logFile := flag.String("log", "", "write diagnostics to this file")
	debug := flag.Bool("debug", false, "with -log, also log "+b.Product()+"'s own output, which can include conversation text")
	var addDirs listFlag
	flag.Var(&addDirs, "add-dir", "another folder the agent may use (repeat for more)")
	systemPrompt := flag.String("system-prompt", "", "replace the agent's system prompt")
	appendPrompt := flag.String("append-system-prompt", "", "add to the agent's system prompt")
	mcpConfig := flag.String("mcp-config", "", `JSON file of extra MCP servers: {"mcpServers": {"name": {"command": …} | {"url": …}}}`)
	noSave := flag.Bool("no-save", false, "don't store the conversation")
	title := flag.String("title", "", "name the new conversation")
	applyAgentFlags := b.Flags(flag.CommandLine)
	demo := flag.String("demo", "", "show a sample screen without starting "+b.Name()+": welcome, complete, context, chat, running, permission, question, ask, plan, rewind, config, picker or queue")
	flag.Parse()

	if err := checkFlags(b, *mode, *effort, *resume, *cont); err != nil {
		fail(err)
	}
	dir, err := workDir(*cwd)
	if err != nil {
		fail(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			fail(err)
		}
		defer f.Close()
		level := slog.LevelInfo
		if *debug {
			level = slog.LevelDebug
		}
		logger = slog.New(slog.NewTextHandler(f, &slog.HandlerOptions{Level: level}))
	}
	cfg := agent.Config{
		Cwd:            dir,
		Model:          *model,
		PermissionMode: agent.PermissionMode(*mode),
		Effort:         agent.Effort(*effort),

		AdditionalDirectories: addDirs,
		SystemPrompt:          *systemPrompt,
		AppendSystemPrompt:    *appendPrompt,
		Ephemeral:             *noSave,
		Title:                 *title,
	}
	if *mcpConfig != "" {
		servers, err := readMCPConfig(*mcpConfig)
		if err != nil {
			fail(err)
		}
		cfg.MCPServers = servers
	}
	b.Prepare(&cfg)
	applyAgentFlags(&cfg)
	if opts, ok := cfg.ProviderOptions.(*claude.SessionOptions); ok && *debug && *logFile != "" {
		// Claude Code's own debug log, next to ours.
		opts.Debug, opts.DebugFile = true, *logFile+".claude"
	}

	ctx := context.Background()
	opts := tern.Options{App: ternAppName(b.Command()), Version: version,
		Features: []string{tern.FeatureEdit, tern.FeatureUndo, tern.FeatureSend}}
	// Our own output writer lets the activity signals share the SDK's
	// terminal; raw mode and signals are then ours to handle.
	var tty *ttyOut
	if isTerminal() {
		tty = &ttyOut{f: os.Stdout}
		opts.Out, opts.MakeRaw = tty, rawTerminal
		if in := newConsoleInput(os.Stdin); in != nil {
			opts.In = in
		}
	}
	s, err := tern.Connect(ctx, opts)
	if errors.Is(err, tern.ErrUnsupported) {
		if *demo != "" {
			fail(errors.New("-demo needs Tern"))
		}
		a := newApp(ctx, b, cfg, logger)
		cfg.Resume = *resume
		if *cont {
			cfg.Resume = newestSession(ctx, a, dir)
		}
		plain(ctx, a, cfg, dir)
		return
	}
	if err != nil {
		fail(err)
	}
	if tty != nil {
		closeOnSignal(func() {
			tty.clear()
			_ = s.Close()
		})
	}
	a := newApp(ctx, b, cfg, logger)
	a.session, a.tty = s, tty
	sf, err := s.Open(tern.SurfaceOptions{Mode: tern.Inline, Title: b.Name() + " \u00b7 " + filepath.Base(dir), Role: "omp.session"})
	if err != nil {
		_ = s.Close()
		fail(err)
	}
	a.surface = sf
	if tty != nil {
		tty.setTitle(b.Name() + " \u00b7 " + filepath.Base(dir))
	}
	_ = sf.Stylesheet("claude", stylesheet)
	go a.renderLoop()

	if *demo != "" {
		a.demo = true
		a.mu.Lock()
		a.loadDemoLocked(*demo)
		a.mu.Unlock()
		a.changed()
		err = s.Run(a.ctx, func(in tern.Input) error {
			switch in := in.(type) {
			case tern.Key:
				return a.key(in)
			case *tern.ErrorEvent:
				logger.Warn("tern error", "msg", in.Msg, "id", in.ID, "sheet", in.Sheet)
			}
			a.changed()
			return nil
		})
		a.quit()
		b.Close()
		if tty != nil {
			tty.clear()
		}
		_ = s.Close()
		return
	}
	go a.contextLoop()
	start := cfg
	start.Resume = *resume
	if *cont && start.Resume == "" {
		start.Resume = newestSession(ctx, a, dir)
	}
	a.start(start)
	if tty != nil {
		go func() {
			for _, d := range []time.Duration{400 * time.Millisecond, 1200 * time.Millisecond, 2500 * time.Millisecond, 4500 * time.Millisecond} {
				select {
				case <-a.ctx.Done():
					return
				case <-time.After(d):
					a.mu.Lock()
					t := a.paneTitleLocked()
					a.mu.Unlock()
					tty.forceSetTitle(t)
				}
			}
		}()
	}

	err = s.Run(a.ctx, func(in tern.Input) error {
		switch in := in.(type) {
		case tern.Key:
			return a.key(in)
		case *tern.Resize, *tern.Theme:
			a.changed()
		case *tern.ErrorEvent:
			// Tern rejected part of a frame or the stylesheet.
			logger.Warn("tern error", "msg", in.Msg, "id", in.ID, "sheet", in.Sheet)
		}
		return nil
	})
	a.mu.Lock()
	id, sess, sent := a.info.ID, a.sess, a.sent
	a.mu.Unlock()
	a.quit()
	b.Close()
	if tty != nil {
		tty.clear()
	}
	_ = s.Close()
	if sess != nil {
		_ = sess.Close()
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
		fail(err)
	}
	if id != "" && sent {
		fmt.Println(resumeHint(id, dir))
	}
}

// checkFlags refuses values the claude CLI would only reject after starting.
func checkFlags(b backend, mode, effort, resume string, cont bool) error {
	modes := b.Provider().Capabilities().PermissionModes
	if mode != "" && !slices.Contains(modes, agent.PermissionMode(mode)) {
		return fmt.Errorf("-mode %q: use one of %s", mode, joinModes(modes))
	}
	efforts := b.Efforts()
	if effort != "" && !slices.Contains(efforts, agent.Effort(effort)) {
		return fmt.Errorf("-effort %q: use one of %v", effort, efforts)
	}
	if resume != "" && cont {
		return errors.New("-resume and -continue exclude each other")
	}
	return nil
}

// listFlag is a flag that may be given more than once.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// splitList reads a comma-separated flag.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// readMCPConfig reads MCP servers in the format Claude Code's .mcp.json
// uses: {"mcpServers": {"name": {"command", "args", "env"} or {"type",
// "url", "headers"}}}.
func readMCPConfig(path string) (map[string]agent.MCPServer, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("-mcp-config %s: %w", path, err)
	}
	out := map[string]agent.MCPServer{}
	for name, s := range file.MCPServers {
		if s.Command == "" && s.URL == "" {
			return nil, fmt.Errorf("-mcp-config %s: server %q has neither command nor url", path, name)
		}
		out[name] = agent.MCPServer{Transport: agent.MCPTransport(s.Type), Command: s.Command, Args: s.Args, Env: s.Env, URL: s.URL, Headers: s.Headers}
	}
	return out, nil
}

// joinModes lists permission modes for help and errors.
func joinModes(modes []agent.PermissionMode) string {
	names := make([]string, len(modes))
	for i, m := range modes {
		names[i] = string(m)
	}
	return strings.Join(names, ", ")
}

// workDir is dir, or the current directory, made absolute and checked.
func workDir(dir string) (string, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(dir); err != nil {
		return "", err
	} else if !st.IsDir() {
		return "", fmt.Errorf("-cwd %s is not a directory", dir)
	}
	return dir, nil
}

// resumeHint is the command that resumes id. Conversations are stored per
// directory, so it names the directory when the shell is elsewhere.
func resumeHint(id, dir string) string {
	if wd, err := os.Getwd(); err == nil && wd == dir {
		return "Resume this conversation with: " + command + " -resume " + id
	}
	return fmt.Sprintf("Resume this conversation with: %s -cwd %q -resume %s", command, dir, id)
}

// newestSession is the most recent stored conversation in dir, or "".
func newestSession(ctx context.Context, a *app, dir string) string {
	lister, ok := a.backend.Provider().(agent.SessionLister)
	if !ok {
		return ""
	}
	sessions, err := lister.ListSessions(ctx, agent.ListSessionsOptions{Cwd: dir, Limit: 1})
	if err != nil || len(sessions) == 0 {
		return ""
	}
	return sessions[0].ID
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, command+":", err)
	os.Exit(1)
}

// plain chats line by line outside Tern: replies stream as text, and tool
// calls that need permission, questions and forms are refused.
func plain(ctx context.Context, a *app, cfg agent.Config, dir string) {
	cfg.Handlers.Permission = func(context.Context, *agent.PermissionRequest) agent.PermissionResponse {
		return agent.PermissionResponse{Decision: agent.DecisionDeny, Message: "Permissions can only be granted inside Tern."}
	}
	cfg.Handlers.UserInput = func(context.Context, *agent.UserInputRequest) agent.UserInputResponse {
		return agent.UserInputResponse{Cancelled: true}
	}
	cfg.Handlers.Elicitation = func(context.Context, *agent.ElicitationRequest) agent.ElicitationResponse {
		return agent.ElicitationResponse{Action: agent.ElicitationDecline}
	}
	// Turns are read through their own streams; the session's is unread.
	cfg.EventBufferLimit = 1
	cfg.Logger = a.logger
	sess, err := a.backend.Provider().Start(ctx, cfg)
	if err != nil {
		fail(err)
	}
	defer sess.Close()
	fmt.Fprintln(os.Stderr, "Not running in Tern: plain mode. Tool calls that need permission are refused.")
	in := bufio.NewScanner(os.Stdin)
	sent := false
	for fmt.Print("> "); in.Scan(); fmt.Print("> ") {
		text := strings.TrimSpace(in.Text())
		if text == "" {
			continue
		}
		turn, err := sess.Send(ctx, agent.Text(text))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			continue
		}
		sent = true
		for ev := range turn.Events() {
			if d, ok := ev.(*agent.TextDelta); ok && d.SubagentID == "" {
				fmt.Print(d.Delta)
			}
		}
		fmt.Println()
	}
	if sent || cfg.Resume != "" {
		fmt.Println(resumeHint(sess.ID(), dir))
	}
}

// stylesheet adds what Tern's chat skin doesn't draw: buttons, the welcome
// starters, request cards and local command cards. Tern scopes it to this
// surface.
const stylesheet = `
[data-role='agent.starters'] { max-width: 640px; margin: 18px auto 14px; justify-content: center; }
[data-role='agent.starters'] [data-role='omp.btn'] { padding: 6px 14px; font: 13px/1.3 var(--sans); }
[data-role='agent.where'] { margin-top: 6px; text-align: center; }

.sf-card[data-role='agent.request'],
.sf-card[data-role='agent.local'] {
	font-family: var(--sans);
}
.sf-card[data-role='agent.request'] :is(.sf-code, .sf-diff, .sf-text.mono) { font-family: var(--mono); }
/* Dock rows of ours sit in the composer's column, like the working line.
   Tern scopes this sheet to the surface's regions and matches only their
   descendants, so rules name roles, never the region. */
.sf-row:is([data-role='omp.working'], [data-role='agent.task']),
.sf-text[data-role='agent.more'] {
	width: calc(100% - 24px);
	max-width: 736px;
	margin: 0 auto !important;
	padding: 0 4px !important;
	box-sizing: border-box;
}
/* Room for the context bar's labels under the working line. */
.sf-row[data-role='omp.working'] { margin-bottom: 10px !important; }
/* Nothing is wider than its column: a task row's parts shrink and clip,
   and long unbroken text breaks inside cards. */
.sf-row[data-role='agent.task'] > * { min-width: 0; }
.sf-row[data-role='agent.task'] > :first-child { overflow: hidden; }
.sf-row[data-role='agent.task'] > :last-child { flex: none; }
:is(.sf-card, .sf-overlay)[data-role^='agent.'] { min-width: 0; overflow-wrap: anywhere; }
/* The background-jobs pill: small, at the right of the column, like the
   todo pill. */
.sf-row[data-role='agent.jobs'] {
	width: max-content;
	max-width: calc(100% - 24px);
	margin: 0 12px 0 auto !important;
	padding: 3px 10px;
	border-radius: 999px;
	background: var(--l2);
	box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--t1) 12%, transparent);
	font: 12.5px/1.3 var(--mono);
	cursor: pointer;
}
/* A long command's "N more lines" toggle, under its clamped script. */
.sf-row[data-role='agent.more-lines'] { padding: 2px 16px 4px; font: 12.5px/1.4 var(--sans); cursor: pointer; }
.sf-row[data-role='agent.more-lines']:hover .sf-text { color: var(--t1); }
/* An agent row's name gives way first, then its task; the badges and
   stats keep their size. */
.sf-agent-row { min-width: 0; }
.sf-agent-row > .sf-agent-name { min-width: 0; flex: 0 1 auto; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sf-agent-row > :is(.sf-agent-g, .sf-badge, .sf-agent-stats) { flex: none; }
.sf-card[data-role='agent.request'] {
	width: calc(100% - 24px);
	max-width: 736px;
	margin: 0 auto 8px;
	border-radius: 14px;
	box-shadow: inset 0 0 0 1px color-mix(in srgb, var(--tc) 35%, transparent), 0 10px 30px -18px rgba(0, 0, 0, 0.35);
	background: color-mix(in srgb, var(--tc) 5%, var(--card));
}
.sf-card[data-role='agent.local'] {
	border-radius: 12px;
}
.sf-card:is([data-role='agent.request'], [data-role='agent.local']) > .sf-card-body {
	padding: 4px 16px 14px;
	gap: 10px;
}
.sf-card:is([data-role='agent.request'], [data-role='agent.local']) > .sf-card-head {
	padding: 12px 16px 2px;
	font: 600 13.5px/1.3 var(--sans);
}


.sf-overlay[data-role='agent.context'] { font-family: var(--sans); }
.sf-overlay[data-role='agent.context'] .sf-ov-body { gap: 12px; padding: 4px 16px 14px; }
[data-role='agent.context.summary'] { font-size: 15px; }
[data-role='agent.context.row'] { min-height: 22px; }
:is([data-role='agent.context.tokens'], [data-role='agent.context.pct']) {
	font-family: var(--mono);
	font-variant-numeric: tabular-nums;
	text-align: right;
}
[data-role='agent.context.tokens'] { min-width: 52px; color: var(--t2); }
[data-role='agent.context.pct'] { min-width: 50px; }
.sf-md ol, .sf-md ul { padding-left: 24px; }
.sf-md .sf-t-path { font-family: var(--mono); font-size: 0.92em; }
/* Clean centered agent welcome without omp animations */
.sf-card[data-role='agent.welcome'] { overflow: visible; border-radius: 0; background: none !important; box-shadow: none !important; margin: auto; }
.sf-card[data-role='agent.welcome'] > .sf-card-body { align-items: center; gap: 0; padding: 28px 16px 12px; }
[data-role='agent.welcome.lockup'] { justify-content: center; align-items: center; gap: 14px !important; height: auto !important; }
[data-role='agent.welcome.wordmark'] { font: 700 32px/1.15 var(--sans); letter-spacing: -0.02em; }
/* Codex-style outer turn worklog ("Worked for …") and nested step group */
[data-role^='agent.turn-work'] {
	margin: 0 0 6px;
}
[data-role^='agent.turn-work']:not(.collapsed) > :is(.sf-section-body, .sf-sec-body) {
	display: flex;
	flex-direction: column;
	gap: 8px;
	padding: 6px 0 4px;
}
[data-role^='agent.turn-work'].collapsed > :is(.sf-section-body, .sf-sec-body) {
	display: none !important;
}
.sf-tool[data-role='agent.step-group'] > .sf-tool-body {
	padding: 4px 0 4px 14px !important;
	margin-left: 6px;
	border-left: 1px solid color-mix(in srgb, var(--t1) 12%, transparent);
	display: flex;
	flex-direction: column;
	gap: 4px;
}
/* Reasoning effort pill (custom role so Tern Mobile never strips omp.composer.effort) */
.sf-row[data-role='agent.composer.effort'] {
	display: inline-flex;
	align-items: center;
	flex: none;
	height: 28px;
	gap: 6px;
	padding: 0 12px 0 10px;
	border-radius: 999px;
	background: none;
	box-shadow: inset 0 0 0 1px var(--l2);
	font: 500 12px/1 var(--sans);
	letter-spacing: -0.003em;
	color: var(--t2);
	white-space: nowrap;
	cursor: pointer;
}
.sf-row[data-role='agent.composer.effort']:hover {
	background: var(--l1);
	box-shadow: inset 0 0 0 1px var(--l3);
	color: var(--t1);
}
.sf-row[data-role='agent.composer.effort']:active {
	background: var(--l2);
	scale: 0.97;
}
.sf-row[data-role='agent.composer.effort'] > .sf-text { white-space: pre; }
.sf-folded .sf-row[data-role='omp.composer.bar'] > [data-role='agent.composer.effort'] {
	display: none;
}
/* Keep inline code chips pure inline so copying text does not insert newlines around every chip */
.sf-md code,
.sf-md .sf-code {
	display: inline !important;
}
/* Unified composer status bar alignment, height, and typography */
.sf-row[data-role='omp.composer.bar'] {
	align-items: center !important;
}
.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.model'],
.sf-row[data-role='omp.composer.bar'] > [data-role='agent.composer.effort'],
.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.extras'],
.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.rate'],
.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.usage'],
.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.send'],
.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.stop'] {
	height: 28px !important;
	min-height: 28px !important;
	margin: 0 !important;
	align-items: center !important;
	box-sizing: border-box !important;
	font: 500 12px/1 var(--sans) !important;
}
.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.extras'] {
	flex: 1 1 auto;
	min-width: 0;
}
.sf-row[data-role='omp.composer.bar'] [data-role='omp.composer.extras'] .sf-seg,
.sf-row[data-role='omp.composer.bar'] [data-role='omp.composer.extras'] > .sf-seg,
.sf-row[data-role='omp.composer.bar'] [data-role='omp.composer.extras'] > button,
.sf-row[data-role='omp.composer.bar'] [data-role='omp.composer.extras'] > div {
	height: 28px !important;
	margin: 0 !important;
	padding-top: 0 !important;
	padding-bottom: 0 !important;
	display: inline-flex;
	align-items: center !important;
	gap: 5px !important;
	font: 500 12px/1 var(--sans) !important;
	line-height: 1 !important;
}
.sf-row[data-role='omp.composer.bar'] [data-role='omp.composer.extras'] .sf-text,
.sf-row[data-role='omp.composer.bar'] [data-role='omp.composer.extras'] .sf-seg > span {
	display: inline-flex;
	align-items: center !important;
	line-height: 1 !important;
	margin: 0 !important;
	padding: 0 !important;
	font: 500 12px/1 var(--sans) !important;
}
.sf-row[data-role='omp.composer.bar'] svg,
.sf-row[data-role='omp.composer.bar'] .sf-ic {
	display: block !important;
	flex: none !important;
	width: 13px !important;
	height: 13px !important;
	margin: 0 !important;
	vertical-align: middle !important;
	transform: none !important;
}
.sf-folded .sf-row[data-role='omp.composer.bar'] > [data-role='agent.composer.effort'],
.sf-dock.sf-folded [data-role='agent.composer.effort'] {
	display: none !important;
}
/* Mobile / narrow viewport: wrap extras onto row 2 without reordering so model stays readable and no duplicate crumb floats above */
@media (max-width: 640px) {
	.sf-row[data-role='omp.composer.bar'] {
		flex-wrap: wrap !important;
		row-gap: 6px !important;
		column-gap: 6px !important;
	}
	.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.model'] {
		flex: 0 1 auto !important;
		max-width: calc(100% - 96px) !important;
	}
	.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.model'] > .sf-text {
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.sf-row[data-role='omp.composer.bar'] > [data-role='agent.composer.effort'] {
		flex: none !important;
	}
	.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.extras'] {
		flex: 1 0 100% !important;
		width: 100% !important;
		overflow-x: auto !important;
		scrollbar-width: none;
	}
	.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.send'],
	.sf-row[data-role='omp.composer.bar'] > [data-role='omp.composer.stop'] {
		margin-left: auto !important;
	}
	.sf-col[data-role^='omp.editor'] > [data-role='omp.composer.crumb'] {
		display: none !important;
	}
}
/* Hide Tern's auto-injected .sf-place inside composer since omp.composer.extras already renders clickable cwd */
.sf-col[data-role^='omp.editor'] .sf-place {
	display: none !important;
}
/* Match user's pi-polish / Claude Code statusline cod-sparkle (U+EC10) icon on reasoning effort chip */
[data-role='agent.composer.effort'] > .sf-icon {
	width: 14px !important;
	height: 14px !important;
	display: inline-block !important;
	flex: none !important;
	background-color: currentColor !important;
	-webkit-mask: url("data:image/svg+xml,%3Csvg%20xmlns='http://www.w3.org/2000/svg'%20viewBox='0%200%2016%2016'%3E%3Cpath%20fill='black'%20d='M4.94%2010.17Q5.26%2010.35%205.62%2010.38Q5.97%2010.42%206.25%2010.2Q6.54%209.98%206.67%209.65L7.05%208.38Q7.24%207.93%207.59%207.58Q7.94%207.23%208.39%207.05L9.66%206.67Q9.97%206.53%2010.2%206.25Q10.42%205.97%2010.42%205.61Q10.42%205.26%2010.2%204.97Q9.98%204.69%209.6%204.56L8.32%204.17Q7.87%203.99%207.52%203.64Q7.17%203.29%207.05%202.84L6.6%201.57Q6.54%201.25%206.25%201.06Q5.97%200.86%205.62%200.86Q5.26%200.86%204.94%201.05Q4.63%201.24%204.56%201.57L4.12%202.9Q3.99%203.35%203.64%203.67Q3.29%203.99%202.84%204.17L1.57%204.56Q1.26%204.69%201.03%204.97Q0.81%205.26%200.84%205.61Q0.87%205.97%201.06%206.25Q1.25%206.53%201.57%206.67L2.84%207.05Q3.29%207.23%203.67%207.55L3.8%207.75Q4.05%208%204.18%208.38L4.56%209.65Q4.69%209.98%204.94%2010.17ZM3.23%205.9%202.21%205.58%203.23%205.26Q3.99%205%204.5%204.46Q5.01%203.92%205.26%203.22L5.59%202.2L5.9%203.22Q6.16%203.99%206.7%204.53Q7.24%205.07%207.94%205.26L9.02%205.58L8%205.97Q7.24%206.15%206.7%206.69Q6.16%207.23%205.97%208L5.64%209.02L5.26%208Q5.13%207.43%204.76%207.05L4.5%206.72Q3.99%206.15%203.23%205.9ZM11.07%2015.01Q11.25%2015.14%2011.57%2015.14Q11.89%2015.14%2012.14%2014.98Q12.4%2014.81%2012.47%2014.5L12.78%2013.61Q12.91%2013.29%2013.1%2013.1Q13.3%2012.91%2013.61%2012.78L14.5%2012.46Q14.82%2012.4%2014.98%2012.17Q15.14%2011.95%2015.17%2011.72Q15.2%2011.5%2015.14%2011.28Q15.08%2011.06%2014.89%2010.9Q14.7%2010.74%2014.5%2010.68L13.61%2010.36Q13.3%2010.3%2013.07%2010.07Q12.85%209.85%2012.78%209.6L12.47%208.63Q12.4%208.32%2012.18%208.19Q11.95%208.07%2011.73%208.03Q11.5%208%2011.29%208.07Q11.07%208.13%2010.91%208.29Q10.75%208.45%2010.68%208.63L10.37%209.53Q10.3%209.85%2010.08%2010.07Q9.85%2010.3%209.6%2010.36L8.64%2010.68Q8.45%2010.74%208.29%2010.9Q8.14%2011.06%208.07%2011.28Q8%2011.5%208.04%2011.72Q8.07%2011.95%208.23%2012.17Q8.39%2012.4%208.64%2012.46L9.6%2012.78Q9.85%2012.91%2010.08%2013.1Q10.3%2013.29%2010.37%2013.61L10.68%2014.5Q10.81%2014.82%2011.07%2015.01ZM9.92%2011.63%209.72%2011.57%209.92%2011.5Q10.49%2011.31%2010.9%2010.9Q11.32%2010.48%2011.5%209.91L11.57%209.72L11.63%209.91Q11.82%2010.48%2012.24%2010.9Q12.65%2011.31%2013.23%2011.5L13.42%2011.57L13.23%2011.63Q12.66%2011.82%2012.25%2012.23Q11.83%2012.65%2011.63%2013.23L11.57%2013.48L11.5%2013.23Q11.32%2012.66%2010.9%2012.24Q10.49%2011.82%209.92%2011.63Z'/%3E%3C/svg%3E") no-repeat center / contain !important;
	mask: url("data:image/svg+xml,%3Csvg%20xmlns='http://www.w3.org/2000/svg'%20viewBox='0%200%2016%2016'%3E%3Cpath%20fill='black'%20d='M4.94%2010.17Q5.26%2010.35%205.62%2010.38Q5.97%2010.42%206.25%2010.2Q6.54%209.98%206.67%209.65L7.05%208.38Q7.24%207.93%207.59%207.58Q7.94%207.23%208.39%207.05L9.66%206.67Q9.97%206.53%2010.2%206.25Q10.42%205.97%2010.42%205.61Q10.42%205.26%2010.2%204.97Q9.98%204.69%209.6%204.56L8.32%204.17Q7.87%203.99%207.52%203.64Q7.17%203.29%207.05%202.84L6.6%201.57Q6.54%201.25%206.25%201.06Q5.97%200.86%205.62%200.86Q5.26%200.86%204.94%201.05Q4.63%201.24%204.56%201.57L4.12%202.9Q3.99%203.35%203.64%203.67Q3.29%203.99%202.84%204.17L1.57%204.56Q1.26%204.69%201.03%204.97Q0.81%205.26%200.84%205.61Q0.87%205.97%201.06%206.25Q1.25%206.53%201.57%206.67L2.84%207.05Q3.29%207.23%203.67%207.55L3.8%207.75Q4.05%208%204.18%208.38L4.56%209.65Q4.69%209.98%204.94%2010.17ZM3.23%205.9%202.21%205.58%203.23%205.26Q3.99%205%204.5%204.46Q5.01%203.92%205.26%203.22L5.59%202.2L5.9%203.22Q6.16%203.99%206.7%204.53Q7.24%205.07%207.94%205.26L9.02%205.58L8%205.97Q7.24%206.15%206.7%206.69Q6.16%207.23%205.97%208L5.64%209.02L5.26%208Q5.13%207.43%204.76%207.05L4.5%206.72Q3.99%206.15%203.23%205.9ZM11.07%2015.01Q11.25%2015.14%2011.57%2015.14Q11.89%2015.14%2012.14%2014.98Q12.4%2014.81%2012.47%2014.5L12.78%2013.61Q12.91%2013.29%2013.1%2013.1Q13.3%2012.91%2013.61%2012.78L14.5%2012.46Q14.82%2012.4%2014.98%2012.17Q15.14%2011.95%2015.17%2011.72Q15.2%2011.5%2015.14%2011.28Q15.08%2011.06%2014.89%2010.9Q14.7%2010.74%2014.5%2010.68L13.61%2010.36Q13.3%2010.3%2013.07%2010.07Q12.85%209.85%2012.78%209.6L12.47%208.63Q12.4%208.32%2012.18%208.19Q11.95%208.07%2011.73%208.03Q11.5%208%2011.29%208.07Q11.07%208.13%2010.91%208.29Q10.75%208.45%2010.68%208.63L10.37%209.53Q10.3%209.85%2010.08%2010.07Q9.85%2010.3%209.6%2010.36L8.64%2010.68Q8.45%2010.74%208.29%2010.9Q8.14%2011.06%208.07%2011.28Q8%2011.5%208.04%2011.72Q8.07%2011.95%208.23%2012.17Q8.39%2012.4%208.64%2012.46L9.6%2012.78Q9.85%2012.91%2010.08%2013.1Q10.3%2013.29%2010.37%2013.61L10.68%2014.5Q10.81%2014.82%2011.07%2015.01ZM9.92%2011.63%209.72%2011.57%209.92%2011.5Q10.49%2011.31%2010.9%2010.9Q11.32%2010.48%2011.5%209.91L11.57%209.72L11.63%209.91Q11.82%2010.48%2012.24%2010.9Q12.65%2011.31%2013.23%2011.5L13.42%2011.57L13.23%2011.63Q12.66%2011.82%2012.25%2012.23Q11.83%2012.65%2011.63%2013.23L11.57%2013.48L11.5%2013.23Q11.32%2012.66%2010.9%2012.24Q10.49%2011.82%209.92%2011.63Z'/%3E%3C/svg%3E") no-repeat center / contain !important;
}
[data-role='agent.composer.effort'] > .sf-icon > * {
	display: none !important;
}
.sf-col:not([data-role]):has(> [data-role^='omp.editor'])::before, .sf-col:not([data-role]):has(> [data-role^='omp.editor'])::after { display: none !important; animation: none !important; }
`

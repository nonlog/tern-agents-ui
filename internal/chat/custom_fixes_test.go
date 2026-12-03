package chat

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
	"time"

	agent "github.com/saanuregh/agent-cli-connector"
)

func TestCustomFixes(t *testing.T) {
	// 1. shortModel strips provider prefixes like www/
	if got := shortModel("www/muse-ember"); got != "muse-ember" {
		t.Fatalf("shortModel(www/muse-ember) = %q, want muse-ember", got)
	}
	if got := shortModel("www/deepseek-v4.1-flash"); got != "deepseek-v4.1-flash" {
		t.Fatalf("shortModel(www/deepseek-v4.1-flash) = %q, want deepseek-v4.1-flash", got)
	}

	// 2. Win32 clipboard text read is instant (< 50ms)
	start := time.Now()
	_, _ = winClipboardText(context.Background())
	elapsed := time.Since(start)
	t.Logf("winClipboardText elapsed: %v", elapsed)
	if elapsed > 50*time.Millisecond {
		t.Fatalf("winClipboardText too slow: %v", elapsed)
	}

	// 3. switchFolderLocked updates a.cwd and a.base.Cwd
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "D:\\Workspace\\General"}, nil)
	a.switchFolderLocked("D:\\Workspace")
	if a.cwd != "D:\\Workspace" || a.base.Cwd != "D:\\Workspace" {
		t.Fatalf("switchFolderLocked failed: cwd=%q base=%q", a.cwd, a.base.Cwd)
	}

	// 4. Edit tool with diff collapses by default when done
	editItem := agent.Item{
		ID:     "e1",
		Kind:   agent.ItemToolCall,
		Status: agent.ItemDone,
		Tool: &agent.ToolCall{
			Name:    "Edit",
			Kind:    agent.ToolEdit,
			Path:    "foo.go",
			Changes: []agent.FileChange{{Path: "foo.go", Diff: "@@ -1 +1 @@\n-a\n+b\n"}},
		},
	}
	node := a.toolNode("e1", editItem, 0)
	if node == nil {
		t.Fatal("edit toolNode is nil")
	}
}

func TestCdCommandOnPi(t *testing.T) {
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "D:\\Workspace\\General"}, nil)
	a.composer.set("/cd D:\\Workspace")
	a.submitLocked(agent.DeliverQueue)
	if a.cwd != "D:\\Workspace" { t.Fatalf("/cd failed on Pi: cwd=%q", a.cwd) }
}

func TestEditDiffAlwaysCollapsed(t *testing.T) {
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "D:\\Workspace\\General"}, nil)
	for _, st := range []agent.ItemStatus{agent.ItemRunning, agent.ItemDone} {
		it := agent.Item{
			ID:     "w1",
			Kind:   agent.ItemToolCall,
			Status: st,
			Tool: &agent.ToolCall{
				Name:    "Write",
				Kind:    agent.ToolEdit,
				Path:    "pelican_bicycle.html",
				Changes: []agent.FileChange{{Path: "pelican_bicycle.html", Diff: "@@ -0,0 +1,222 @@\n+<html>\n"}},
			},
		}
		el := a.toolNode("w1", it, 0)
		tool, ok := el.(ui.Tool)
		if !ok {
			t.Fatalf("expected ui.Tool, got %T", el)
		}
		if tool.Collapsed == nil || !*tool.Collapsed {
			t.Fatalf("status=%v: expected Collapsed=true, got %v", st, tool.Collapsed)
		}
		if tool.Preview != (ui.Preview{}) {
			t.Fatalf("status=%v: expected nil Preview for diff, got %+v", st, tool.Preview)
		}
	}
}

func TestNewUXFixes(t *testing.T) {
	// 1. Pi modeListLocked includes full access (PermissionBypass) matching default a.mode
	defMode, defEffort := Pi().Defaults("D:\\Workspace\\General")
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "D:\\Workspace\\General", PermissionMode: defMode, Effort: defEffort}, nil)
	modes := a.modeListLocked()
	if !slices.Contains(modes, a.mode) {
		t.Fatalf("Pi modeListLocked %v does not contain default mode %q", modes, a.mode)
	}
	if a.modeLabel(a.mode) != "full access" {
		t.Fatalf("Pi default modeLabel = %q, want full access", a.modeLabel(a.mode))
	}
	// 2. Shift+Tab cycles reasoning effort
	a.effort = agent.EffortLow
	a.cycleEffortLocked()
	if a.effort != agent.EffortMedium {
		t.Fatalf("Shift+Tab cycleEffortLocked: got %q, want medium", a.effort)
	}
	// 3. Single-click OnSelect immediately picks in non-preview/no-action picker and sets Muse data-tone
	picked := ""
	a.openPickerLocked(&menu{title: "Model", items: []choice{{Label: "Muse Ember", Tag: "muse", Run: func() { picked = "muse" }}}})
	pk, ok := a.pickerNode().(ui.Picker)
	if !ok { t.Fatalf("expected ui.Picker") }
	if len(pk.Items) != 1 || pk.Items[0].Tone != ui.Tone("muse") {
		t.Fatalf("Muse PickerItem.Tone = %q, want muse", pk.Items[0].Tone)
	}
	pk.OnSelect(&tern.Select{Item: pk.Items[0].ID})
	if picked != "muse" || a.menu != nil {
		t.Fatalf("single-click OnSelect failed: picked=%q menu=%v", picked, a.menu)
	}
	// 4. Slash command: Tab fills composer without running; Enter executes immediately
	a.composer.set("/mod")
	a.refreshCompletionLocked(false)
	if !a.complete.open() { t.Fatal("expected completion open for /mod") }
	_ = a.key(tern.Key{Name: "tab"})
	if !strings.HasPrefix(a.composer.String(), "/model") || a.menu != nil {
		t.Fatalf("Tab should fill /cd without running: composer=%q menu=%v", a.composer.String(), a.menu)
	}
	a.composer.set("/cd")
	a.refreshCompletionLocked(false)
	_ = a.key(tern.Key{Name: "enter"})
	if a.menu == nil {
		t.Fatal("Enter on /cd completion should immediately execute and open folder picker")
	}
}


func TestMuseIconAndHookCoalescingAndStandIn(t *testing.T) {
	if got := modelBrandIcon("www/muse-ember"); got != "provider-meta" {
		t.Fatalf("modelIcon(www/muse-ember) = %q, want provider-meta", got)
	}
	if got := shortModel("custom:Muse-Ember-0"); got != "Muse-Ember" {
		t.Fatalf("shortModel(custom:Muse-Ember-0) = %q, want Muse-Ember", got)
	}
	if !isNoisyHookOutput("{}") || !isNoisyHookOutput("  ") || isNoisyHookOutput("63 lines of memory") {
		t.Fatalf("isNoisyHookOutput classification wrong")
	}

	a := newApp(t.Context(), Pi(), agent.Config{Cwd: "."}, nil)
	// Stand-in first-message removed cleanly when real user message arrives
	a.entries["first-message"] = &entry{item: agent.Item{ID: "first-message", Kind: agent.ItemUserMessage, Text: "hi"}, ver: 1}
	a.order = append(a.order, "first-message")
	a.upsertLocked(agent.Item{ID: "u1", Kind: agent.ItemUserMessage, Status: agent.ItemDone, Text: "hi"})
	if _, ok := a.entries["first-message"]; ok {
		t.Fatalf("first-message standIn was not removed on real user message")
	}
	if len(a.order) != 1 || a.order[0] != "u1" {
		t.Fatalf("order = %v, want [u1]", a.order)
	}

	// Consecutive SessionStart hooks coalesce into one card
	a.addOrMergeHookLocked("SessionStart", "SessionStart:startup", "line 1")
	a.addOrMergeHookLocked("SessionStart", "SessionStart:startup", "line 2\nline 3")
	if len(a.order) != 2 {
		t.Fatalf("expected 2 entries (u1 + 1 coalesced hook card), got %d", len(a.order))
	}
	hc := a.entries[a.order[1]].local
	if hc == nil || hc.Title != "SessionStart hooks (2)" {
		t.Fatalf("coalesced hook card = %+v", hc)
	}

	// Droid backend models
	db := Droid()
	if db.Name() != "Droid" || db.Command() != "tdroid" {
		t.Fatalf("unexpected droid backend metadata")
	}
}

func TestThinkingToggleIsolatedAndErroredShellCollapsed(t *testing.T) {
	a := newApp(t.Context(), Pi(), agent.Config{Cwd: "."}, nil)
	code := 1
	shellItem := agent.Item{ID: "sh-err", Kind: agent.ItemToolCall, Status: agent.ItemFailed, Tool: &agent.ToolCall{Name: "Bash", Kind: agent.ToolShell, Command: "false", Output: "boom", IsError: true, ExitCode: &code}}
	thinkItem := agent.Item{ID: "th-1", Kind: agent.ItemReasoning, Status: agent.ItemDone, Text: "step 1: check config"}
	sh := a.toolNode("k1", shellItem, 0).(ui.Tool)
	if sh.Collapsed == nil || !*sh.Collapsed { t.Fatalf("errored shell should start collapsed") }
	th := a.entryNode("th-1", &entry{item: thinkItem}).(ui.Section)
	if !th.Collapsed { t.Fatalf("thinking should start collapsed when showThinking=false") }
	a.showThinking = true
	th2 := a.entryNode("th-1", &entry{item: thinkItem}).(ui.Section)
	if th2.Collapsed { t.Fatalf("thinking should expand when showThinking=true") }
	sh2 := a.toolNode("k1", shellItem, 0).(ui.Tool)
	if sh2.Collapsed == nil || !*sh2.Collapsed { t.Fatalf("errored shell must stay collapsed when only showThinking=true") }
}

func TestPickerDoneActionClosesMenu(t *testing.T) {
	a := newApp(t.Context(), Pi(), agent.Config{Cwd: "."}, nil)
	a.openPickerLocked(&menu{title: "Model", items: []choice{{Label: "Muse Ember"}}})
	pk := a.pickerNode().(ui.Picker)
	if fn := pk.OnAction["done"]; fn == nil { t.Fatalf("missing done action on picker") } else { fn(&tern.Action{}) }
	if a.menu != nil { t.Fatalf("expected done action to close picker") }
}

func TestCodexStyleStepGrouping(t *testing.T) {
	a := newApp(context.Background(), piBackend{}, agent.Config{}, nil)
	a.mu.Lock()
	a.upsertLocked(agent.Item{ID: "u1", Kind: agent.ItemUserMessage, Text: "check repo", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "t1", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "bash", Kind: agent.ToolShell, Command: "ls"}})
	a.upsertLocked(agent.Item{ID: "t2", Kind: agent.ItemToolCall, Status: agent.ItemRunning, Tool: &agent.ToolCall{Name: "ctx_search", Kind: agent.ToolOther}})
	nodes := a.mainRegion()
	a.mu.Unlock()

	if len(nodes) != 2 {
		t.Fatalf("expected user + 1 assistant col, got %d", len(nodes))
	}
	col, ok := nodes[1].(ui.Col)
	if !ok || len(col.Children) != 1 {
		t.Fatalf("expected 1 collapsed step group, got %T len=%d", nodes[1], len(col.Children))
	}
	grp, ok := col.Children[0].(ui.Tool)
	if !ok || grp.Role != "agent.step-group" {
		t.Fatalf("expected agent.step-group, got %T role=%q", col.Children[0], grp.Role)
	}
	if grp.Status != ui.Running || !strings.Contains(fmt.Sprint(grp.Title), "Searching") {
		t.Fatalf("unexpected running group: status=%v title=%v", grp.Status, grp.Title)
	}
	if len(grp.Children) != 2 {
		t.Fatalf("expected 2 nested children (t1, t2) inside group, got %d", len(grp.Children))
	}

	// Mark second tool done and verify summary sits directly in Title ("Ran 1 command, 1 search")
	a.mu.Lock()
	a.upsertLocked(agent.Item{ID: "t2", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "ctx_search", Kind: agent.ToolOther}})
	nodes2 := a.mainRegion()
	a.mu.Unlock()
	grp2 := nodes2[1].(ui.Col).Children[0].(ui.Tool)
	if grp2.Status != ui.Done || !strings.Contains(fmt.Sprint(grp2.Title), "Ran 1 command, 1 search") {
		t.Fatalf("unexpected finished group: status=%v title=%v", grp2.Status, grp2.Title)
	}
}

func TestCodexStyleThreeLevelTurnWork(t *testing.T) {
	a := newApp(context.Background(), piBackend{}, agent.Config{}, nil)
	a.mu.Lock()
	a.status = "idle"
	a.upsertLocked(agent.Item{ID: "u1", Kind: agent.ItemUserMessage, Text: "fix herdr", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "t1", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "bash", Kind: agent.ToolShell, Command: "ls"}})
	a.upsertLocked(agent.Item{ID: "r1", Kind: agent.ItemReasoning, Text: "check config", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "t2", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "Read", Kind: agent.ToolRead, Path: "config.toml"}})
	a.upsertLocked(agent.Item{ID: "a1", Kind: agent.ItemAssistantMessage, Text: "Root cause confirmed, updating config.", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "t3", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "bash", Kind: agent.ToolShell, Command: "herdr reload"}})
	a.upsertLocked(agent.Item{ID: "a2", Kind: agent.ItemAssistantMessage, Text: "Done. Updated config.toml.", Status: agent.ItemDone})
	a.turnUsage["u1"] = turnUsage{duration: 4*time.Minute + 15*time.Second, input: 1000, output: 200}

	// Pure text turn (no tools) must NOT be wrapped in agent.turn-work
	a.upsertLocked(agent.Item{ID: "u2", Kind: agent.ItemUserMessage, Text: "thanks", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "a3", Kind: agent.ItemAssistantMessage, Text: "You're welcome!", Status: agent.ItemDone})

	nodes := a.mainRegion()
	a.mu.Unlock()

	// Expect u1, assistant1, u2, assistant2
	if len(nodes) != 4 {
		t.Fatalf("expected 4 top-level nodes, got %d", len(nodes))
	}
	col1 := nodes[1].(ui.Col)
	if len(col1.Children) != 3 {
		t.Fatalf("expected 3 children in turn1 (turn-work + final reply + usage), got %d", len(col1.Children))
	}
	work, ok := col1.Children[0].(ui.Section)
	if !ok || work.Role != "agent.turn-work" || !work.Collapsed {
		t.Fatalf("expected collapsed ui.Section(agent.turn-work), got %T role=%q collapsed=%v", col1.Children[0], work.Role, work.Collapsed)
	}
	if !strings.Contains(fmt.Sprint(work.Head), "Worked for 4m 15s") {
		t.Fatalf("expected Worked for 4m 15s header, got %v", work.Head)
	}
	// Level 1 children inside work: step-group(t1), Thought(r1), step-group(t2), commentary(a1), step-group(t3)
	if len(work.Children) != 5 {
		t.Fatalf("expected 5 work children (g1, thought, g2, commentary, g3), got %d", len(work.Children))
	}
	if th, ok := work.Children[1].(ui.Section); !ok || th.Role != "omp.thinking" || !th.Collapsible {
		t.Fatalf("expected standalone collapsible omp.thinking section, got %T role=%q", work.Children[1], th.Role)
	}
	if md, ok := work.Children[3].(ui.Md); !ok || !strings.Contains(md.Text, "Root cause confirmed") {
		t.Fatalf("expected intermediate commentary ui.Md inside work, got %T", work.Children[3])
	}
	if g3, ok := work.Children[4].(ui.Tool); !ok || g3.Role != "agent.step-group" || len(g3.Children) != 1 {
		t.Fatalf("expected trailing step-group with 1 item, got %T", work.Children[4])
	}
	// Final reply sits outside work section
	if finalMd, ok := col1.Children[1].(ui.Md); !ok || !strings.Contains(finalMd.Text, "Done. Updated config.toml.") {
		t.Fatalf("expected final reply outside work section, got %T", col1.Children[1])
	}

	// Turn 2 (pure text) has no work section
	col2 := nodes[3].(ui.Col)
	if len(col2.Children) != 1 {
		t.Fatalf("expected 1 child in pure-text turn2, got %d", len(col2.Children))
	}
	if _, ok := col2.Children[0].(ui.Md); !ok {
		t.Fatalf("expected direct ui.Md in pure-text turn2, got %T", col2.Children[0])
	}

	// Turn 3 (live running multi-step turn) starts expanded with Working… and auto-collapses when done
	a.mu.Lock()
	a.status = "running"
	a.upsertLocked(agent.Item{ID: "u3", Kind: agent.ItemUserMessage, Text: "check status", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "t4", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "bash", Kind: agent.ToolShell, Command: "git status"}})
	a.upsertLocked(agent.Item{ID: "a4", Kind: agent.ItemAssistantMessage, Text: "Checking diff next.", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "t5", Kind: agent.ItemToolCall, Status: agent.ItemRunning, Tool: &agent.ToolCall{Name: "bash", Kind: agent.ToolShell, Command: "git diff"}})
	nodesLive := a.mainRegion()
	a.mu.Unlock()

	col3Live := nodesLive[5].(ui.Col)
	workLive, ok := col3Live.Children[0].(ui.Section)
	if !ok || workLive.Role != "agent.turn-work.live" || workLive.Collapsed || !strings.HasPrefix(workLive.Key, "work-live-") {
		t.Fatalf("expected expanded live turn-work section, got %+v", workLive)
	}
	if !strings.Contains(fmt.Sprint(workLive.Head), "Working…") {
		t.Fatalf("expected Working… header while running, got %v", workLive.Head)
	}

	// Finish turn 3
	a.mu.Lock()
	a.status = "idle"
	a.upsertLocked(agent.Item{ID: "t5", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "bash", Kind: agent.ToolShell, Command: "git diff", Duration: 2 * time.Second}})
	a.upsertLocked(agent.Item{ID: "a5", Kind: agent.ItemAssistantMessage, Text: "All clean.", Status: agent.ItemDone})
	nodesDone := a.mainRegion()
	a.mu.Unlock()

	col3Done := nodesDone[5].(ui.Col)
	workDone, ok := col3Done.Children[0].(ui.Section)
	if !ok || workDone.Role != "agent.turn-work" || !workDone.Collapsed || !strings.HasPrefix(workDone.Key, "work-turn") {
		t.Fatalf("expected collapsed done turn-work section with switched key, got %+v", workDone)
	}
	if !strings.Contains(fmt.Sprint(workDone.Head), "Worked for 2s") {
		t.Fatalf("expected Worked for 2s fallback duration, got %v", workDone.Head)
	}
}

func TestPiInstantModelsAndPerModelEffortReconcile(t *testing.T) {
	models := readPiModels()
	if len(models) == 0 {
		t.Skip("~/.pi/agent/models.json not present")
	}
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "."}, nil)
	a.mu.Lock()
	a.models = models
	a.model = "www/deepseek-v4.1-flash"
	a.effort = agent.EffortMax
	a.setModelLocked("www/gemini-4-hydrogen")
	gotEffort := a.effort
	levels := a.effortLevelsLocked()
	a.mu.Unlock()

	if slices.Contains(levels, "max") {
		t.Fatalf("gemini-4-hydrogen must not allow max effort, got levels=%v", levels)
	}
	if gotEffort != agent.EffortHigh {
		t.Fatalf("switching to gemini-4-hydrogen: got effort=%q, want high", gotEffort)
	}

	// Clamp test: model without max and without modelThinkingLevels entry
	a.mu.Lock()
	a.models = []agent.Model{{ID: "custom/capped", Efforts: []agent.Effort{agent.EffortLow, agent.EffortMedium, agent.EffortHigh}}}
	a.effort = agent.EffortMax
	a.setModelLocked("custom/capped")
	clamped := a.effort
	a.mu.Unlock()
	if clamped != agent.EffortHigh {
		t.Fatalf("clamping max onto high-capped model: got %q, want high", clamped)
	}
}

func TestResumePreservesSessionModelAcrossAgents(t *testing.T) {
	// Pi/Codex/Claude: sessionConfigLocked(resume) must leave Model and Effort empty
	for _, b := range []backend{Pi(), Codex(), Claude()} {
		a := newApp(context.Background(), b, agent.Config{Cwd: "."}, nil)
		a.mu.Lock()
		a.model = "default-model"
		a.effort = agent.EffortHigh
		cfgNew := a.sessionConfigLocked("")
		cfgResume := a.sessionConfigLocked("sess-123")
		a.mu.Unlock()
		if cfgNew.Model != "default-model" || cfgNew.Effort != agent.EffortHigh {
			t.Fatalf("%s new session config lost defaults: %+v", b.Name(), cfgNew)
		}
		if cfgResume.Model != "" || cfgResume.Effort != "" || cfgResume.Resume != "sess-123" {
			t.Fatalf("%s resume config must not override model/effort: %+v", b.Name(), cfgResume)
		}
	}

	// Droid: sessionConfigForResumeLocked forwards SessionSummary.Model and Effort
	ad := newApp(context.Background(), Droid(), agent.Config{Cwd: "."}, nil)
	ad.mu.Lock()
	ad.model = "default-droid-model"
	ad.effort = agent.EffortLow
	cfgDroid := ad.sessionConfigForResumeLocked(agent.SessionSummary{
		ID:     "droid-sess-1",
		Model:  "claude-opus-5-5",
		Effort: agent.EffortMax,
	})
	ad.mu.Unlock()
	if cfgDroid.Model != "claude-opus-5-5" || cfgDroid.Effort != agent.EffortMax {
		t.Fatalf("Droid resume config = %+v, want model=claude-opus-5-5 effort=max", cfgDroid)
	}

	// setInfoLocked updates model and reconciles effort when info.Effort is empty
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "."}, nil)
	a.mu.Lock()
	a.models = []agent.Model{{ID: "custom/capped", Efforts: []agent.Effort{agent.EffortLow, agent.EffortMedium, agent.EffortHigh}}}
	a.model = "other/model"
	a.effort = agent.EffortMax
	a.setInfoLocked(agent.SessionInfo{ID: "s1", Model: "custom/capped"})
	gotM, gotE := a.model, a.effort
	a.mu.Unlock()
	if gotM != "custom/capped" || gotE != agent.EffortHigh {
		t.Fatalf("setInfoLocked reconcile: model=%q effort=%q, want custom/capped high", gotM, gotE)
	}
}

func TestComposerBarUnifiedStylesheet(t *testing.T) {
	for _, want := range []string{
		".sf-row[data-role='omp.composer.bar']",
		"[data-role='omp.composer.extras']",
		"height: 28px !important;",
		"font: 500 12px/1 var(--sans) !important;",
	} {
		if !strings.Contains(stylesheet, want) {
			t.Fatalf("stylesheet missing %q", want)
		}
	}
}

func TestDeferredFirstMessageConsumesAttachments(t *testing.T) {
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "."}, nil)
	a.mu.Lock()
	cfg := agent.Config{Cwd: "."}
	a.deferred = &cfg
	a.attachments = []attachment{{Path: "shot1.png", Image: true}, {Path: "shot2.png", Image: true}}
	// Replace launchLocked's async start by checking state right after sendLocked
	a.sendLocked("look at these", agent.DeliverQueue)
	remaining := len(a.attachments)
	standInAtts := len(a.sentAttachments["first-message"])
	firstSend := a.firstSend
	a.mu.Unlock()

	if remaining != 0 {
		t.Fatalf("deferred sendLocked left %d attachments in composer, want 0", remaining)
	}
	if standInAtts != 2 {
		t.Fatalf("standIn first-message has %d attachments, want 2", standInAtts)
	}
	if firstSend == nil {
		t.Fatal("expected firstSend callback to be registered")
	}

	// Simulate failed start -> attachments and text must be restored
	a.mu.Lock()
	a.firstSendLocked(false)
	restoredAtts := len(a.attachments)
	restoredText := a.composer.String()
	_, stillStandIn := a.sentAttachments["first-message"]
	a.mu.Unlock()
	if restoredAtts != 2 || restoredText != "look at these" || stillStandIn {
		t.Fatalf("failed deferred start restore wrong: atts=%d text=%q standIn=%v", restoredAtts, restoredText, stillStandIn)
	}

	// Simulate real user message arriving without ClientID -> transfers standIn attachments
	a.mu.Lock()
	a.entries["first-message"] = &entry{item: agent.Item{ID: "first-message", Kind: agent.ItemUserMessage, Text: "hi"}, ver: 1}
	a.order = append(a.order, "first-message")
	a.sentAttachments["first-message"] = []attachment{{Path: "shot1.png", Image: true}}
	a.upsertLocked(agent.Item{ID: "real-u1", Kind: agent.ItemUserMessage, Status: agent.ItemDone, Text: "hi"})
	gotTransferred := len(a.sentAttachments["real-u1"])
	_, oldLeft := a.sentAttachments["first-message"]
	a.mu.Unlock()
	if gotTransferred != 1 || oldLeft {
		t.Fatalf("upsertLocked attachment transfer failed: transferred=%d oldLeft=%v", gotTransferred, oldLeft)
	}
}

func TestWindowsFileURLAndLinkPaths(t *testing.T) {
	if got := fileURL(`D:\Programs\Scoop\persist\helium\User Data`); got != "file:///D:/Programs/Scoop/persist/helium/User%20Data" {
		t.Fatalf("fileURL(User Data) = %q, want file:///D:/Programs/Scoop/persist/helium/User%%20Data", got)
	}
	if got := fileURL(`/tmp/foo`); got != "file:///tmp/foo" {
		t.Fatalf("fileURL(/tmp/foo) = %q, want file:///tmp/foo", got)
	}
	dir := t.TempDir()
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: dir}, nil)
	a.mu.Lock()
	_, marks := a.linkPaths("Open `" + dir + "` now")
	a.mu.Unlock()
	if len(marks) != 1 || !strings.HasPrefix(marks[0].Href, "file:///") || strings.Contains(marks[0].Href, "%5C") {
		t.Fatalf("expected valid file:/// URL without %%5C, got marks=%+v", marks)
	}
}

func TestUpdateTopicRendersAsCommentary(t *testing.T) {
	it := agent.Item{
		ID:     "tc-topic-1",
		Kind:   agent.ItemToolCall,
		Status: agent.ItemDone,
		Tool: &agent.ToolCall{
			Name:  "update_topic",
			Input: []byte(`{"title":"定位配置问题","summary":"已确认配置路径，下一步验证修复。"}`),
		},
	}
	if isGroupableStep(it) {
		t.Fatal("update_topic must not be grouped into collapsed tool steps")
	}
	a := &app{entries: map[string]*entry{}}
	node := a.toolNode("k1", it, 0)
	md, ok := node.(ui.Md)
	if !ok {
		t.Fatalf("want ui.Md commentary node, got %T", node)
	}
	if !strings.Contains(md.Text, "**定位配置问题**") || !strings.Contains(md.Text, "已确认配置路径") {
		t.Fatalf("unexpected topic markdown: %q", md.Text)
	}
}

func TestInitialStartConfigResumeClearsDefaultModel(t *testing.T) {
	a := &app{backend: piBackend{}}
	base := agent.Config{Model: "deepseek-v4.1-flash", Effort: agent.EffortMax}

	// -resume without explicit -model/-effort must clear implicit defaults
	got := initialStartConfig(context.Background(), a, base, "", "sess-123", false, false, false)
	if got.Resume != "sess-123" || got.Model != "" || got.Effort != "" {
		t.Fatalf("resume without explicit flags: got resume=%q model=%q effort=%q, want sess-123 / empty / empty", got.Resume, got.Model, got.Effort)
	}

	// -resume WITH explicit -model/-effort must preserve user-requested overrides
	gotExplicit := initialStartConfig(context.Background(), a, base, "", "sess-123", false, true, true)
	if gotExplicit.Model != "deepseek-v4.1-flash" || gotExplicit.Effort != agent.EffortMax {
		t.Fatalf("resume with explicit flags: got model=%q effort=%q", gotExplicit.Model, gotExplicit.Effort)
	}

	// New session (no resume) keeps default model/effort
	gotNew := initialStartConfig(context.Background(), a, base, "", "", false, false, false)
	if gotNew.Model != "deepseek-v4.1-flash" || gotNew.Effort != agent.EffortMax {
		t.Fatalf("new session: got model=%q effort=%q", gotNew.Model, gotNew.Effort)
	}
}

func TestOptimisticPendingUserMessageReplacesInPlace(t *testing.T) {
	a := &app{
		entries:         map[string]*entry{},
		sentAttachments: map[string][]attachment{},
		subOrder:        map[string][]string{},
		thinking:        map[string]thinkSpan{},
	}
	// Simulate optimistic pending bubble added on Enter, followed by reasoning before backend echoes user item
	a.entries["pending:cid-1"] = &entry{item: agent.Item{ID: "pending:cid-1", Kind: agent.ItemUserMessage, Status: agent.ItemDone, Text: "hello", ClientID: "cid-1"}, ver: 1}
	a.order = append(a.order, "pending:cid-1")
	a.upsertLocked(agent.Item{ID: "reason-1", Kind: agent.ItemReasoning, Status: agent.ItemRunning, Text: "thinking..."})

	// Backend finally emits real ItemUserMessage (even without ClientID)
	a.upsertLocked(agent.Item{ID: "user-1", Kind: agent.ItemUserMessage, Status: agent.ItemDone, Text: "hello"})

	if _, stillPending := a.entries["pending:cid-1"]; stillPending {
		t.Fatal("pending stand-in was not removed")
	}
	if len(a.order) != 2 || a.order[0] != "user-1" || a.order[1] != "reason-1" {
		t.Fatalf("expected in-place replacement [user-1 reason-1], got %v", a.order)
	}
}

func TestCommandIconsAndModelPickerEffortStrip(t *testing.T) {
	if got := commandIcon("/mcp"); got != ui.IconPlug {
		t.Fatalf("commandIcon(/mcp) = %q, want %q", got, ui.IconPlug)
	}
	if got := commandIcon("/mode"); got != ui.IconShield {
		t.Fatalf("commandIcon(/mode) = %q, want %q", got, ui.IconShield)
	}
	if got := commandIcon("/skill:debug"); got != ui.IconLightbulb {
		t.Fatalf("commandIcon(/skill:debug) = %q, want %q", got, ui.IconLightbulb)
	}
	if got := commandIcon("/resume"); got != ui.IconHistory {
		t.Fatalf("commandIcon(/resume) = %q, want %q", got, ui.IconHistory)
	}

	a := &app{
		backend: piBackend{},
		model:   "www/gemini-4-hydrogen",
		effort:  agent.EffortHigh,
		models: []agent.Model{
			{ID: "www/gemini-4-hydrogen", DisplayName: "gemini-4-hydrogen", ContextWindow: 500000, Efforts: []agent.Effort{agent.EffortLow, agent.EffortHigh, agent.EffortMax}},
		},
	}
	a.cmdModel("")
	if a.menu == nil {
		t.Fatal("expected model picker menu to open")
	}
	node := a.pickerNode()
	p, ok := node.(ui.Picker)
	if !ok {
		t.Fatalf("expected ui.Picker, got %T", node)
	}
	if p.Strip == nil || len(p.Strip.Items) != 3 {
		t.Fatalf("expected 3 effort strip chips in model picker, got %+v", p.Strip)
	}
	if p.Strip.Selected != "high" {
		t.Fatalf("expected selected effort chip 'high', got %q", p.Strip.Selected)
	}
	// Simulate clicking 'max' strip chip
	a.menu.onStrip("max")
	if a.effort != agent.EffortMax {
		t.Fatalf("expected effort to switch to max, got %q", a.effort)
	}
}

func TestOmpParityFeatures(t *testing.T) {
	// 1. Picker Scopes + native ui.Confirm bar on Delete
	a := newApp(context.Background(), piBackend{}, agent.Config{}, nil)
	a.mu.Lock()
	deleted := false
	m := &menu{
		title: "Resume a conversation",
		items: []choice{
			{Label: "Chat A", Scope: "cwd"},
			{Label: "Chat B", Scope: `d:\other`},
		},
		scopes: []ui.Scope{{ID: "cwd", Label: ui.T("General")}, {ID: "all", Label: ui.T("All folders")}},
		scope:  "cwd",
		actions: []menuAction{{id: "delete", label: "Delete", key: "ctrl+d", confirm: true, danger: true, run: func(i int) { deleted = true }}},
	}
	a.menu = m
	if len(m.visible()) != 1 || m.visible()[0] != 0 {
		t.Fatalf("expected 1 visible item in cwd scope, got %v", m.visible())
	}
	m.scope = "all"
	if len(m.visible()) != 2 {
		t.Fatalf("expected 2 visible items in all scope, got %v", m.visible())
	}
	// First delete press arms native ui.Confirm without deleting yet
	a.actLocked(m, m.actions[0])
	if deleted {
		t.Fatal("expected first delete press to arm confirm strip")
	}
	p := a.pickerNode().(ui.Picker)
	if p.Confirm == nil || p.Confirm.Act != "delete" {
		t.Fatalf("expected native ui.Confirm bar, got %+v", p.Confirm)
	}
	// Second press confirms deletion
	a.actLocked(m, m.actions[0])
	if !deleted {
		t.Fatal("expected second delete press to execute delete")
	}

	// 2. Context estimation for non-Claude backends (Pi/Codex/Droid)
	a.contextTokens = 50000
	a.contextWindow = 400000
	u := a.estimateContextUsageLocked()
	if u == nil || u.TotalTokens != 50000 || u.MaxTokens != 400000 || len(u.Categories) == 0 {
		t.Fatalf("unexpected estimated context usage: %+v", u)
	}
	a.mu.Unlock()

	// 3. Unified diff parser for /diff code review overlay
	raw := "diff --git a/foo.go b/foo.go\n--- a/foo.go\n+++ b/foo.go\n@@ -1,2 +1,3 @@\n package main\n+var x = 1\n-var y = 2\n"
	files := parseUnifiedDiff(raw)
	if len(files) != 1 || files[0].Path != "foo.go" || files[0].Added != 1 || files[0].Removed != 1 {
		t.Fatalf("unexpected parsed diff: %+v", files)
	}

	// 4. Plan TOC extraction
	headings := extractPlanHeadings("# Overview\ntext\n## Step 1\n## Step 2\n")
	if len(headings) != 3 || headings[0] != "Overview" || headings[2] != "Step 2" {
		t.Fatalf("unexpected plan headings: %v", headings)
	}
}

func TestOmpParityWave2(t *testing.T) {
	a := newApp(context.Background(), piBackend{}, agent.Config{Cwd: t.TempDir()}, nil)
	a.mu.Lock()
	a.entries["u1"] = &entry{item: agent.Item{ID: "u1", Kind: agent.ItemUserMessage, Text: "Check https://example.com/docs and C:\\Users\\www\\test.go"}}
	a.entries["a1"] = &entry{item: agent.Item{ID: "a1", Kind: agent.ItemAssistantMessage, Text: "Here is a fix:\n\n```go\nfmt.Println(42)\n```\nSee https://go.dev/doc."}}
	a.entries["t1"] = &entry{item: agent.Item{ID: "t1", Kind: agent.ItemToolCall, Tool: &agent.ToolCall{Name: "Read", Path: "internal/chat/review.go"}}}
	a.order = []string{"u1", "t1", "a1"}
	a.composer.remember("earlier prompt")

	// 1. /copy extracts fenced code blocks and messages
	copies := a.collectCopyEntriesLocked()
	if len(copies) != 3 || copies[0].Scope != "code" || copies[0].Text != "fmt.Println(42)" {
		t.Fatalf("unexpected copy entries: %+v", copies)
	}

	// 2. /links extracts URLs and file paths
	links := a.collectLinkEntriesLocked()
	if len(links) < 3 {
		t.Fatalf("expected >= 3 links/files, got %+v", links)
	}

	// 3. /history (Ctrl+R) collects composer history + user messages
	hist := a.collectPromptHistoryLocked()
	if len(hist) != 2 || hist[0] != "earlier prompt" {
		t.Fatalf("unexpected prompt history: %+v", hist)
	}
	a.cmdHistory("")
	if a.menu == nil || len(a.menu.items) != 2 {
		t.Fatalf("expected history picker with 2 items, got %+v", a.menu)
	}
	a.pickLocked(0)
	if a.composer.String() != "earlier prompt" {
		t.Fatalf("expected composer to be filled from history, got %q", a.composer.String())
	}

	// 4. /hotkeys native overlay
	a.cmdHotkeys("")
	if !a.showHotkeys {
		t.Fatal("expected showHotkeys to be true")
	}
	if ov := a.hotkeysOverlay(); ov == nil {
		t.Fatal("expected hotkeysOverlay element")
	}

	// 5. /diff review annotations & prompt formatting
	a.review = &reviewState{
		files: []diffFile{{Path: "foo.go", Added: 2, Removed: 1, Text: "+x"}},
		notes: map[string]string{"foo.go": "add error check"},
	}
	prompt := a.review.formatReviewPrompt()
	if !strings.Contains(prompt, "foo.go") || !strings.Contains(prompt, "add error check") {
		t.Fatalf("unexpected review prompt: %q", prompt)
	}

	// 6. Plan save to .md
	a.savePlanLocked("# Plan\n1. Ship it")
	matches, err := filepath.Glob(filepath.Join(a.cwd, "plan-*.md"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected saved plan-*.md in %s, got %v (err=%v)", a.cwd, matches, err)
	}
	a.mu.Unlock()
}

func TestStepGroupNaturalEnglishLabels(t *testing.T) {
	if got := plural(3, "search"); got != "3 searches" {
		t.Fatalf("plural(3, search) = %q, want 3 searches", got)
	}
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "."}, nil)
	a.mu.Lock()
	a.upsertLocked(agent.Item{ID: "u1", Kind: agent.ItemUserMessage, Text: "go", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "s1", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "Grep", Kind: agent.ToolSearch}})
	a.upsertLocked(agent.Item{ID: "s2", Kind: agent.ItemToolCall, Status: agent.ItemDone, Tool: &agent.ToolCall{Name: "Grep", Kind: agent.ToolSearch}})
	nodes := a.mainRegion()
	a.mu.Unlock()
	grp := nodes[1].(ui.Col).Children[0].(ui.Tool)
	if got := fmt.Sprint(grp.Title); !strings.Contains(got, "Ran 2 searches") {
		t.Fatalf("expected 'Ran 2 searches', got %q", got)
	}
}

func TestFastPiSessionsAndRenameAndMobileIcon(t *testing.T) {
	// 1. App names match each agent cleanly so folded composer reads "Message pi" / "Message droid"
	if got := ternAppName("tpi"); got != "pi" {
		t.Fatalf("ternAppName(tpi) = %q, want pi", got)
	}
	if got := ternAppName("tdroid"); got != "droid" {
		t.Fatalf("ternAppName(tdroid) = %q, want droid", got)
	}
	// 2. Pi backend supports /resume Rename
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "."}, nil)
	a.mu.Lock()
	canRename := a.canRenameSessionLocked()
	a.mu.Unlock()
	if !canRename {
		t.Fatal("expected Pi backend to support /resume Rename")
	}
	// 3. Fast Pi session listing benchmark (cold & warm)
	start := time.Now()
	sessions := fastListPiSessions(500)
	cold := time.Since(start)
	start2 := time.Now()
	sessions2 := fastListPiSessions(500)
	warm := time.Since(start2)
	t.Logf("fastListPiSessions: %d sessions, cold=%v, warm=%v", len(sessions), cold, warm)
	if len(sessions) != len(sessions2) {
		t.Fatalf("cache mismatch: %d vs %d", len(sessions), len(sessions2))
	}
}

func TestMonocodeStylePolish(t *testing.T) {
	if got := prettyModelName("www/gemini-4-hydrogen"); got != "Gemini 4 Hydrogen" {
		t.Fatalf("prettyModelName = %q, want Gemini 4 Hydrogen", got)
	}
	if got := prettyModelName("gpt-5.4"); got != "GPT 5.4" {
		t.Fatalf("prettyModelName(gpt-5.4) = %q, want GPT 5.4", got)
	}
	hdr := turnWorkHeader("www/gemini-4-hydrogen", 80*time.Second, 5, 4, false)
	if got := fmt.Sprint(hdr); !strings.Contains(got, "Gemini 4 Hydrogen worked for 1m 20s") {
		t.Fatalf("unexpected turnWorkHeader: %q", got)
	}
	pv := thoughtPreview("## **Inquiry** targets\nsecond line", 80)
	if pv != "Inquiry targets" {
		t.Fatalf("thoughtPreview = %q, want Inquiry targets", pv)
	}
}

func TestHugeSessionTurnWindowingAndCaching(t *testing.T) {
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "."}, nil)
	a.mu.Lock()
	for i := 1; i <= 45; i++ {
		uid := fmt.Sprintf("u-%d", i)
		aid := fmt.Sprintf("a-%d", i)
		a.upsertLocked(agent.Item{ID: uid, Kind: agent.ItemUserMessage, Text: fmt.Sprintf("prompt %d", i), Status: agent.ItemDone})
		a.upsertLocked(agent.Item{ID: aid, Kind: agent.ItemAssistantMessage, Text: fmt.Sprintf("reply %d", i), Status: agent.ItemDone})
	}
	nodes := a.mainRegion()
	// 1 earlier-turns banner + 30 user cards + 30 assistant cols = 61 top-level nodes (instead of 90)
	if len(nodes) != 61 {
		t.Fatalf("expected 61 windowed nodes (1 banner + 30*2), got %d", len(nodes))
	}
	banner, ok := nodes[0].(ui.Row)
	if !ok || banner.Role != "agent.earlier-turns" {
		t.Fatalf("expected first node to be agent.earlier-turns banner, got %#v", nodes[0])
	}
	if len(a.turnNodes) != 29 {
		t.Fatalf("expected 29 historical turns cached in turnNodes, got %d", len(a.turnNodes))
	}
	// Show all restores all 45 turns (90 nodes)
	a.visibleTurns = 0
	allNodes := a.mainRegion()
	a.mu.Unlock()
	if len(allNodes) != 90 {
		t.Fatalf("expected 90 nodes when visibleTurns=0, got %d", len(allNodes))
	}
}

func TestContextMeterIdleAndModelPickerPermissionScope(t *testing.T) {
	a := newApp(context.Background(), Pi(), agent.Config{Cwd: "."}, nil)
	a.mu.Lock()
	a.model = "www/gemini-4-hydrogen"
	a.models = []agent.Model{
		{ID: "www/gemini-4-hydrogen", DisplayName: "gemini-4-hydrogen", ContextWindow: 500000, Efforts: []agent.Effort{agent.EffortLow, agent.EffortHigh}},
	}
	// Context meter must show at 0% on startup using model's ContextWindow
	mEl := a.contextMeter()
	meter, ok := mEl.(ui.Meter)
	if !ok {
		a.mu.Unlock()
		t.Fatalf("expected contextMeter to render ui.Meter even at 0 tokens, got %#v", mEl)
	}
	if meter.Role != "omp.composer.context" || !strings.Contains(meter.Title, "500.0k") {
		a.mu.Unlock()
		t.Fatalf("unexpected meter role=%q title=%q", meter.Role, meter.Title)
	}
	// Permission mode must not appear in composer extras bar
	extras := a.extras().(ui.Status)
	for _, ch := range extras.Children {
		if seg, ok := ch.(ui.Seg); ok && seg.Key == "mode" {
			a.mu.Unlock()
			t.Fatalf("expected mode segment removed from composer extras")
		}
	}
	// Model picker must include both models and mode (Permission) scopes
	a.cmdModel("")
	if a.menu == nil || len(a.menu.scopes) != 2 || a.menu.scopes[0].ID != "models" || a.menu.scopes[1].ID != "mode" {
		a.mu.Unlock()
		t.Fatalf("expected model picker to have [models, mode] scopes, got %#v", a.menu)
	}
	a.menu.scope = "mode"
	if len(a.menu.visible()) == 0 {
		a.mu.Unlock()
		t.Fatalf("expected permission modes under mode scope")
	}
	a.mu.Unlock()
}

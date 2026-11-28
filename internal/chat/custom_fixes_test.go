package chat

import (
	"context"
	"fmt"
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
	a.upsertLocked(agent.Item{ID: "r1", Kind: agent.ItemReasoning, Text: "let me search next", Status: agent.ItemDone})
	a.upsertLocked(agent.Item{ID: "t2", Kind: agent.ItemToolCall, Status: agent.ItemRunning, Tool: &agent.ToolCall{Name: "ctx_search", Kind: agent.ToolOther}})
	nodes := a.mainRegion()
	a.mu.Unlock()

	if len(nodes) != 2 {
		t.Fatalf("expected user + 1 assistant col, got %d", len(nodes))
	}
	col, ok := nodes[1].(ui.Col)
	if !ok || len(col.Children) != 1 {
		t.Fatalf("expected 1 collapsed step group even with interleaved Thought, got %T len=%d", nodes[1], len(col.Children))
	}
	grp, ok := col.Children[0].(ui.Tool)
	if !ok || grp.Role != "agent.step-group" {
		t.Fatalf("expected agent.step-group, got %T role=%q", col.Children[0], grp.Role)
	}
	if grp.Status != ui.Running || !strings.Contains(fmt.Sprint(grp.Title), "Searching") {
		t.Fatalf("unexpected running group: status=%v title=%v", grp.Status, grp.Title)
	}
	if len(grp.Children) != 3 {
		t.Fatalf("expected 3 nested children (t1, Thought, t2) inside group, got %d", len(grp.Children))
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

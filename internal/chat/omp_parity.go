package chat

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	agent "github.com/saanuregh/agent-cli-connector"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

type copyEntry struct {
	Label   string
	Detail  string
	Scope   string
	Lang    string
	Text    string
	Preview string
}

type linkEntry struct {
	Label   string
	Detail  string
	Scope   string
	Target  string
	Preview string
}

var (
	urlExtractRe  = regexp.MustCompile(`https?://[^\s<>"'\)\]\}]+`)
	winPathRe     = regexp.MustCompile(`(?i)[a-z]:\\[^\s<>"'|?*\)\]\},;]+`)
	fencedBlockRe = regexp.MustCompile("(?s)```([a-zA-Z0-9_+.-]*)\\r?\\n(.*?)```")
)

func extractCodeBlocks(md string) []struct{ lang, code string } {
	matches := fencedBlockRe.FindAllStringSubmatch(md, -1)
	var out []struct{ lang, code string }
	for _, m := range matches {
		code := strings.TrimRight(m[2], "\r\n")
		if strings.TrimSpace(code) == "" {
			continue
		}
		out = append(out, struct{ lang, code string }{lang: strings.TrimSpace(m[1]), code: code})
	}
	return out
}

func (a *app) collectCopyEntriesLocked() []copyEntry {
	var out []copyEntry
	msgIdx := 0
	for i := len(a.order) - 1; i >= 0; i-- {
		e := a.entries[a.order[i]]
		if e == nil || e.local != nil {
			continue
		}
		text := strings.TrimSpace(e.item.Text)
		if text == "" {
			continue
		}
		switch e.item.Kind {
		case agent.ItemAssistantMessage:
			msgIdx++
			blocks := extractCodeBlocks(text)
			for bi, b := range blocks {
				lang := firstNonEmpty(b.lang, "code")
				lines := strings.Count(b.code, "\n") + 1
				label := fmt.Sprintf("[%s] %s", lang, firstLine(b.code))
				if len(label) > 72 {
					label = label[:72] + "…"
				}
				out = append(out, copyEntry{
					Label:   label,
					Detail:  fmt.Sprintf("Reply #%d · block %d · %d lines", msgIdx, bi+1, lines),
					Scope:   "code",
					Lang:    lang,
					Text:    b.code,
					Preview: fmt.Sprintf("```%s\n%s\n```", b.lang, b.code),
				})
			}
			label := firstLine(text)
			if len(label) > 72 {
				label = label[:72] + "…"
			}
			out = append(out, copyEntry{
				Label:   label,
				Detail:  fmt.Sprintf("Assistant reply #%d · %d chars", msgIdx, len(text)),
				Scope:   "messages",
				Text:    text,
				Preview: text,
			})
		case agent.ItemUserMessage:
			label := firstLine(text)
			if len(label) > 72 {
				label = label[:72] + "…"
			}
			out = append(out, copyEntry{
				Label:   "You: " + label,
				Detail:  fmt.Sprintf("User prompt · %d chars", len(text)),
				Scope:   "messages",
				Text:    text,
				Preview: text,
			})
		}
	}
	return out
}

func (a *app) cmdCopy(string) {
	entries := a.collectCopyEntriesLocked()
	if len(entries) == 0 {
		a.toastLocked("info", "Nothing in the conversation to copy yet")
		return
	}
	var codeCount, msgCount int
	var items []choice
	for _, ce := range entries {
		entry := ce
		icon := "message"
		if entry.Scope == "code" {
			codeCount++
			icon = "file-code"
		} else {
			msgCount++
		}
		items = append(items, choice{
			Label:   entry.Label,
			Detail:  entry.Detail,
			Icon:    icon,
			Scope:   entry.Scope,
			Preview: entry.Preview,
			Run: func() {
				if err := setClipboardText(entry.Text); err != nil {
					a.toastLocked("error", "Copy failed: "+err.Error())
					return
				}
				a.toastLocked("success", fmt.Sprintf("Copied %d chars to clipboard", len(entry.Text)))
			},
		})
	}
	scopes := []ui.Scope{
		{ID: "all", Label: ui.T("All"), Count: ptr(len(entries))},
	}
	if codeCount > 0 {
		scopes = append(scopes, ui.Scope{ID: "code", Label: ui.T("Code blocks"), Count: ptr(codeCount)})
	}
	if msgCount > 0 {
		scopes = append(scopes, ui.Scope{ID: "messages", Label: ui.T("Messages"), Count: ptr(msgCount)})
	}
	a.openPickerLocked(&menu{
		title:   "Copy from conversation",
		noun:    "snippets",
		icon:    "share",
		items:   items,
		preview: true,
		scopes:  scopes,
		scope:   "all",
	})
}

func trimURLTail(u string) string {
	return strings.TrimRight(u, ".,;:!?\"')]}>")
}

func (a *app) collectLinkEntriesLocked() []linkEntry {
	var out []linkEntry
	seen := map[string]bool{}
	add := func(scope, target, detail string) {
		target = strings.TrimSpace(target)
		if target == "" {
			return
		}
		key := strings.ToLower(target)
		if seen[key] {
			return
		}
		seen[key] = true
		label := target
		if scope == "files" {
			label = relPath(target, a.cwd)
		}
		preview := fmt.Sprintf("**%s**\n\n`%s`\n\n_%s_", strings.ToUpper(scope[:len(scope)-1]), target, detail)
		out = append(out, linkEntry{
			Label:   label,
			Detail:  detail,
			Scope:   scope,
			Target:  target,
			Preview: preview,
		})
	}

	for i := len(a.order) - 1; i >= 0; i-- {
		e := a.entries[a.order[i]]
		if e == nil || e.local != nil {
			continue
		}
		if e.item.Tool != nil {
			tc := e.item.Tool
			if tc.Path != "" {
				add("files", tc.Path, "Tool: "+tc.Name)
			}
			for _, ch := range tc.Changes {
				if ch.Path != "" {
					add("files", ch.Path, "Modified by "+tc.Name)
				}
				if ch.MovePath != "" {
					add("files", ch.MovePath, "Moved by "+tc.Name)
				}
			}
			for _, u := range urlExtractRe.FindAllString(tc.Output, -1) {
				add("urls", trimURLTail(u), "From "+tc.Name+" output")
			}
		}
		if e.item.Text != "" {
			src := "Assistant message"
			if e.item.Kind == agent.ItemUserMessage {
				src = "User message"
			}
			for _, u := range urlExtractRe.FindAllString(e.item.Text, -1) {
				add("urls", trimURLTail(u), src)
			}
			for _, p := range winPathRe.FindAllString(e.item.Text, -1) {
				add("files", strings.TrimRight(p, ".,;:!?\"')]}>"), src)
			}
		}
	}
	return out
}

func (a *app) cmdLinks(string) {
	entries := a.collectLinkEntriesLocked()
	if len(entries) == 0 {
		a.toastLocked("info", "No URLs or file paths found in this conversation")
		return
	}
	var urlCount, fileCount int
	var items []choice
	for _, le := range entries {
		entry := le
		icon := "file"
		if entry.Scope == "urls" {
			urlCount++
			icon = "share"
		} else {
			fileCount++
		}
		items = append(items, choice{
			Label:   entry.Label,
			Detail:  entry.Detail,
			Icon:    icon,
			Scope:   entry.Scope,
			Preview: entry.Preview,
			Mono:    true,
			Run: func() {
				if err := setClipboardText(entry.Target); err != nil {
					a.toastLocked("error", "Copy failed: "+err.Error())
					return
				}
				a.toastLocked("success", "Copied: "+entry.Label)
			},
		})
	}
	scopes := []ui.Scope{{ID: "all", Label: ui.T("All"), Count: ptr(len(entries))}}
	if urlCount > 0 {
		scopes = append(scopes, ui.Scope{ID: "urls", Label: ui.T("URLs"), Count: ptr(urlCount)})
	}
	if fileCount > 0 {
		scopes = append(scopes, ui.Scope{ID: "files", Label: ui.T("Files"), Count: ptr(fileCount)})
	}
	a.openPickerLocked(&menu{
		title:   "Links & Files",
		noun:    "links",
		icon:    "folder",
		items:   items,
		preview: true,
		scopes:  scopes,
		scope:   "all",
		actions: []menuAction{
			{
				id:    "open",
				label: "Open",
				key:   "ctrl+o",
				run: func(i int) {
					if i < 0 || i >= len(entries) {
						return
					}
					target := entries[i].Target
					if err := openExternalTarget(target); err != nil {
						a.toastLocked("error", "Open failed: "+err.Error())
						return
					}
					a.menu = nil
					a.toastLocked("info", "Opened "+entries[i].Label)
				},
			},
		},
	})
}

func (a *app) collectPromptHistoryLocked() []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for i := len(a.composer.history) - 1; i >= 0; i-- {
		add(a.composer.history[i])
	}
	for i := len(a.order) - 1; i >= 0; i-- {
		e := a.entries[a.order[i]]
		if e != nil && e.local == nil && e.item.Kind == agent.ItemUserMessage {
			add(e.item.Text)
		}
	}
	return out
}

func (a *app) cmdHistory(string) {
	hist := a.collectPromptHistoryLocked()
	if len(hist) == 0 {
		a.toastLocked("info", "No prompt history yet")
		return
	}
	var items []choice
	for i, h := range hist {
		prompt := h
		label := firstLine(prompt)
		if len(label) > 76 {
			label = label[:76] + "…"
		}
		detail := fmt.Sprintf("#%d · %d chars", i+1, len(prompt))
		if lines := strings.Count(prompt, "\n") + 1; lines > 1 {
			detail = fmt.Sprintf("#%d · %d lines", i+1, lines)
		}
		items = append(items, choice{
			Label:   label,
			Detail:  detail,
			Icon:    "history",
			Preview: prompt,
			Run: func() {
				a.composer.set(prompt)
				a.refreshCompletionLocked(false)
			},
		})
	}
	a.openPickerLocked(&menu{
		title:   "Prompt History (Ctrl+R)",
		noun:    "prompts",
		icon:    "history",
		items:   items,
		preview: true,
	})
}

func (a *app) cmdHotkeys(string) {
	a.showHotkeys = !a.showHotkeys
	a.changed()
}

func (a *app) hotkeysOverlay() tern.Element {
	if !a.showHotkeys {
		return nil
	}
	composerKeys := ui.Card{
		Common: ui.Common{Key: "composer"},
		Head:   ui.Spans(ui.Span{T: "Composer & Editing", S: "strong"}),
		Children: ui.Nodes(ui.KV{Common: ui.Common{Key: "kv"}, Items: []ui.Pair{
			{K: ui.T("Enter"), V: ui.T("Send (or steer while running)")},
			{K: ui.T("Ctrl+Enter"), V: ui.T("Queue message behind current turn")},
			{K: ui.T("Shift+Enter / Ctrl+J"), V: ui.T("Insert newline")},
			{K: ui.T("Ctrl+R"), V: ui.T("Fuzzy search prompt history")},
			{K: ui.T("Tab"), V: ui.T("Complete /commands and @files")},
			{K: ui.T("Ctrl+V"), V: ui.T("Paste text or attach clipboard image")},
			{K: ui.T("Ctrl+Z / Ctrl+Y"), V: ui.T("Undo / Redo")},
		}}),
	}
	navKeys := ui.Card{
		Common: ui.Common{Key: "nav"},
		Head:   ui.Spans(ui.Span{T: "Session & Overlays", S: "strong"}),
		Children: ui.Nodes(ui.KV{Common: ui.Common{Key: "kv"}, Items: []ui.Pair{
			{K: ui.T("Shift+Tab"), V: ui.T("Cycle reasoning effort")},
			{K: ui.T("Ctrl+O"), V: ui.T("Expand / collapse all tool calls")},
			{K: ui.T("Ctrl+T"), V: ui.T("Toggle full todo list")},
			{K: ui.T("Esc / Esc Esc"), V: ui.T("Interrupt turn / Rewind conversation")},
			{K: ui.T("Ctrl+C (x2)"), V: ui.T("Clear input, interrupt, or quit")},
		}}),
	}
	cmdKeys := ui.Card{
		Common: ui.Common{Key: "cmds"},
		Head:   ui.Spans(ui.Span{T: "Quick Slash Commands", S: "strong"}),
		Children: ui.Nodes(ui.KV{Common: ui.Common{Key: "kv"}, Items: []ui.Pair{
			{K: ui.T("/diff"), V: ui.T("Split code review with comments & send-back")},
			{K: ui.T("/copy"), V: ui.T("Pick & copy replies or code blocks")},
			{K: ui.T("/links"), V: ui.T("Browse, copy, or open session URLs & files")},
			{K: ui.T("/history"), V: ui.T("Fuzzy search past prompts (Ctrl+R)")},
			{K: ui.T("/resume"), V: ui.T("All-folder session picker with delete")},
			{K: ui.T("/context"), V: ui.T("Live context window breakdown")},
			{K: ui.T("/config"), V: ui.T("Settings sheet")},
		}}),
	}
	return ui.Overlay{
		Common: ui.Common{
			Key:  "hotkeys",
			Role: "omp.overlay.hotkeys",
			OnAction: map[string]func(*tern.Action){
				"close":   func(*tern.Action) { a.locked(func() { a.showHotkeys = false }) },
				"dismiss": func(*tern.Action) { a.locked(func() { a.showHotkeys = false }) },
			},
		},
		Anchor: ui.AnchorCenter,
		Size:   ui.SizeLG,
		Modal:  true,
		Head:   ui.Spans(ui.Span{T: "Keyboard Shortcuts & Commands", S: "strong"}, ui.Span{T: "  " + a.backend.Name(), S: "muted"}),
		Children: ui.Nodes(
			ui.Row{Common: ui.Common{Key: "cols"}, Gap: ui.GapMD, Children: ui.Nodes(
				ui.Col{Common: ui.Common{Key: "left", Grow: 1}, Gap: ui.GapMD, Children: ui.Nodes(composerKeys, navKeys)},
				ui.Col{Common: ui.Common{Key: "right", Grow: 1}, Gap: ui.GapMD, Children: ui.Nodes(cmdKeys)},
			)},
			hintsRow("hints", hint{"esc", "close"}),
		),
	}
}

func (a *app) savePlanLocked(plan string) {
	plan = strings.TrimSpace(plan)
	if plan == "" {
		a.toastLocked("info", "No plan content to save")
		return
	}
	dir := a.cwd
	if dir == "" {
		dir = os.TempDir()
	}
	name := fmt.Sprintf("plan-%s.md", time.Now().Format("20060102-150405"))
	full := filepath.Join(dir, name)
	if err := os.WriteFile(full, []byte(plan+"\n"), 0o644); err != nil {
		a.toastLocked("error", "Save plan failed: "+err.Error())
		return
	}
	a.toastLocked("success", "Saved plan to "+name)
}

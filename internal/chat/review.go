package chat

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	agent "github.com/saanuregh/agent-cli-connector"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

type diffFile struct {
	Path    string
	Added   int
	Removed int
	Text    string
}

type reviewState struct {
	files   []diffFile
	sel     int
	source  string
	notes   map[string]string // file path -> review annotation
	editing bool              // typing a review comment for the selected file
	draft   string            // comment text currently being edited
}

func parseUnifiedDiff(raw string) []diffFile {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	var files []diffFile
	var cur *diffFile
	var buf strings.Builder
	flush := func() {
		if cur != nil {
			cur.Text = strings.TrimRight(buf.String(), "\n")
			files = append(files, *cur)
			cur = nil
			buf.Reset()
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			path := ""
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				path = strings.TrimPrefix(parts[3], "b/")
			}
			cur = &diffFile{Path: firstNonEmpty(path, "patch")}
			buf.WriteString(line)
			buf.WriteByte('\n')
			continue
		}
		if cur == nil {
			if strings.HasPrefix(line, "+++ ") {
				p := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, "+++ ")), "b/")
				cur = &diffFile{Path: firstNonEmpty(p, "changes")}
			} else if strings.TrimSpace(line) == "" {
				continue
			} else {
				cur = &diffFile{Path: "changes"}
			}
		}
		if strings.HasPrefix(line, "+++ ") {
			p := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, "+++ ")), "b/")
			if p != "" && p != "/dev/null" {
				cur.Path = p
			}
		} else if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			cur.Added++
		} else if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			cur.Removed++
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	flush()
	return files
}

func (a *app) openDiffReviewLocked() {
	cwd, turnDiff, gen := a.cwd, a.turnDiff, a.gen
	var prevNotes map[string]string
	if a.review != nil && len(a.review.notes) > 0 {
		prevNotes = a.review.notes
	}
	a.async("Diff", func(ctx context.Context) error {
		var raw, source string
		if cwd != "" {
			gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			cmd := exec.CommandContext(gctx, "git", "diff", "HEAD")
			cmd.Dir = cwd
			out, err := cmd.Output()
			cancel()
			if err == nil && strings.TrimSpace(string(out)) != "" {
				raw, source = string(out), "git diff HEAD"
			}
		}
		if raw == "" && strings.TrimSpace(turnDiff) != "" {
			raw, source = turnDiff, "turn diff"
		}
		files := parseUnifiedDiff(raw)
		a.mu.Lock()
		defer a.mu.Unlock()
		if gen != a.gen {
			return nil
		}
		if len(files) == 0 {
			a.toastLocked("info", "No git or turn changes to review")
			return nil
		}
		notes := prevNotes
		if notes == nil {
			notes = map[string]string{}
		}
		a.review = &reviewState{files: files, source: source, notes: notes}
		return nil
	})
}

func (r *reviewState) formatReviewPrompt() string {
	if r == nil || len(r.notes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Please address the following code review comments:\n\n")
	seen := map[string]bool{}
	for _, f := range r.files {
		if note := strings.TrimSpace(r.notes[f.Path]); note != "" {
			fmt.Fprintf(&b, "- `%s`: %s\n", f.Path, note)
			seen[f.Path] = true
		}
	}
	for path, note := range r.notes {
		if !seen[path] && strings.TrimSpace(note) != "" {
			fmt.Fprintf(&b, "- `%s`: %s\n", path, strings.TrimSpace(note))
		}
	}
	return strings.TrimSpace(b.String())
}

func (a *app) sendReviewNotesLocked() {
	r := a.review
	if r == nil || len(r.notes) == 0 {
		a.toastLocked("info", "Add a comment (c) before sending review feedback")
		return
	}
	prompt := r.formatReviewPrompt()
	count := len(r.notes)
	a.review = nil
	a.composer.remember(prompt)
	a.sendLocked(prompt, agent.DeliverQueue)
	a.toastLocked("success", fmt.Sprintf("Sent %s to %s", plural(count, "review comment"), a.backend.Name()))
}

func (a *app) reviewKey(k tern.Key) bool {
	r := a.review
	if r == nil {
		return false
	}
	if r.notes == nil {
		r.notes = map[string]string{}
	}
	if r.editing {
		curPath := r.files[max(0, min(r.sel, len(r.files)-1))].Path
		switch {
		case k.Is("escape"):
			r.editing = false
			r.draft = ""
		case k.Is("enter"):
			note := strings.TrimSpace(r.draft)
			if note == "" {
				delete(r.notes, curPath)
				a.toastLocked("info", "Removed comment on "+filepath.Base(curPath))
			} else {
				r.notes[curPath] = note
				a.toastLocked("success", "Saved comment on "+filepath.Base(curPath))
			}
			r.editing = false
			r.draft = ""
		case k.Is("backspace"):
			if rs := []rune(r.draft); len(rs) > 0 {
				r.draft = string(rs[:len(rs)-1])
			}
		case k.Name == "v" && (k.Ctrl || k.Meta || k.Alt):
			a.pasteClipboardText(func() bool { return a.review == r && r.editing }, func(text string) {
				r.draft += strings.ReplaceAll(text, "\n", " ")
			})
		case k.Name == "paste" || (k.Text != "" && !k.Ctrl && !k.Meta):
			r.draft += strings.ReplaceAll(k.Text, "\n", " ")
		default:
			return false
		}
		return true
	}
	switch {
	case k.Is("escape"), k.Is("q"):
		a.review = nil
	case k.Is("up"), k.Is("k"), k.Is("ctrl+p"):
		r.sel = max(r.sel-1, 0)
	case k.Is("down"), k.Is("j"), k.Is("ctrl+n"):
		r.sel = min(r.sel+1, max(len(r.files)-1, 0))
	case k.Is("c"):
		curPath := r.files[max(0, min(r.sel, len(r.files)-1))].Path
		r.editing = true
		r.draft = r.notes[curPath]
	case k.Is("s"):
		a.sendReviewNotesLocked()
	case k.Is("r"):
		a.openDiffReviewLocked()
	default:
		return false
	}
	return true
}

func (a *app) reviewOverlay() tern.Element {
	r := a.review
	if r == nil || len(r.files) == 0 {
		return nil
	}
	r.sel = max(0, min(r.sel, len(r.files)-1))
	var totalAdd, totalDel int
	var listItems []tern.Element
	for i, f := range r.files {
		totalAdd += f.Added
		totalDel += f.Removed
		stat := fmt.Sprintf("+%d -%d", f.Added, f.Removed)
		if strings.TrimSpace(r.notes[f.Path]) != "" {
			stat += " · note"
		}
		listItems = append(listItems, ui.Item{
			Common: ui.Common{Key: fmt.Sprint("f", i)},
			Icon:   ui.IconFileCode,
			Label:  ui.T(filepath.Base(f.Path)),
			Detail: ui.T(filepath.Dir(f.Path)),
			Value:  ui.T(stat),
		})
	}
	pickFile := func(item string) {
		a.locked(func() {
			if a.review == nil || a.review.editing {
				return
			}
			if n, err := strconv.Atoi(strings.TrimPrefix(item[strings.LastIndexByte(item, '.')+1:], "f")); err == nil && n >= 0 && n < len(a.review.files) {
				a.review.sel = n
			}
		})
	}
	cur := r.files[r.sel]
	headSpans := []ui.Span{
		{T: "Code Review", S: "strong"},
		{T: fmt.Sprintf("  %s · %s · ", plural(len(r.files), "file"), r.source), S: "muted"},
		{T: fmt.Sprintf("+%d", totalAdd), S: "ok"},
		{T: " ", S: "muted"},
		{T: fmt.Sprintf("-%d", totalDel), S: "error"},
	}
	if len(r.notes) > 0 {
		headSpans = append(headSpans, ui.Span{T: fmt.Sprintf(" · %s", plural(len(r.notes), "comment")), S: "accent"})
	}
	head := ui.Spans(headSpans...)
	rail := ui.Col{
		Common: ui.Common{Key: "rail", Role: "omp.review.rail", Min: &ui.Bounds{W: ui.Ch(24)}, Max: &ui.Bounds{W: ui.Ch(32)}},
		Children: ui.Nodes(ui.List{
			CommonWithoutMax: ui.CommonWithoutMax{
				Key:        "files",
				Role:       "omp.review.files",
				OnSelect:   func(e *tern.Select) { pickFile(e.Item) },
				OnActivate: func(e *tern.Activate) { pickFile(e.Item) },
			},
			Selected: fmt.Sprintf("layer.review.split.rail.files.f%d", r.sel),
			Children: listItems,
		}),
	}
	var paneKids []tern.Element
	paneKids = append(paneKids, ui.Text{Common: ui.Common{Key: "path", Role: "omp.review.head"}, Spans: []ui.Span{{T: cur.Path, S: "mono strong"}}})
	if r.editing {
		paneKids = append(paneKids, ui.Card{
			Common: ui.Common{Key: "comment-edit", Tone: ui.ToneAccent},
			Head:   ui.Spans(ui.Span{T: "Review comment for " + filepath.Base(cur.Path), S: "strong"}, ui.Span{T: "  Enter saves · Esc cancels", S: "muted"}),
			Children: ui.Nodes(ui.Text{
				Common: ui.Common{Key: "draft"},
				Spans:  []ui.Span{{T: r.draft + "▏"}},
			}),
		})
	} else if note := strings.TrimSpace(r.notes[cur.Path]); note != "" {
		paneKids = append(paneKids, ui.Card{
			Common: ui.Common{Key: "comment-view", Tone: ui.ToneInfo},
			Head:   ui.Spans(ui.Span{T: "Comment", S: "strong"}, ui.Span{T: "  press c to edit", S: "muted"}),
			Children: ui.Nodes(ui.Text{Common: ui.Common{Key: "note"}, Text: note}),
		})
	}
	paneKids = append(paneKids, ui.Diff{Common: ui.Common{Key: "diff", Role: "omp.review.diff"}, Text: cur.Text, Path: cur.Path, Mode: ui.DiffAuto})
	pane := ui.Col{
		Common:   ui.Common{Key: "pane", Role: "omp.review.pane", Grow: 1},
		Gap:      ui.GapSM,
		Children: paneKids,
	}
	var toolBtns []tern.Element
	toolBtns = append(toolBtns, shortcutButton("comment", "Comment", "c", "", func() {
		a.locked(func() {
			if a.review != nil && len(a.review.files) > 0 {
				p := a.review.files[max(0, min(a.review.sel, len(a.review.files)-1))].Path
				a.review.editing = true
				a.review.draft = a.review.notes[p]
			}
		})
	}))
	if len(r.notes) > 0 {
		toolBtns = append(toolBtns, shortcutButton("send", fmt.Sprintf("Send %d", len(r.notes)), "s", "primary", func() {
			a.locked(func() { a.sendReviewNotesLocked() })
		}))
	}
	return ui.Overlay{
		Common: ui.Common{Key: "review", Role: "omp.overlay.codeReview"},
		Anchor: ui.AnchorCenter,
		Size:   ui.SizeLG,
		Modal:  true,
		Head:   head,
		Children: ui.Nodes(
			ui.Row{Common: ui.Common{Key: "tools", Role: "omp.review.tools"}, Justify: ui.JustifyEnd, Gap: ui.GapSM, Children: toolBtns},
			ui.Row{Common: ui.Common{Key: "split", Role: "omp.review.split", Grow: 1}, Gap: ui.GapMD, Children: ui.Nodes(rail, pane)},
			hintsRow("hints", hint{"up down", "files"}, hint{"c", "comment"}, hint{"s", "send"}, hint{"r", "refresh"}, hint{"esc", "close"}),
		),
	}
}

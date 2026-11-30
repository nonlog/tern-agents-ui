package chat

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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
	files  []diffFile
	sel    int
	source string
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
		a.review = &reviewState{files: files, source: source}
		return nil
	})
}

func (a *app) reviewKey(k tern.Key) bool {
	r := a.review
	if r == nil {
		return false
	}
	switch {
	case k.Is("escape"), k.Is("q"):
		a.review = nil
	case k.Is("up"), k.Is("k"), k.Is("ctrl+p"):
		r.sel = max(r.sel-1, 0)
	case k.Is("down"), k.Is("j"), k.Is("ctrl+n"):
		r.sel = min(r.sel+1, max(len(r.files)-1, 0))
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
			if a.review == nil {
				return
			}
			if n, err := strconv.Atoi(strings.TrimPrefix(item[strings.LastIndexByte(item, '.')+1:], "f")); err == nil && n >= 0 && n < len(a.review.files) {
				a.review.sel = n
			}
		})
	}
	cur := r.files[r.sel]
	head := ui.Spans(
		ui.Span{T: "Code Review", S: "strong"},
		ui.Span{T: fmt.Sprintf("  %s · %s · ", plural(len(r.files), "file"), r.source), S: "muted"},
		ui.Span{T: fmt.Sprintf("+%d", totalAdd), S: "ok"},
		ui.Span{T: " ", S: "muted"},
		ui.Span{T: fmt.Sprintf("-%d", totalDel), S: "error"},
	)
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
	pane := ui.Col{
		Common: ui.Common{Key: "pane", Role: "omp.review.pane", Grow: 1},
		Gap:    ui.GapSM,
		Children: ui.Nodes(
			ui.Text{Common: ui.Common{Key: "path", Role: "omp.review.head"}, Spans: []ui.Span{{T: cur.Path, S: "mono strong"}}},
			ui.Diff{Common: ui.Common{Key: "diff", Role: "omp.review.diff"}, Text: cur.Text, Path: cur.Path, Mode: ui.DiffAuto},
		),
	}
	return ui.Overlay{
		Common: ui.Common{Key: "review", Role: "omp.overlay.codeReview"},
		Anchor: ui.AnchorCenter,
		Size:   ui.SizeLG,
		Modal:  true,
		Head:   head,
		Children: ui.Nodes(
			ui.Row{Common: ui.Common{Key: "split", Role: "omp.review.split", Grow: 1}, Gap: ui.GapMD, Children: ui.Nodes(rail, pane)},
			hintsRow("hints", hint{"up down", "files"}, hint{"r", "refresh"}, hint{"esc", "close"}),
		),
	}
}

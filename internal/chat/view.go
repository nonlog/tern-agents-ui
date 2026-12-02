package chat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	agent "github.com/saanuregh/agent-cli-connector"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

// view builds the whole surface from the state. Caller holds mu.
func (a *app) view() tern.View {
	return tern.View{Main: a.mainRegion(), Dock: a.dockRegion(), Layer: a.layerRegion()}
}

// mainRegion lays the transcript out the way Tern's chat skin expects:
// each user message a card, and everything the agent does until the next one
// grouped into one assistant turn, closed by its error and usage footer.
// Multi-step turns fold all intermediate commentary, thoughts, and tool groups
// into a Codex-style outer "Worked for …" section above the final reply.
const defaultVisibleTurns = 30

func (a *app) turnCacheSig(userID string, turnIDs []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%v|%v|%v|", userID, a.model, a.expandAll, a.showThinking, a.unfoldFinishedWork)
	for _, id := range turnIDs {
		if e := a.entries[id]; e != nil {
			fmt.Fprintf(&b, "%s:%d:%s,", id, e.ver, e.item.Status)
		}
	}
	if userID != "" {
		tid := a.turnOf(userID)
		if f, ok := a.turnFails[tid]; ok {
			fmt.Fprintf(&b, "|fail:%s:%s:%v", f.code, f.message, f.aborted)
		}
		if u, ok := a.turnUsage[tid]; ok {
			fmt.Fprintf(&b, "|use:%d:%d:%d:%s", u.duration, u.input, u.output, u.stopped)
		}
	}
	return b.String()
}

func (a *app) earlierTurnsBanner(hiddenTurns int) tern.Element {
	step := defaultVisibleTurns
	if step > hiddenTurns {
		step = hiddenTurns
	}
	loadMoreLabel := fmt.Sprintf("↑ Load %d earlier (%s hidden)", step, plural(hiddenTurns, "older turn"))
	return ui.Row{
		Common: ui.Common{Key: "earlier-turns", Role: "agent.earlier-turns"},
		Gap:    ui.GapXS,
		Align:  ui.AlignCenter,
		Children: ui.Nodes(
			button("earlier-more", loadMoreLabel, "", func() {
				a.locked(func() {
					if a.visibleTurns > 0 {
						a.visibleTurns += defaultVisibleTurns
					}
				})
			}),
			button("earlier-all", "Show all", "", func() {
				a.locked(func() { a.visibleTurns = 0 })
			}),
		),
	}
}

func (a *app) mainRegion() tern.Nodes {
	var nodes tern.Nodes
	startIdx := 0
	if a.rewind == nil && a.visibleTurns > 0 {
		var turnStarts []int
		for i, id := range a.order {
			e := a.entries[id]
			if e != nil && e.local == nil && e.item.Kind == agent.ItemUserMessage && !a.queued[id] {
				turnStarts = append(turnStarts, i)
			}
		}
		if len(turnStarts) > a.visibleTurns {
			hidden := len(turnStarts) - a.visibleTurns
			startIdx = turnStarts[hidden]
			nodes = append(nodes, a.earlierTurnsBanner(hidden))
		}
	}

	var turnIDs []string     // non-local entry ids in the current assistant turn
	var mark ui.Mark         // while rewinding: pick from the chosen message, drop after it
	var later []tern.Element // command cards run during a turn, drawn after it
	turnKey, userID := "", ""
	flush := func(isLastTurn bool) {
		if !isLastTurn && mark == "" && (len(turnIDs) > 0 || userID != "") && a.turnNodes != nil {
			ck := turnKey
			if ck == "" && userID != "" {
				ck = "turn" + entryKey(userID)
			}
			if ck != "" {
				sig := a.turnCacheSig(userID, turnIDs)
				if c, ok := a.turnNodes[ck]; ok && c.sig == sig {
					nodes = append(nodes, c.node)
					nodes = append(nodes, later...)
					turnIDs, turnKey, later = nil, "", nil
					return
				}
				var turn []tern.Element
				if len(turnIDs) > 0 {
					turn = a.buildTurnNodes(ck, userID, turnIDs, false)
				}
				if userID != "" {
					if f, ok := a.turnFails[a.turnOf(userID)]; ok {
						turn = append(turn, a.failureNode(f, userID))
					}
					if u, ok := a.turnUsage[a.turnOf(userID)]; ok && len(turn) > 0 {
						turn = append(turn, usageFooter(u))
					}
				}
				if len(turn) > 0 {
					col := ui.Col{Common: ui.Common{Key: ck, Role: "omp.assistant"}, Children: turn}
					a.turnNodes[ck] = cachedNode{sig: sig, node: col}
					nodes = append(nodes, col)
				}
				nodes = append(nodes, later...)
				turnIDs, turnKey, later = nil, "", nil
				return
			}
		}
		var turn []tern.Element
		if len(turnIDs) > 0 {
			turn = a.buildTurnNodes(turnKey, userID, turnIDs, isLastTurn)
		}
		if userID != "" {
			if f, ok := a.turnFails[a.turnOf(userID)]; ok {
				turn = append(turn, a.failureNode(f, userID))
			}
			if u, ok := a.turnUsage[a.turnOf(userID)]; ok && len(turn) > 0 {
				turn = append(turn, usageFooter(u))
			}
			if turnKey == "" && len(turn) > 0 {
				turnKey = "turn" + entryKey(userID)
			}
		}
		if len(turn) > 0 {
			nodes = append(nodes, ui.Col{Common: ui.Common{Key: turnKey, Role: "omp.assistant", Mark: mark}, Children: turn})
		}
		nodes = append(nodes, later...)
		turnIDs, turnKey, later = nil, "", nil
	}
	for i := startIdx; i < len(a.order); i++ {
		id := a.order[i]
		if i == a.resumedAt {
			flush(false)
			nodes = append(nodes, ui.Rule{Common: ui.Common{Key: "resumed", Role: "agent.resumed"}, Label: ui.T("Resumed")})
		}
		e := a.entries[id]
		if e == nil {
			continue
		}
		if e.node == nil || e.built != e.ver || e.expanded != a.expandAll || e.showThinking != a.showThinking {
			e.node, e.built, e.expanded, e.showThinking = a.entryNode(id, e), e.ver, a.expandAll, a.showThinking
		}
		if e.local == nil && e.item.Kind == agent.ItemUserMessage && a.queued[id] {
			continue // shown in the queue strip until it runs
		}
		if e.local == nil && e.item.Kind == agent.ItemUserMessage {
			flush(false)
			userID = id
			if a.rewind != nil {
				switch target := a.rewindTarget(); {
				case id == target:
					nodes = append(nodes, a.rewindHere())
					mark = ui.MarkPick
				case mark == ui.MarkPick:
					mark = ui.MarkDrop
				}
			}
			if e.node != nil {
				nodes = append(nodes, withMark(e.node, mark))
			}
			continue
		}
		if e.node == nil {
			continue
		}
		if e.local != nil {
			if userID == "" {
				nodes = append(nodes, withMark(e.node, mark))
			} else {
				later = append(later, withMark(e.node, mark))
			}
			continue
		}
		if turnKey == "" {
			turnKey = "turn" + entryKey(id)
		}
		turnIDs = append(turnIDs, id)
	}
	flush(true)
	if len(nodes) == 0 {
		nodes = append(nodes, a.welcome())
	}
	return nodes
}

// buildTurnNodes lays out one assistant turn in Codex Desktop's 3-level
// hierarchy: when a turn has tool work alongside a final reply (or multiple
// interleaved work segments), all intermediate commentary, thoughts, and
// collapsed tool groups fold into an outer "Worked for …" section, leaving
// only the final assistant reply (and any trailing error) outside.
func (a *app) buildTurnNodes(turnKey, userID string, turnIDs []string, isLastTurn bool) []tern.Element {
	finalStart := len(turnIDs)
	for finalStart > 0 {
		se := a.entries[turnIDs[finalStart-1]]
		if se == nil || (se.item.Kind != agent.ItemAssistantMessage && se.item.Kind != agent.ItemError) {
			break
		}
		finalStart--
	}
	// Keep the trailing thought right above the final reply (omp style: "Thought for 4s >")
	if finalStart < len(turnIDs) && finalStart > 0 {
		if prev := a.entries[turnIDs[finalStart-1]]; prev != nil && prev.item.Kind == agent.ItemReasoning {
			finalStart--
		}
	}
	workIDs := turnIDs[:finalStart]
	finalIDs := turnIDs[finalStart:]

	var workNodes []tern.Element
	var steps []string
	nTools := 0
	nThoughts := 0
	workRunning := false
	flushSteps := func() {
		if len(steps) == 0 {
			return
		}
		hasTool := false
		for _, sid := range steps {
			if se := a.entries[sid]; se != nil && se.item.Kind == agent.ItemToolCall {
				hasTool = true
				break
			}
		}
		if hasTool {
			workNodes = append(workNodes, a.stepGroupNode(steps))
		} else {
			for _, sid := range steps {
				if se := a.entries[sid]; se != nil && se.node != nil {
					workNodes = append(workNodes, se.node)
				}
			}
		}
		steps = nil
	}
	for _, id := range workIDs {
		se := a.entries[id]
		if se == nil || se.node == nil {
			continue
		}
		if se.item.Kind == agent.ItemToolCall {
			nTools++
		} else if se.item.Kind == agent.ItemReasoning {
			nThoughts++
		}
		if se.item.Status == agent.ItemRunning {
			workRunning = true
		}
		if isGroupableStep(se.item) {
			steps = append(steps, id)
			continue
		}
		flushSteps()
		workNodes = append(workNodes, se.node)
	}
	flushSteps()

	var out []tern.Element
	turnRunning := isLastTurn && (a.running() || workRunning)
	if nTools > 0 && (!a.unfoldFinishedWork || (isLastTurn && a.running())) && (len(finalIDs) > 0 || len(workNodes) > 1 || (isLastTurn && a.running())) {
		dur := a.turnWorkDuration(userID, workIDs)
		keyPrefix := "work-"
		collapsed := !a.expandAll
		role := "agent.turn-work"
		if turnRunning {
			keyPrefix = "work-live-"
			collapsed = false
			role = "agent.turn-work.live"
		}
		out = append(out, ui.Section{
			Common:      ui.Common{Key: keyPrefix + turnKey, Role: role},
			Head:        ui.Spans(turnWorkHeader(a.model, dur, nTools, nThoughts, turnRunning)...),
			Collapsible: true,
			Collapsed:   collapsed,
			Children:    workNodes,
		})
	} else {
		out = append(out, workNodes...)
	}
	for _, id := range finalIDs {
		if se := a.entries[id]; se != nil && se.node != nil {
			out = append(out, se.node)
		}
	}
	return out
}

func (a *app) turnWorkDuration(userID string, workIDs []string) time.Duration {
	if userID != "" {
		if u, ok := a.turnUsage[a.turnOf(userID)]; ok && u.duration > 0 {
			return u.duration
		}
	}
	var sum time.Duration
	var firstTime, lastTime time.Time
	if userID != "" {
		if ue := a.entries[userID]; ue != nil && !ue.item.Time.IsZero() {
			firstTime = ue.item.Time
		}
	}
	for _, id := range workIDs {
		se := a.entries[id]
		if se == nil {
			continue
		}
		if se.item.Tool != nil && se.item.Tool.Duration > 0 {
			sum += se.item.Tool.Duration
		}
		if sp, ok := a.thinking[id]; ok && !sp.start.IsZero() && sp.end.After(sp.start) {
			sum += sp.end.Sub(sp.start)
		}
		if !se.item.Time.IsZero() {
			if firstTime.IsZero() || se.item.Time.Before(firstTime) {
				firstTime = se.item.Time
			}
			if se.item.Time.After(lastTime) {
				lastTime = se.item.Time
			}
		}
	}
	if sum > 0 {
		return sum
	}
	if !firstTime.IsZero() && lastTime.After(firstTime) {
		return lastTime.Sub(firstTime)
	}
	return 0
}

func fmtWorkDuration(d time.Duration) string {
	if d < time.Second {
		return "<1s"
	}
	r := d.Round(time.Second)
	if r < time.Minute {
		return fmt.Sprintf("%ds", int(r.Seconds()))
	}
	m := int(r / time.Minute)
	s := int((r % time.Minute) / time.Second)
	if s == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dm %ds", m, s)
}

func prettyModelName(model string) string {
	if strings.TrimSpace(model) == "" {
		return ""
	}
	s := strings.TrimSpace(shortModel(model))
	if s == "" || strings.EqualFold(s, "default model") {
		return ""
	}
	words := strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == '_' })
	for i, w := range words {
		lower := strings.ToLower(w)
		switch lower {
		case "gpt", "o1", "o3", "o4", "glm", "ai":
			words[i] = strings.ToUpper(w)
		default:
			if len(w) > 0 && w[0] >= 'a' && w[0] <= 'z' {
				words[i] = strings.ToUpper(w[:1]) + w[1:]
			}
		}
	}
	return strings.Join(words, " ")
}

func thoughtPreview(text string, maxRunes int) string {
	for _, raw := range strings.Split(text, "\n") {
		s := strings.TrimSpace(raw)
		s = strings.TrimLeft(s, "#>*-` ")
		s = strings.ReplaceAll(s, "**", "")
		s = strings.Join(strings.Fields(s), " ")
		if s == "" {
			continue
		}
		rs := []rune(s)
		if len(rs) > maxRunes {
			return string(rs[:maxRunes]) + "…"
		}
		return s
	}
	return ""
}

func turnWorkHeader(model string, dur time.Duration, nTools, nThoughts int, running bool) []ui.Span {
	label := prettyModelName(model)
	if running {
		txt := "Working…"
		if label != "" {
			txt = label + " is working…"
		}
		return []ui.Span{{T: txt, S: "muted", Fx: ui.FxShimmer}}
	}
	var parts []string
	switch {
	case label != "" && dur > 0:
		parts = append(parts, label+" worked for "+fmtWorkDuration(dur))
	case label != "":
		parts = append(parts, label+" worked")
	case dur > 0:
		parts = append(parts, "Worked for "+fmtWorkDuration(dur))
	default:
		parts = append(parts, "Worked")
	}
	if nTools > 0 {
		parts = append(parts, plural(nTools, "step"))
	}
	if nThoughts > 0 {
		parts = append(parts, plural(nThoughts, "thought"))
	}
	return []ui.Span{{T: strings.Join(parts, " · "), S: "muted"}}
}

// usageFooter is the quiet line under a finished turn, as omp draws it.
func usageFooter(u turnUsage) tern.Element {
	var parts, long []string
	if u.duration > 0 {
		d := fmtDuration(u.duration)
		parts, long = append(parts, d), append(long, d)
	}
	n := u.input + u.output
	parts = append(parts, compact(n)+" tok")
	long = append(long, fmt.Sprintf("%d tokens (%d in · %d out)", n, u.input, u.output))
	text := strings.Join(parts, " · ") + " this turn"
	if u.stopped != "" {
		text += " · " + u.stopped
	}
	return ui.Row{Common: ui.Common{Key: "turn-usage", Role: "omp.turn.usage", Title: "This turn: " + strings.Join(long, " · ")},
		Gap: ui.GapXS, Align: ui.AlignCenter, Children: ui.Nodes(ui.Text{Text: text})}
}

func fmtDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
}

// failureNode closes a turn that failed or was interrupted.
func (a *app) failureNode(f turnFailure, userID string) tern.Element {
	if f.aborted {
		return ui.Text{Common: ui.Common{Key: "error", Role: "omp.assistant.abort"}, Spans: []ui.Span{{T: "Interrupted", S: "error"}}}
	}
	head := []tern.Element{ui.Text{Spans: []ui.Span{{T: "Request failed", S: "error strong"}}}}
	if f.code != "" {
		head = append(head, ui.Badge{Common: ui.Common{Role: "omp.error.code", Tone: ui.ToneError}, Text: f.code})
	}
	action := func(key, label, title string, fn func()) tern.Element {
		return ui.Row{Common: ui.Common{Key: key, Role: "omp.error.action", Title: title, OnClick: func(*tern.Action) { a.locked(fn) }},
			Gap: ui.GapXS, Children: ui.Nodes(ui.Text{Text: label})}
	}
	retry := func() {
		if e := a.entries[userID]; e != nil {
			a.sendLocked(e.item.Text, agent.DeliverQueue)
		}
	}
	return ui.Card{Common: ui.Common{Key: "error", Role: "omp.error", Tone: ui.ToneError}, Children: ui.Nodes(
		ui.Row{Common: ui.Common{Key: "head"}, Gap: ui.GapSM, Children: head},
		ui.Text{Common: ui.Common{Key: "message", Role: "omp.error.message", Actions: &ui.Actions{Menu: []string{"copy"}}},
			Spans: []ui.Span{{T: firstNonEmpty(f.message, "Unknown error") + resetsIn(f.resetsAt), S: "mono"}}, Wrap: "word"},
		ui.Row{Common: ui.Common{Key: "actions", Role: "omp.error.actions"}, Gap: ui.GapSM, Children: ui.Nodes(
			action("retry", "Retry", "Send the message again", retry),
			action("switch-model", "Switch model", "Pick another model", func() { a.cmdModel("") }),
		)},
	)}
}

// workingNode is the live line above the composer while Claude works, as
// omp's loader draws it: spinner or retry countdown, elapsed, label.
func (a *app) workingNode() tern.Element {
	if !a.running() || a.firstRequestLocked() != nil {
		return nil
	}
	label := "Thinking…"
	if a.hookRunning != "" {
		label = "Running hook " + a.hookRunning
	} else if t := a.runningToolLocked(); t != nil {
		look := lookOf(t, a.cwd)
		label = firstNonEmpty(look.Intent, strings.TrimSpace(look.Title+" "+look.Target))
		if r := []rune(label); len(r) > 60 {
			label = string(r[:59]) + "…"
		}
	} else if a.streamingLocked() {
		label = "Writing…"
	}
	var lead tern.Element = ui.Spinner{Common: ui.Common{Key: "spinner", Tone: ui.ToneAccent}, Style: ui.SpinnerOrbit}
	if r := a.retry; r != nil {
		label = fmt.Sprintf("Retrying %d/%d", r.Attempt, r.MaxAttempts)
		if r.Message != "" {
			label += " · " + firstLine(r.Message)
		}
		left := 0.0
		if r.Delay > 0 {
			left = max(0, 1-float64(time.Since(a.retryAt))/float64(r.Delay))
		}
		lead = ui.Meter{Common: ui.Common{Key: "countdown"}, Value: &left, Style: ui.MeterRing, Size: ui.SizeSM}
	}
	if a.status == "compacting" {
		label = "Compacting the conversation…"
	}
	children := []tern.Element{
		lead,
		ui.Elapsed{Common: ui.Common{Key: "elapsed"}, Age: float64(time.Since(a.turnStart).Milliseconds()), Format: ui.ElapsedShort},
		ui.Text{Common: ui.Common{Key: "sep", Role: "omp.working.sep"}, Text: "·"},
		ui.Shimmer{Common: ui.Common{Key: "label", Role: "omp.working.label"}, Text: label},
	}
	if a.status == "compacting" {
		children = append(children, ui.Progress{Common: ui.Common{Key: "progress"}})
	}
	return ui.Row{Common: ui.Common{Key: "working", Role: "omp.working"}, Align: ui.AlignCenter, Gap: ui.GapSM, Children: children}
}

// runningToolLocked is the newest main-conversation tool call still running.
func (a *app) runningToolLocked() *agent.ToolCall {
	for i := len(a.order) - 1; i >= 0; i-- {
		e := a.entries[a.order[i]]
		// Queued and synthetic messages sit in the order but start no turn.
		if e == nil || e.local != nil || a.queued[a.order[i]] || e.item.Synthetic {
			continue
		}
		if e.item.Kind == agent.ItemUserMessage {
			return nil
		}
		if e.item.Kind == agent.ItemToolCall && e.item.Status == agent.ItemRunning && e.item.Tool != nil {
			return e.item.Tool
		}
	}
	return nil
}

// streamingLocked reports whether the newest entry is still arriving, so
// the separate working indicator would be redundant.
func (a *app) streamingLocked() bool {
	var e *entry
	for i := len(a.order) - 1; i >= 0 && e == nil; i-- {
		if !a.queued[a.order[i]] {
			e = a.entries[a.order[i]]
		}
	}
	return e != nil && e.local == nil && e.item.Status == agent.ItemRunning &&
		(e.item.Kind == agent.ItemAssistantMessage || e.item.Kind == agent.ItemToolCall || e.item.Kind == agent.ItemReasoning)
}

func (a *app) welcome() tern.Element {
	tips := []struct{ key, text string }{
		{"/", "commands"}, {"@", "files and images"}, {"⇧Tab", "reasoning effort"}, {"Esc Esc", "rewind"},
	}
	var tipSpans []ui.Span
	for i, t := range tips {
		if i > 0 {
			tipSpans = append(tipSpans, ui.Span{T: "   "})
		}
		tipSpans = append(tipSpans, ui.Span{T: t.key, S: "key"}, ui.Span{T: " " + t.text, S: "muted"})
	}
	var starters []tern.Element
	for i, p := range []string{"Explain this codebase", "Find and fix a bug", "Write tests for recent changes", "Review my uncommitted changes"} {
		prompt := p
		starters = append(starters, button(fmt.Sprint("s", i), prompt, "starter", func() {
			a.locked(func() { a.composer.set(prompt); a.submitLocked(agent.DeliverQueue) })
		}))
	}
	return ui.Card{Common: ui.Common{Key: "welcome", Role: "agent.welcome"}, Children: ui.Nodes(
		ui.Row{Common: ui.Common{Key: "lockup", Role: "agent.welcome.lockup"}, Align: ui.AlignCenter, Gap: ui.GapSM, Children: ui.Nodes(
			ui.Icon{Common: ui.Common{Key: "logo-" + strings.ToLower(a.backend.Name()), Role: "agent.welcome.logo-" + strings.ToLower(a.backend.Name()), Tone: ui.ToneAccent}, Name: ui.IconName(welcomeLogoIcon(a.backend.Name()))},
		)},
		ui.Row{Common: ui.Common{Key: "starters", Role: "agent.starters"}, Gap: ui.GapSM, Wrap: true, Children: starters},
		ui.Text{Common: ui.Common{Key: "tips", Role: "omp.welcome.tip"}, Spans: tipSpans},
	)}
}

func tildePath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func (a *app) entryNode(id string, e *entry) tern.Element {
	key := entryKey(id)
	if e.local != nil {
		return a.localNode(key, e.local)
	}
	it := e.item
	switch it.Kind {
	case agent.ItemUserMessage:
		if it.Synthetic {
			return nil
		}
		return a.userNode(key, it)
	case agent.ItemAssistantMessage:
		if strings.TrimSpace(it.Text) == "" {
			return nil
		}
		md := ui.Md{Common: ui.Common{Key: key, Actions: &ui.Actions{Menu: []string{"copy"}}},
			Text: it.Text, Stream: it.Status == agent.ItemRunning}
		if !md.Stream {
			md.Text, md.Marks = a.linkPaths(it.Text)
		}
		return md
	case agent.ItemReasoning:
		if strings.TrimSpace(it.Text) == "" {
			return nil
		}
		// A summary of the reasoning (Codex) says so; raw thinking is a thought.
		done, live := "Thought", "Thinking…"
		if a.summaries[it.ID] {
			done, live = "Summary", "Summarizing…"
		}
		role := "omp.thinking"
		headLabel := done
		if it.Status == agent.ItemRunning {
			role = "omp.thinking.live"
			headLabel = live
		} else if span := a.thinking[it.ID]; !span.start.IsZero() && span.end.After(span.start) && !a.summaries[it.ID] {
			headLabel = "Thought for " + fmtDuration(span.end.Sub(span.start).Round(time.Second))
		}
		headSpans := []ui.Span{{T: headLabel, S: "muted"}}
		if it.Status == agent.ItemRunning {
			headSpans[0].Fx = ui.FxShimmer
		} else if pv := thoughtPreview(it.Text, 84); pv != "" {
			headSpans = append(headSpans, ui.Span{T: "  " + pv, S: "dim"})
		}
		head := ui.Spans(headSpans...)
		return ui.Section{Common: ui.Common{Key: key, Role: role},
			Head: head, Collapsible: true, Collapsed: !a.showThinking && !a.expandAll,
			Children: ui.Nodes(ui.Md{Text: it.Text})}
	case agent.ItemToolCall:
		if it.Tool == nil {
			return nil
		}
		if it.Tool.Kind == agent.ToolTodo {
			return a.todoNode(key, it)
		}
		return a.toolNode(key, it, 0)
	case agent.ItemPlan:
		return ui.Card{Common: ui.Common{Key: key, Tone: ui.ToneInfo}, Head: ui.Spans(ui.Span{T: "Plan", S: "strong"}),
			Children: ui.Nodes(ui.Md{Text: it.Text})}
	case agent.ItemCompaction:
		// Claude puts the trigger in the item's text; the summary comes
		// with the compaction event.
		head := "Compacted"
		if t := strings.TrimSpace(it.Text); t == "auto" || t == "manual" {
			head += " (" + t + ")"
		}
		summary := ""
		if c := a.compaction; c != nil {
			if c.TokensBefore > 0 && c.TokensAfter > 0 {
				head += fmt.Sprintf(" · %s → %s tokens", compact(c.TokensBefore), compact(c.TokensAfter))
			}
			summary = c.Summary
		}
		kids := []tern.Element{ui.Text{Common: ui.Common{Key: "caption", Role: "omp.compaction.caption"},
			Spans: []ui.Span{{T: "Earlier messages were summarized to free context.", S: "muted"}}}}
		if strings.TrimSpace(summary) != "" {
			kids = append(kids, ui.Md{Common: ui.Common{Key: "summary"}, Text: summary})
		}
		return ui.Section{Common: ui.Common{Key: key, Role: "omp.compaction"}, Head: ui.Spans(ui.Span{T: head, S: "muted"}),
			Collapsible: true, Collapsed: true, Children: kids}
	case agent.ItemError:
		return ui.Card{Common: ui.Common{Key: key, Tone: ui.ToneError, Role: "omp.error"}, Head: ui.Spans(ui.Span{T: "Error", S: "strong"}),
			Children: ui.Nodes(ui.Text{Spans: []ui.Span{{T: it.Text, S: "error"}}})}
	}
	return nil
}

// entryKey makes a node key from an item id: stable, and free of the dots
// that separate node ids.
func entryKey(id string) string {
	return "e" + strings.NewReplacer(".", "_", "/", "_").Replace(id)
}

// userNode is a sent message in omp's card shape: hover tools, then
// attached images, then the text (right-click copies it).
func (a *app) userNode(key string, it agent.Item) tern.Element {
	tool := func(key, icon, title string, fn func()) tern.Element {
		return ui.Icon{Common: ui.Common{Key: key, Role: "omp.user.tool", Title: title, Aria: title,
			OnClick: func(*tern.Action) { a.locked(fn) }}, Name: ui.IconName(icon)}
	}
	tools := []tern.Element{
		tool("rewind", "rewind", "Rewind to here: choose what to restore", func() { a.startRewindLocked(it.ID) }),
		tool("fork", "git-branch", "Fork: continue from here in a copy", func() { a.forkLocked(firstNonEmpty(it.TurnID, it.ID)) }),
	}
	if !it.Time.IsZero() {
		tools = append(tools, ui.Text{Common: ui.Common{Key: "dot"}, Text: "·"},
			ui.Text{Common: ui.Common{Key: "time", Role: "omp.user.time", Title: it.Time.Local().Format("Jan 2 15:04:05")},
				Spans: []ui.Span{{T: it.Time.Local().Format("15:04"), S: "dim mono"}}})
	}
	children := []tern.Element{ui.Row{Common: ui.Common{Key: "tools", Role: "omp.user.tools"}, Gap: ui.GapXS, Align: ui.AlignCenter, Children: tools}}
	if a.queued[it.ID] {
		children = append(children, ui.Row{Common: ui.Common{Key: "badges", Role: "omp.user.badges"}, Justify: ui.JustifyEnd, Children: ui.Nodes(
			ui.Badge{Common: ui.Common{Key: "queued", Tone: ui.ToneAccent, Title: "Click to cancel",
				OnClick: func(*tern.Action) { a.locked(func() { a.cancelQueuedLocked(it.ID, nil) }) }}, Text: "queued · cancel"})})
	}
	atts := a.sentAttachments[firstNonEmpty(it.ClientID, it.ID)]
	if len(atts) > 0 {
		children = append(children, a.sentAttachmentsNode(atts))
		var tagSpans []ui.Span
		for i, at := range atts {
			if at.Image {
				if len(tagSpans) > 0 {
					tagSpans = append(tagSpans, ui.Span{T: " "})
				}
				tagSpans = append(tagSpans, ui.Span{T: fmt.Sprintf("#%d", i+1), S: "accent"})
			}
		}
		if len(tagSpans) > 0 && strings.TrimSpace(it.Text) != "" && !strings.Contains(it.Text, "\n") {
			tagSpans = append(tagSpans, ui.Span{T: " " + strings.TrimSpace(it.Text)})
			children = append(children, ui.Row{
				Common:   ui.Common{Key: "text", Role: "omp.user.attachments", Actions: &ui.Actions{Menu: []string{"copy"}}},
				Gap:      ui.GapXS,
				Align:    ui.AlignCenter,
				Children: ui.Nodes(ui.Icon{Name: ui.IconImage}, ui.Text{Spans: tagSpans}),
			})
		} else {
			if len(tagSpans) > 0 {
				children = append(children, ui.Row{
					Common:   ui.Common{Key: "img-tags", Role: "omp.user.attachments"},
					Gap:      ui.GapXS,
					Align:    ui.AlignCenter,
					Children: ui.Nodes(ui.Icon{Name: ui.IconImage}, ui.Text{Spans: tagSpans}),
				})
			}
			if strings.TrimSpace(it.Text) != "" {
				children = append(children, ui.Md{Common: ui.Common{Key: "text", Actions: &ui.Actions{Menu: []string{"copy"}}}, Text: it.Text})
			}
		}
	} else if strings.TrimSpace(it.Text) != "" {
		children = append(children, ui.Md{Common: ui.Common{Key: "text", Actions: &ui.Actions{Menu: []string{"copy"}}}, Text: it.Text})
	}
	return ui.Card{Common: ui.Common{Key: key, Role: "omp.user"}, Children: children}
}

// cancelQueuedLocked takes a queued message off the queue before it runs,
// then calls then (if any) with mu held. The CLI announces no event for a
// cancelled message, so the queue is updated here.
func (a *app) cancelQueuedLocked(turnID string, then func()) {
	gen := a.gen
	if cx, err := a.codexSession(); err == nil {
		// Codex holds queued input itself: dropping it only cancels.
		a.async("Cancel", func(ctx context.Context) error {
			if err := cx.InterruptTurn(ctx, turnID); err != nil {
				return err
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			defer a.changed()
			if gen == a.gen && a.queued[turnID] {
				delete(a.queued, turnID)
				delete(a.queuedTurns, turnID)
				a.order = slices.DeleteFunc(a.order, func(id string) bool { return id == turnID })
				delete(a.entries, turnID)
				if then != nil {
					then()
				}
			}
			return nil
		})
		return
	}
	cs, err := a.claudeSession()
	if err != nil {
		a.toastLocked("error", err.Error())
		return
	}
	a.async("Cancel", func(ctx context.Context) error {
		cancelled, err := cs.CancelQueuedMessage(ctx, turnID)
		if err != nil {
			return err
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		defer a.changed()
		if gen != a.gen {
			return nil
		}
		if !cancelled {
			a.toastLocked("info", "That message has already started")
			return nil
		}
		delete(a.queued, turnID)
		a.order = slices.DeleteFunc(a.order, func(id string) bool { return id == turnID })
		delete(a.entries, turnID)
		if then != nil {
			then()
		}
		return nil
	})
}

// locked runs fn with mu held and redraws; node handlers use it.
func (a *app) locked(fn func()) {
	a.mu.Lock()
	fn()
	a.mu.Unlock()
	a.changed()
}

func (a *app) topicNode(key string, it agent.Item) tern.Element {
	var in struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	}
	if it.Tool != nil {
		_ = json.Unmarshal(it.Tool.Input, &in)
	}
	title := strings.TrimSpace(in.Title)
	summary := strings.TrimSpace(in.Summary)
	var text string
	switch {
	case title != "" && summary != "":
		text = "**" + title + "**\n\n" + summary
	case summary != "":
		text = summary
	case title != "":
		text = "**" + title + "**"
	default:
		return nil
	}
	md := ui.Md{
		Common: ui.Common{Key: key, Actions: &ui.Actions{Menu: []string{"copy"}}},
		Text:   text,
		Stream: it.Status == agent.ItemRunning,
	}
	if !md.Stream {
		md.Text, md.Marks = a.linkPaths(text)
	}
	return md
}

func (a *app) toolNode(key string, it agent.Item, depth int) tern.Element {
	c := it.Tool
	if strings.EqualFold(strings.TrimSpace(c.Name), "update_topic") {
		return a.topicNode(key, it)
	}
	if c.Kind == agent.ToolTodo {
		return a.todoNode(key, it)
	}
	look := lookOf(c, a.cwd)
	status := runState(it.Status, c.IsError)

	if c.Kind == agent.ToolSubagent {
		if task, ok := a.taskFor(it.ID); ok {
			return a.agentNode(key, it, task, depth)
		}
	}

	if c.Kind == agent.ToolShell {
		return a.shellNode(key, it, look, status)
	}
	var body []tern.Element
	if look.Diff != "" {
		body = append(body, ui.Diff{Common: ui.Common{Key: "diff"}, Text: look.Diff, Path: look.DiffPath})
	}
	files := a.fileRows(look)
	if files != nil {
		body = append(body, files)
		look.Output = ""
	}
	if look.Output != "" {
		if c.Kind == agent.ToolShell {
			body = append(body, ui.Ansi{Common: ui.Common{Key: "out"}, Text: look.Output})
		} else {
			tone := "muted"
			if c.IsError {
				tone = "error"
			}
			body = append(body, ui.Text{Common: ui.Common{Key: "out"}, Spans: []ui.Span{{T: look.Output, S: tone}}})
		}
	}
	for i, img := range c.Images {
		if n := a.imageNode(fmt.Sprintf("img%d", i), img); n != nil {
			body = append(body, n)
		}
	}
	collapsed := !a.expandAll
	var preview ui.Preview
	frame := ui.FrameCard
	if look.Inline && status != ui.Errored {
		frame = ui.FrameInline
	}
	t := ui.Tool{
		CommonWithoutTitle: ui.CommonWithoutTitle{Key: key, Role: "omp.tool." + look.Icon},
		Frame:              frame,
		Intent:             firstNonEmpty(look.Intent, a.toolSummary[it.ID]),
		Name:               look.Icon,
		Title:              ui.T(look.Title),
		TargetKind:         look.TargetKind,
		Status:             status,
		Collapsible:        len(body) > 0,
		Collapsed:          &collapsed,
		Preview:            preview,
	}
	if look.Target != "" {
		t.Target = ui.T(look.Target)
	}
	for _, m := range look.Meta {
		t.Meta = append(t.Meta, ui.T(m))
	}
	if c.ExitCode != nil && *c.ExitCode != 0 {
		t.Exit = *c.ExitCode
	}
	if status == ui.Running {
		t.Age = a.ageOf(it.ID)
	} else if c.Duration > 0 {
		t.Took = ms(float64(c.Duration.Milliseconds()))
	}
	if len(body) > 0 {
		t.Tools = []ui.PickerAction{{ID: "copy", Label: "Copy"}}
	}
	t.Children = body
	return t
}

func (a *app) imageNode(key string, img agent.Image) tern.Element {
	switch {
	case len(img.Data) > 0:
		// Sent once: a rebuilt node reuses the blob.
		sum := sha256.Sum256(img.Data)
		key := "sha256:" + hex.EncodeToString(sum[:])
		id, ok := a.blobs[key]
		if !ok {
			var err error
			if id, err = a.session.Blob(img.Data, firstNonEmpty(img.MediaType, "image/png")); err != nil {
				return nil
			}
			a.blobs[key] = id
		}
		return ui.Image{Common: ui.Common{Key: key, Actions: &ui.Actions{Click: "zoom"}}, Blob: id}
	case img.Path != "":
		if id := a.imageBlob(img.Path); id != "" {
			return ui.Image{Common: ui.Common{Key: key, Actions: &ui.Actions{Click: "zoom"}}, Blob: id}
		}
	}
	return nil
}

func (a *app) taskFor(toolCallID string) (agent.Task, bool) {
	for _, t := range a.tasks {
		if t.ToolCallID == toolCallID {
			return t, true
		}
	}
	return agent.Task{}, false
}

// agentNode draws a subagent: its row, then the tool calls and final
// answer it produced, folded.
func (a *app) agentNode(key string, it agent.Item, task agent.Task, depth int) tern.Element {
	var kids []tern.Element
	for _, id := range a.subOrder[task.ID] {
		sub := a.entries[id]
		if sub == nil || sub.item.Kind != agent.ItemToolCall || sub.item.Tool == nil {
			continue
		}
		kids = append(kids, a.toolNode(entryKey(id), sub.item, depth+1))
	}
	if task.Error != "" && task.Status == agent.TaskFailed {
		kids = append(kids, ui.Text{Common: ui.Common{Key: "error"}, Spans: []ui.Span{{T: task.Error, S: "error"}}})
	}
	if out := firstNonEmpty(task.Output, it.Tool.Output); out != "" && task.Status != agent.TaskRunning {
		kids = append(kids, ui.Md{Common: ui.Common{Key: "answer"}, Text: tail(out, maxOutputBytes)})
	}
	stats := &ui.AgentStats{Tools: task.ToolUses}
	if task.Usage != nil {
		if task.Usage.TotalTokens > 0 {
			stats.Tokens = ms(float64(task.Usage.TotalTokens))
		}
	}
	if task.Status == agent.TaskRunning {
		stats.Age = ms(0)
	} else if task.Duration > 0 {
		stats.Took = ms(float64(task.Duration.Milliseconds()))
	}
	n := ui.Agent{
		Common:      ui.Common{Key: key},
		Name:        taskName(task),
		Task:        ui.T(firstNonEmpty(task.Description, lookOf(it.Tool, a.cwd).Target)),
		Status:      taskState(task.Status),
		Stats:       stats,
		Depth:       min(depth, 6),
		Collapsible: len(kids) > 0,
		Collapsed:   new(!a.expandAll),
		Children:    kids,
	}
	if task.Subagent != nil {
		n.Agent = task.Subagent.Type
		n.Model = modelEffort(task.Subagent)
	}
	if task.Status == agent.TaskRunning && task.LastTool != "" {
		n.Tool = &ui.AgentTool{Name: strings.ToLower(task.LastTool), Intent: task.Summary}
	}
	if task.Status == agent.TaskRunning {
		id := task.ID
		n.OnMenu = map[string]func(*tern.Action){"Stop": func(*tern.Action) { a.locked(func() { a.stopTaskLocked(id) }) }}
	}
	return n
}

func (a *app) localNode(key string, c *localCard) tern.Element {
	body := tern.Element(ui.Md{Common: ui.Common{Key: "text", Actions: &ui.Actions{Menu: []string{"copy"}}}, Text: c.Text})
	if c.Plain {
		body = ui.Text{Common: ui.Common{Key: "text", Actions: &ui.Actions{Menu: []string{"copy"}}}, Spans: []ui.Span{{T: c.Text, S: "mono muted"}}, Wrap: "word"}
	}
	children := []tern.Element{body}
	if len(c.Choices) > 0 {
		var buttons []tern.Element
		for i, ch := range c.Choices {
			run := ch.Run
			buttons = append(buttons, button(fmt.Sprint("c", i), ch.Label, "", func() { a.locked(run) }))
		}
		children = append(children, actionsRow("choices", buttons))
	}
	head := []ui.Span{{T: c.Title, S: "strong"}}
	if c.Meta != "" {
		head = append(head, ui.Span{T: " · " + c.Meta, S: "muted"})
	}
	return ui.Card{Common: ui.Common{Key: key, Tone: ui.Tone(c.Tone), Role: "agent.local"},
		Head: ui.Spans(head...), Collapsible: true, Collapsed: c.Collapsed && !a.expandAll, Children: children}
}

// button is omp's native button (role omp.btn): a label and an optional
// keycap, accent for the primary action, red for a destructive one.
func button(key, label, class string, fn func()) tern.Element {
	return shortcutButton(key, label, "", class, fn)
}

func shortcutButton(key, label, keys, class string, fn func()) tern.Element {
	var tone ui.Tone
	switch class {
	case "primary":
		tone = ui.ToneAccent
	case "danger":
		tone = ui.ToneError
	}
	kids := []tern.Element{ui.Text{Common: ui.Common{Key: "l"}, Text: label}}
	title := label
	if keys != "" {
		kids = append(kids, ui.Kbd{Common: ui.Common{Key: "k"}, Keys: strings.Split(keys, "+")})
		title += "  " + keys
	}
	return ui.Row{Common: ui.Common{Key: key, Role: "omp.btn", Tone: tone, Title: title, OnClick: func(*tern.Action) { fn() }},
		Gap: ui.GapXS, Align: ui.AlignCenter, Children: kids}
}

// actionsRow lays buttons out as omp's action bar; a nil entry pushes the
// rest to the right.
func actionsRow(key string, buttons []tern.Element) tern.Element {
	kids := make([]tern.Element, 0, len(buttons))
	for i, b := range buttons {
		if b == nil {
			b = ui.Spacer{Common: ui.Common{Key: fmt.Sprint("gap", i), Grow: 1}}
		}
		kids = append(kids, b)
	}
	return ui.Row{Common: ui.Common{Key: key, Role: "omp.actions"}, Gap: ui.GapSM, Align: ui.AlignCenter, Wrap: true, Children: kids}
}

// hint is one keyboard hint: keycaps and what they do.
type hint struct{ keys, label string }

// hintsRow draws key hints as omp's overlays do.
func hintsRow(key string, hints ...hint) tern.Element {
	var kids []tern.Element
	for i, h := range hints {
		var row []tern.Element
		for j, k := range strings.Split(h.keys, " ") {
			row = append(row, ui.Kbd{Common: ui.Common{Key: fmt.Sprint("k", j)}, Keys: strings.Split(k, "+")})
		}
		row = append(row, ui.Text{Common: ui.Common{Key: "l"}, Spans: []ui.Span{{T: h.label, S: "muted"}}})
		kids = append(kids, ui.Row{Common: ui.Common{Key: fmt.Sprint("h", i)}, Gap: ui.GapXS, Align: ui.AlignCenter, Children: row})
	}
	return ui.Row{Common: ui.Common{Key: key, Role: "omp.overlay.hints"}, Gap: ui.GapMD, Wrap: true, Children: kids}
}

func (a *app) dockRegion() tern.Nodes {
	var dock tern.Nodes
	if p := a.jobsPill(); p != nil {
		dock = append(dock, p)
	}
	if plan := a.planNode(); plan != nil {
		dock = append(dock, plan)
	}
	for _, t := range a.sortedTasksLocked() {
		if t.Status != agent.TaskRunning {
			continue
		}
		if _, shown := a.entries[t.ToolCallID]; shown && t.Kind == agent.TaskSubagent {
			continue // drawn in the transcript
		}
		id := t.ID
		row := ui.Agent{Common: ui.Common{Grow: 1, Title: firstNonEmpty(t.Description, t.Summary)}, Name: taskName(t), Agent: string(t.Kind),
			Status: taskState(t.Status), Stats: &ui.AgentStats{Tools: t.ToolUses, Age: ms(0)}}
		// The name is often the description; don't say it twice.
		if task := firstNonEmpty(t.Summary, t.Description); task != row.Name {
			row.Task = ui.T(task)
		}
		if t.Subagent != nil {
			row.Model = modelEffort(t.Subagent)
		}
		dock = append(dock, ui.Row{Common: ui.Common{Key: "task" + entryKey(id), Role: "agent.task"}, Align: ui.AlignCenter, Gap: ui.GapSM, Children: ui.Nodes(
			row, button("stop", "Stop", "", func() { a.locked(func() { a.stopTaskLocked(id) }) }),
		)})
	}
	if r := a.firstRequestLocked(); r != nil {
		if n := a.requestNode(r); n != nil {
			dock = append(dock, n)
		}
		if n := len(a.requests) - 1; n > 0 {
			dock = append(dock, ui.Text{Common: ui.Common{Key: "more", Role: "agent.more"}, Spans: []ui.Span{{T: fmt.Sprintf("%d more waiting", n), S: "muted"}}})
		}
	}
	if q := a.queueNode(); q != nil {
		dock = append(dock, q)
	}
	if w := a.workingNode(); w != nil {
		dock = append(dock, w)
	}
	if a.rewind != nil {
		dock = append(dock, a.rewindBar())
	} else {
		dock = append(dock, a.composerNode())
	}
	return dock
}

func (a *app) planNode() tern.Element {
	if len(a.plan) == 0 {
		return nil
	}
	open := false
	var items []ui.Todo
	for i, s := range a.plan {
		state := ui.TodoPending
		switch s.Status {
		case agent.StepCompleted:
			state = ui.TodoDone
		case agent.StepInProgress:
			state = ui.TodoActive
			open = true
		default:
			open = true
		}
		items = append(items, ui.Todo{ID: firstNonEmpty(s.ID, strconv.Itoa(i)), Text: ui.T(s.Text), Status: state})
	}
	if !open && !a.showPlan {
		return nil
	}
	mode := ui.ChecklistHUD
	if a.showPlan {
		mode = ui.ChecklistFull
	}
	return ui.Checklist{Common: ui.Common{Key: "plan", OnActivate: func(*tern.Activate) { a.locked(func() { a.showPlan = !a.showPlan }) }},
		Mode: mode, Phases: []ui.Phase{{ID: "todo", Items: items}}}
}

// completionNode is the suggestion popover under the composer's caret, in
// the shape Tern's chat skin draws for its own agent's autocomplete.
func commandIcon(label string) ui.IconName {
	name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(label), "/"))
	if strings.HasPrefix(name, "skill:") || name == "skills" || name == "skill" {
		return ui.IconLightbulb
	}
	switch name {
	case "mcp":
		return ui.IconPlug
	case "mode", "permissions", "security", "sandbox":
		return ui.IconShield
	case "model", "effort", "thinking", "settings", "config":
		return ui.IconSliders
	case "setup", "login", "logout", "auth", "account":
		return ui.IconGear
	case "plan", "plan-review", "todo", "tasks", "goal":
		return ui.IconList
	case "resume", "continue", "history", "rewind", "undo":
		return ui.IconHistory
	case "fork", "branch":
		return ui.IconBranch
	case "new", "clear", "reset", "compact":
		return ui.IconTrash
	case "folder", "cwd", "cd", "add-dir", "dir":
		return ui.IconFolder
	case "diff", "review":
		return ui.IconDiff
	case "export", "copy", "share", "links":
		return ui.IconShare
	case "context", "usage", "cost", "status", "stats", "limits":
		return ui.IconGauge
	case "help", "commands", "hotkeys", "?":
		return ui.IconHelp
	case "rename", "title":
		return ui.IconPen
	case "quit", "exit":
		return ui.IconLogOut
	case "vibe", "voice":
		return ui.IconWave
	default:
		return ui.IconTerminal
	}
}

func (a *app) commandStateHintLocked(label string) string {
	name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(label), "/"))
	switch name {
	case "model":
		return shortModel(a.model)
	case "effort":
		return string(a.effort)
	case "mode":
		return a.modeLabel(a.mode)
	default:
		return ""
	}
}

func (a *app) completionNode() tern.Element {
	var items []tern.Element
	for i, s := range a.complete.items {
		label, hint := s.Label, ""
		icon := ui.IconName("")
		if a.complete.kind == "file" {
			icon = ui.IconFile
		} else if a.complete.kind == "command" {
			if name, args, ok := strings.Cut(s.Label, " "); ok {
				label, hint = name, args
			}
			icon = commandIcon(label)
			if hint == "" {
				hint = a.commandStateHintLocked(label)
			}
		}
		items = append(items, ui.Item{Common: ui.Common{Key: fmt.Sprint("s", i)}, Icon: icon,
			Label: ui.T(label), Detail: ui.T(s.Detail), Value: ui.T(hint)})
	}
	pick := func(item string) {
		a.locked(func() {
			if i, err := strconv.Atoi(strings.TrimPrefix(item[strings.LastIndexByte(item, '.')+1:], "s")); err == nil && i < len(a.complete.items) {
				a.complete.sel = i
				a.acceptCompletionLocked()
			}
		})
	}
	return ui.Overlay{Common: ui.Common{Key: "complete", Role: "omp.autocomplete"}, Anchor: ui.AtCaret("dock.composer.input"), Size: ui.SizeSM,
		Children: ui.Nodes(ui.List{CommonWithoutMax: ui.CommonWithoutMax{Key: "list",
			OnSelect: func(e *tern.Select) { pick(e.Item) }, OnActivate: func(e *tern.Activate) { pick(e.Item) }},
			Selected: fmt.Sprintf("layer.complete.list.s%d", a.complete.sel), Max: ui.MaxLines(10), Children: items})}
}

// composerNode is the floating composer: the editor over a bar of
// session controls, in the shape Tern's chat skin draws as one card.
func (a *app) composerNode() tern.Element {
	c := &a.composer
	cursor := c.cursor16()
	ghost := ""
	if a.complete.open() {
		s := a.complete.items[a.complete.sel].Value
		if token, _ := c.token(); strings.HasPrefix(s, token) && c.cursor == len(c.text) {
			ghost = strings.TrimSuffix(s[len(token):], " ")
		}
	}
	if len(c.text) == 0 && a.suggestion != "" && !a.running() && a.firstRequestLocked() == nil {
		ghost = a.suggestion
	}
	placeholder := "Ask " + a.backend.Name() + " anything — / for commands, @ for files"
	switch r := a.firstRequestLocked().(type) {
	case *agent.UserInputRequest:
		placeholder = "Type an answer, or pick an option above"
	case *agent.ElicitationRequest:
		if d := a.answers[r.ID]; d != nil && d.editing != "" {
			placeholder = "Value for " + d.editing + ", then Enter"
		}
	case *agent.PermissionRequest:
		placeholder = "1 allow · 2 for the session · 3 deny · or type why and press Enter to deny"
		if r.Kind == agent.PermissionPlanApproval && a.planFeedback == r.ID {
			placeholder = "What should " + a.backend.Name() + " change in the plan? Enter sends · Esc shows the plan again"
		}
	default:
		switch {
		case a.renaming != nil:
			placeholder = "New title for “" + a.renaming.title + "” · Enter saves · Esc cancels"
		case a.goal != nil && a.goal.Objective != "":
			// As omp does: the goal the agent works toward, quoted.
			placeholder = "“" + firstLine(a.goal.Objective) + "”"
		case a.running():
			placeholder = "Enter steers now · Ctrl+Enter queues · Esc stops"
		}
	}
	editor := ui.Editor{
		Common: ui.Common{Key: "input",
			OnEdit: a.edit, OnUndo: func(*tern.Undo) { a.undo() },
			OnSend:  func(s *tern.Send) { a.sendText(s.Text) },
			OnFocus: func(f *tern.Focus) { _ = a.surface.Focus(f.ID) }},
		Field:    ui.Field{Text: c.String(), Cursor: &cursor, Ghost: ghost, Placeholder: ui.T(placeholder), Sendable: a.sess != nil},
		MaxLines: 12,
	}
	if r := a.askRequestLocked(); r != nil {
		return ui.Col{Common: ui.Common{Key: "composer", Role: "omp.editor"}, Children: ui.Nodes(a.askNode(r), a.composerBar())}
	}
	kids := []tern.Element{}
	if len(a.attachments) > 0 {
		kids = append(kids, a.attachmentChips("atts", a.attachments))
	}
	kids = append(kids, editor, a.composerBar())
	if m := a.contextMeter(); m != nil {
		kids = append([]tern.Element{m}, kids...)
	}
	return ui.Col{Common: ui.Common{Key: "composer", Role: "omp.editor"}, Children: kids}
}

// contextMeter is the bar along the composer's top edge: how much of the
// context window the conversation fills, and the window's size.
func (a *app) contextMeter() tern.Element {
	if a.contextTokens <= 0 || a.contextWindow <= 0 {
		return nil
	}
	used := min(float64(a.contextTokens)/float64(a.contextWindow), 1)
	return ui.Meter{Common: ui.Common{Key: "context", Role: "omp.composer.context",
		Title:   fmt.Sprintf("%s of %s tokens of context · click for details", compact(a.contextTokens), compact(a.contextWindow)),
		OnClick: func(*tern.Action) { a.locked(a.toggleContextLocked) }},
		Value: &used, Thresholds: &ui.Thresholds{Warn: ms(0.75), Bad: ms(0.9)},
		Label: ui.T(fmt.Sprintf("%.0f%%", used*100)), Total: ui.T(compact(a.contextWindow))}
}

// composerBar holds the model and effort, then session facts, then Send or
// Stop.
func (a *app) composerBar() tern.Element {
	chip := func(key, role, icon, text, title string, click func()) tern.Element {
		return ui.Row{Common: ui.Common{Key: key, Role: role, Title: title, OnClick: func(*tern.Action) { a.locked(click) }},
			Gap: ui.GapXS, Align: ui.AlignCenter, Children: ui.Nodes(
				ui.Icon{Name: ui.IconName(icon)},
				ui.Text{Text: text},
			)}
	}
	model := chip("model", "omp.composer.model", modelBrandIcon(a.model), shortModel(a.model), "Model: " + shortModel(a.model), func() { a.cmdModel("") }).(ui.Row)
	model.Children = append(model.Children, ui.Icon{Name: "chev"}) // the caret: it opens a menu
	bar := []tern.Element{model}
	if a.effort != "" || len(a.backend.Efforts()) > 0 {
		bar = append(bar, ui.Row{
			Common: ui.Common{
				Key:     "effort",
				Role:    "agent.composer.effort",
				Title:   "Reasoning effort · click or /effort",
				OnClick: func(*tern.Action) { a.locked(func() { a.cmdEffort("") }) },
			},
			Gap:      ui.GapXS,
			Align:    ui.AlignCenter,
			Children: ui.Nodes(a.effortIconNode(), ui.Text{Text: firstNonEmpty(string(a.effort), "effort")}),
		})
	}
	bar = append(bar, a.extras())
	for i, l := range a.rateLimitsLocked() {
		if l.Status == agent.RateLimitOK {
			continue
		}
		tone := ui.ToneWarning
		if l.Status == agent.RateLimitExceeded {
			tone = ui.ToneError
		}
		bar = append(bar, ui.Text{Common: ui.Common{Key: fmt.Sprint("rate", i), Role: "omp.composer.rate",
			Tone: tone, Title: limitName(l.Name) + " limit" + resetsIn(l.ResetsAt)}, Spans: []ui.Span{{T: fmt.Sprintf("%s %.0f%%", limitName(l.Name), l.UsedPercent), S: string(tone)}}})
	}
	if a.running() {
		if strings.TrimSpace(a.composer.String()) != "" || len(a.attachments) > 0 {
			bar = append(bar, ui.Row{Common: ui.Common{Key: "steer", Role: "omp.composer.send", Title: "Steer current turn (enter)",
				OnClick: func(*tern.Action) { a.locked(func() { a.submitLocked(agent.DeliverSteer) }) }}, Gap: ui.GapXS, Align: ui.AlignCenter, Children: ui.Nodes(
				ui.Text{Text: "Steer"},
			)})
		}
		bar = append(bar, ui.Row{Common: ui.Common{Key: "stop", Role: "omp.composer.stop", Title: "Interrupt (esc)",
			OnClick: func(*tern.Action) { a.locked(a.interruptLocked) }}, Gap: ui.GapXS, Align: ui.AlignCenter, Children: ui.Nodes(
			ui.Text{Text: "Stop"},
		)})
	} else {
		bar = append(bar, ui.Row{Common: ui.Common{Key: "send", Role: "omp.composer.send", Title: "Send",
			OnClick: func(*tern.Action) { a.locked(func() { a.submitLocked(agent.DeliverQueue) }) }}, Gap: ui.GapXS, Align: ui.AlignCenter, Children: ui.Nodes(
			ui.Kbd{Keys: []string{"enter"}},
		)})
	}
	return ui.Row{Common: ui.Common{Key: "bar", Role: "omp.composer.bar"}, Align: ui.AlignCenter, Children: bar}
}

// extras is the bar's status strip: connection state, permission mode,
// folder, queue and goal. It drops segments when the pane is narrow.
func (a *app) extras() tern.Element {
	var segs []tern.Element
	seg := func(s ui.Seg) { segs = append(segs, s) }
	switch a.status {
	case "starting":
		seg(ui.Seg{Common: ui.Common{Key: "state", Tone: ui.TonePending}, Text: "starting", Priority: 10,
			Children: ui.Nodes(ui.Spinner{Style: ui.SpinnerDots})})
	case "error":
		seg(ui.Seg{Common: ui.Common{Key: "state", Tone: ui.ToneError, Title: a.err, Min: &ui.Bounds{W: ui.Ch(16)}}, Icon: "x-circle", Text: a.err, Priority: 10})
	case "closed":
		seg(ui.Seg{Common: ui.Common{Key: "state", Tone: ui.ToneWarning, Title: "/continue resumes it, /new starts over",
			OnClick: func(*tern.Action) { a.locked(func() { a.cmdContinue("") }) }}, Icon: "warn", Text: "session ended", Priority: 10})
	}
	var broken []string
	for _, m := range a.info.MCPServers {
		if m.Status == "failed" || m.Status == "needs-auth" {
			broken = append(broken, m.Name+" "+m.Status)
		}
	}
	if len(broken) > 0 {
		seg(ui.Seg{Common: ui.Common{Key: "mcp", Tone: ui.ToneWarning, Title: strings.Join(broken, ", ") + " · click for MCP servers",
			OnClick: func(*tern.Action) { a.locked(func() { a.cmdMCP("") }) }}, Icon: "plug", Text: plural(len(broken), "MCP issue"), Priority: 4})
	}
	modeTone := ui.Tone("")
	if a.mode != agent.PermissionDefault && a.mode != "" {
		modeTone = ui.ToneWarning
	}
	seg(ui.Seg{Common: ui.Common{Key: "mode", Tone: modeTone, Title: "Permission mode · click to choose",
		OnClick: func(*tern.Action) { a.locked(func() { a.cmdMode("") }) }}, Icon: "shield", Text: a.modeLabel(a.mode), Priority: 7})
	if a.cwd != "" {
		seg(ui.Seg{Common: ui.Common{Key: "cwd", Title: a.cwd + " · click to switch folder",
			OnClick: func(*tern.Action) { a.locked(a.cmdPickFolder) }}, Icon: "folder", Text: tildePath(a.cwd), Priority: 6})
	}
	if n := len(a.queued); n > 0 {
		seg(ui.Seg{Common: ui.Common{Key: "queued"}, Icon: "inbox", Text: fmt.Sprintf("%d queued", n), Priority: 5})
	}
	if b := a.branchLocked(); b != "" {
		seg(ui.Seg{Common: ui.Common{Key: "branch", Title: "Git branch"}, Icon: "branch", Text: b, Priority: 3})
	}

	return ui.Status{Common: ui.Common{Key: "extras", Role: "omp.composer.extras", Grow: 1}, Transparent: true, Children: segs}
}

// shellNode draws a command as omp does: "Bash" and what it is for, the
// command as a highlighted script clamped to a few lines, its output
// clamped too, and a footer with how it ended.
func unwrapShellCommand(cmd string) string {
	s := strings.TrimSpace(cmd)
	for _, flag := range []string{" -Command ", " -command ", " -c ", " /c ", " /C "} {
		if idx := strings.Index(s, flag); idx > 0 {
			head := strings.ToLower(s[:idx])
			if strings.Contains(head, "pwsh") || strings.Contains(head, "powershell") || strings.Contains(head, "cmd.exe") || strings.HasSuffix(head, "bash") || strings.HasSuffix(head, "sh") {
				inner := strings.TrimSpace(s[idx+len(flag):])
				if len(inner) >= 2 && ((inner[0] == '"' && inner[len(inner)-1] == '"') || (inner[0] == 39 && inner[len(inner)-1] == 39)) {
					inner = inner[1 : len(inner)-1]
				}
				return strings.TrimSpace(inner)
			}
		}
	}
	return s
}

func (a *app) shellNode(key string, it agent.Item, look toolLook, status ui.RunState) tern.Element {
	c := it.Tool
	command := unwrapShellCommand(look.Target)
	title := "Shell"
	if c.Name == "Bash" {
		title = "Bash"
	}
	collapsed := !a.expandAll
	t := ui.Tool{
		CommonWithoutTitle: ui.CommonWithoutTitle{Key: key, Role: "omp.tool.bash"},
		Name:               "bash",
		Title:              ui.T(title),
		Intent:             firstNonEmpty(a.toolSummary[it.ID], firstLine(command)),
		Status:             status,
		Frame:              ui.FrameInline,
		Collapsible:        true,
		Collapsed:          &collapsed,
		Preview:            ui.Preview{},
	}
	// The purpose heads the card when the model gave one; otherwise the
	// command does, and the script below only repeats a long one.
	script := command
	if look.Intent != "" {
		t.Target, t.TargetKind = ui.T(look.Intent), ui.TargetText
	} else {
		t.Target, t.TargetKind = ui.T(firstLine(command)), ui.TargetCommand
		if !strings.Contains(command, "\n") && len(command) <= 80 {
			script = ""
		}
	}
	var body []tern.Element
	if script != "" {
		body = append(body, a.clampedScript(it.ID, script)...)
	}
	if out := strings.TrimRight(look.Output, "\n"); out != "" {
		body = append(body, ui.Ansi{Common: ui.Common{Key: "out", Role: "omp.tool.bash.output"}, Text: out,
			Preview: ui.PreviewLines(10), Follow: status == ui.Running})
	}
	if in := strings.TrimRight(a.stdin[it.ID], "\n"); in != "" {
		// What the agent typed into the command while it ran.
		body = append(body, ui.Text{Common: ui.Common{Key: "stdin"}, Spans: []ui.Span{{T: "› ", S: "accent"}, {T: tail(in, 2000), S: "mono muted"}}})
	}
	for i, img := range c.Images {
		if n := a.imageNode(fmt.Sprintf("img%d", i), img); n != nil {
			body = append(body, n)
		}
	}
	if status != ui.Running {
		body = append(body, shellFooter(c, status))
	} else {
		t.Age = a.ageOf(it.ID)
	}
	if c.ExitCode != nil && *c.ExitCode != 0 {
		t.Exit = *c.ExitCode
	}
	t.Tools = []ui.PickerAction{{ID: "copy", Label: "Copy"}}
	t.Children = body
	return t
}

// scriptLines is how much of a long command shows until it is opened.
const scriptLines = 5

// clampedScript is a command as highlighted code: the first lines, then a
// "N more lines" toggle that opens the rest in place (Ctrl+O opens all).
func (a *app) clampedScript(id, script string) []tern.Element {
	lines := strings.Split(script, "\n")
	open := a.expandAll || a.openScripts[id]
	shown := script
	if !open && len(lines) > scriptLines+1 {
		shown = strings.Join(lines[:scriptLines], "\n")
	}
	out := []tern.Element{ui.Code{Common: ui.Common{Key: "command", Role: "omp.tool.bash.command"}, Text: shown, Lang: "bash", Wrap: true}}
	if len(lines) > scriptLines+1 && !a.expandAll {
		label := fmt.Sprintf("%d more lines", len(lines)-scriptLines)
		icon := ui.IconName("chev")
		if open {
			label, icon = "Show less", "chev-up"
		}
		toggle := func(*tern.Action) {
			a.locked(func() {
				a.openScripts[id] = !a.openScripts[id]
				if e := a.entries[id]; e != nil {
					e.ver++
				}
			})
		}
		out = append(out, ui.Row{Common: ui.Common{Key: "more", Role: "agent.more-lines", OnClick: toggle}, Gap: ui.GapXS, Align: ui.AlignCenter,
			Children: ui.Nodes(ui.Text{Spans: []ui.Span{{T: label, S: "muted"}}}, ui.Icon{Common: ui.Common{Tone: ui.ToneMuted}, Name: icon})})
	}
	return out
}

// ageOf is how long a running tool has run, in ms, by its own progress
// reports when there are any.
func (a *app) ageOf(id string) *float64 {
	if start, ok := a.toolStart[id]; ok {
		return ms(float64(time.Since(start).Milliseconds()))
	}
	return ms(0)
}

// shellFooter says how a command ended and how long it took.
func shellFooter(c *agent.ToolCall, status ui.RunState) tern.Element {
	icon, word, tone := ui.IconName("check"), "Done", ui.ToneSuccess
	switch {
	case status == ui.Errored && c.ExitCode != nil:
		icon, word, tone = "x", fmt.Sprintf("Exit %d", *c.ExitCode), ui.ToneError
	case status == ui.Errored:
		icon, word, tone = "x", "Failed", ui.ToneError
	case status == ui.Cancelled:
		icon, word, tone = "slash-circle", "Stopped", ui.ToneWarning
	}
	kids := ui.Nodes(ui.Icon{Common: ui.Common{Tone: tone}, Name: icon}, ui.Text{Common: ui.Common{Tone: tone}, Text: word})
	if c.Duration > 0 {
		kids = append(kids, ui.Text{Common: ui.Common{Key: "took"}, Spans: []ui.Span{{T: fmtDuration(c.Duration), S: "dim mono"}}})
	}
	return ui.Row{Common: ui.Common{Key: "status", Role: "omp.run.status"}, Gap: ui.GapSM, Align: ui.AlignCenter, Children: kids}
}

// jobsPill counts the work running in the background, as omp's dock does;
// it opens /tasks.
func (a *app) jobsPill() tern.Element {
	n := 0
	for _, t := range a.tasks {
		if t.Status == agent.TaskRunning && !t.Hidden {
			n++
		}
	}
	n = max(n, len(a.background))
	if n == 0 {
		return nil
	}
	return ui.Row{Common: ui.Common{Key: "jobs", Role: "agent.jobs", Title: plural(n, "background job") + " · click for details",
		OnClick: func(*tern.Action) { a.locked(func() { a.cmdTasks("") }) }}, Gap: ui.GapXS, Align: ui.AlignCenter,
		Children: ui.Nodes(ui.Icon{Common: ui.Common{Tone: ui.ToneWarning}, Name: "activity"}, ui.Text{Spans: []ui.Span{{T: strconv.Itoa(n), S: "warning"}}})}
}

// modelEffort is a subagent's model chip: its model and, when reported,
// its reasoning effort.
func modelEffort(s *agent.Subagent) string {
	return joinNonEmpty(" · ", strings.TrimPrefix(s.Model, "claude-"), string(s.Effort))
}

func shortModel(m string) string {
	m = strings.TrimPrefix(m, "custom:")
	m = strings.TrimSuffix(m, "-0")
	m = strings.TrimSpace(m)
	if i := strings.IndexByte(m, 47); i > 0 { m = m[i+1:] }
	return firstNonEmpty(strings.TrimPrefix(m, "claude-"), "default model")
}

func (a *app) layerRegion() tern.Nodes {
	var layer tern.Nodes
	if a.complete.open() && a.menu == nil {
		layer = append(layer, a.completionNode())
	}
	if r := a.planRequestLocked(); r != nil && a.menu == nil {
		layer = append(layer, a.planOverlay(r))
	}
	if a.showHotkeys && a.menu == nil {
		if ov := a.hotkeysOverlay(); ov != nil {
			layer = append(layer, ov)
		}
	}
	if a.showContext && a.menu == nil {
		layer = append(layer, a.contextNode())
	}
	if a.review != nil && a.menu == nil {
		if ov := a.reviewOverlay(); ov != nil {
			layer = append(layer, ov)
		}
	}
	if a.prefs != nil {
		layer = append(layer, a.prefsNode())
	}
	if a.menu != nil {
		layer = append(layer, a.pickerNode())
	}
	for _, t := range a.toasts {
		tone := ui.ToneInfo
		switch t.level {
		case "error":
			tone = ui.ToneError
		case "warning":
			tone = ui.ToneWarning
		case "success":
			tone = ui.ToneSuccess
		}
		layer = append(layer, ui.Toast{Common: ui.Common{Key: fmt.Sprint("t", t.id), Tone: tone}, Text: t.text})
	}
	if len(layer) == 0 {
		return nil
	}
	return layer
}

func permissionTitle(name string, r *agent.PermissionRequest, cwd string) string {
	if r.Title != "" && r.Title != r.ToolName {
		return r.Title
	}
	switch r.Kind {
	case agent.PermissionCommand:
		return "Allow " + name + " to run this command?"
	case agent.PermissionFileChange:
		return "Allow " + name + " to change files?"
	case agent.PermissionGrant:
		return "Allow " + name + " extra access?"
	}
	if diff, path := requestDiff(r, cwd); diff != "" {
		return "Allow " + name + " to edit " + firstNonEmpty(path, "files") + "?"
	}
	return "Allow " + name + " to use " + r.ToolName + "?"
}

// requestDiff is the change an edit permission would make.
func requestDiff(r *agent.PermissionRequest, cwd string) (string, string) {
	if len(r.Changes) > 0 {
		return editDiff(r.Changes, nil), relPath(r.Changes[0].Path, cwd)
	}
	switch r.ToolName {
	case "Edit", "MultiEdit", "Write", "NotebookEdit":
		l := lookOf(&agent.ToolCall{Name: r.ToolName, Kind: agent.ToolEdit, Input: r.Input}, cwd)
		return l.Diff, l.Target
	}
	return "", ""
}

// fileRows draws a search's file list as linked paths, as omp's tool.files
// does; nil when the output isn't a list of existing files.
func (a *app) fileRows(look toolLook) tern.Element {
	if !look.Listing || strings.TrimSpace(look.Output) == "" {
		return nil
	}
	lines := splitLines(strings.TrimSpace(look.Output))
	if len(lines) > 200 {
		return nil
	}
	var rows []tern.Element
	for i, l := range lines {
		l = strings.TrimSpace(l)
		abs, ok := a.existingPath(l)
		if !ok {
			return nil
		}
		if i < 20 {
			rows = append(rows, ui.Text{Common: ui.Common{Key: fmt.Sprint("f", i), Href: "file://" + abs},
				Spans: []ui.Span{{T: relPath(abs, a.cwd), S: "path", Href: "file://" + abs}}})
		}
	}
	if n := len(lines) - len(rows); n > 0 {
		rows = append(rows, ui.Text{Common: ui.Common{Key: "more"}, Spans: []ui.Span{{T: fmt.Sprintf("… %d more", n), S: "muted"}}})
	}
	return ui.Col{Common: ui.Common{Key: "files", Role: "omp.tool.files"}, Gap: ui.GapNone, Children: rows}
}

// queueNode lists messages waiting for the running turn, as omp's queue
// strip: Edit pulls one back into the composer, the x drops it.
func (a *app) queueNode() tern.Element {
	var ids []string
	for _, id := range a.order {
		if a.queued[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var rows []tern.Element
	for i, id := range ids {
		e := a.entries[id]
		if e == nil {
			continue
		}
		it := e.item
		kids := []tern.Element{
			ui.Icon{Common: ui.Common{Key: "icon"}, Name: "corner-down-right"},
			ui.Text{Common: ui.Common{Key: "text", Grow: 1}, Text: strings.Join(strings.Fields(it.Text), " "), Truncate: "end", Wrap: "none"},
		}
		if i == 0 && len(ids) > 1 {
			kids = append(kids, ui.Badge{Common: ui.Common{Key: "count", Role: "omp.queue.count"}, Text: fmt.Sprint(len(ids))})
		}
		kids = append(kids,
			ui.Row{Common: ui.Common{Key: "edit", Role: "omp.queue.edit", Title: "Edit: cancel it and put it back in the composer",
				OnClick: func(*tern.Action) {
					a.locked(func() {
						a.cancelQueuedLocked(it.ID, func() {
							if len(a.composer.text) == 0 {
								a.composer.set(it.Text)
							}
						})
					})
				}}, Gap: ui.GapXS, Align: ui.AlignCenter, Children: ui.Nodes(ui.Text{Text: "Edit"})},
			ui.Row{Common: ui.Common{Key: "drop", Role: "omp.queue.edit", Title: "Remove from the queue",
				OnClick: func(*tern.Action) { a.locked(func() { a.cancelQueuedLocked(it.ID, nil) }) }}, Children: ui.Nodes(ui.Text{Text: "×"})},
		)
		rows = append(rows, ui.Row{Common: ui.Common{Key: "q" + entryKey(id), Role: "omp.queue.item", Title: "Runs after the current turn"},
			Align: ui.AlignCenter, Gap: ui.GapSM, Children: kids})
	}
	return ui.Col{Common: ui.Common{Key: "queue", Role: "omp.queue"}, Gap: ui.GapXS, Children: rows}
}

func isGroupableRead(it agent.Item) bool {
	return it.Kind == agent.ItemToolCall && it.Tool != nil && it.Tool.Kind == agent.ToolRead &&
		it.Status == agent.ItemDone && !it.Tool.IsError
}

// readGroupNode folds consecutive reads into one inline step, as omp does:
// "Read 3 files", each file a linked row with its size.
func (a *app) readGroupNode(ids []string) tern.Element {
	// Rebuilt only when a member changes, like single entries.
	var sig strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&sig, "%s:%d,", id, a.entries[id].ver)
	}
	fmt.Fprint(&sig, a.expandAll)
	if c, ok := a.readGroups[ids[0]]; ok && c.sig == sig.String() {
		return c.node
	}
	node := a.buildReadGroup(ids)
	a.readGroups[ids[0]] = cachedNode{sig: sig.String(), node: node}
	return node
}

// cachedNode is a built node and what it was built from.
type cachedNode struct {
	sig  string
	node tern.Element
}

func (a *app) buildReadGroup(ids []string) tern.Element {
	var rows []tern.Element
	var took time.Duration
	for i, id := range ids {
		it := a.entries[id].item
		look := lookOf(it.Tool, a.cwd)
		took += it.Tool.Duration
		spans := []ui.Span{{T: look.Target, S: "path"}}
		if abs, ok := a.existingPath(look.Target); ok {
			spans[0].Href = "file://" + abs
		}
		if len(look.Meta) > 0 {
			spans = append(spans, ui.Span{T: "  " + strings.Join(look.Meta, " · "), S: "muted"})
		}
		rows = append(rows, ui.Text{Common: ui.Common{Key: fmt.Sprint("f", i)}, Spans: spans})
	}
	collapsed := !a.expandAll
	t := ui.Tool{CommonWithoutTitle: ui.CommonWithoutTitle{Key: "reads" + entryKey(ids[0]), Role: "omp.tool.read"},
		Name: "read", Title: ui.T("Read"), Target: ui.T(plural(len(ids), "file")), TargetKind: ui.TargetText,
		Status: ui.Done, Frame: ui.FrameInline, Collapsible: true, Collapsed: &collapsed, Children: rows}
	if took > 0 {
		t.Took = ms(float64(took.Milliseconds()))
	}
	return t
}

// todoNode shows a todo-list update inline: "Todo 3/7" over the checklist
// it set.
func (a *app) todoNode(key string, it agent.Item) tern.Element {
	steps := a.planAt[it.ID]
	if len(steps) == 0 {
		return nil
	}
	done := 0
	for _, s := range steps {
		if s.Status == agent.StepCompleted {
			done++
		}
	}
	collapsed := !a.expandAll
	return ui.Tool{CommonWithoutTitle: ui.CommonWithoutTitle{Key: key, Role: "omp.tool.todo"},
		Name: "todo", Title: ui.T("Todo"), Target: ui.T(fmt.Sprintf("%d/%d", done, len(steps))), TargetKind: ui.TargetText,
		Status: runState(it.Status, it.Tool.IsError), Frame: ui.FrameInline, Collapsible: true, Collapsed: &collapsed,
		Children: ui.Nodes(ui.Checklist{Common: ui.Common{Key: "list"}, Mode: ui.ChecklistFull, Phases: []ui.Phase{{ID: "todo", Items: todos(steps)}}})}
}

func todos(steps []agent.PlanStep) []ui.Todo {
	var items []ui.Todo
	for i, s := range steps {
		state := ui.TodoPending
		switch s.Status {
		case agent.StepCompleted:
			state = ui.TodoDone
		case agent.StepInProgress:
			state = ui.TodoActive
		}
		items = append(items, ui.Todo{ID: firstNonEmpty(s.ID, strconv.Itoa(i)), Text: ui.T(s.Text), Status: state})
	}
	return items
}

// withMark draws a transcript node marked for the rewind.
func withMark(el tern.Element, m ui.Mark) tern.Element {
	if m == "" {
		return el
	}
	switch n := el.(type) {
	case ui.Card:
		n.Mark = m
		return n
	case ui.Col:
		n.Mark = m
		return n
	}
	return el
}


func modelBrandIcon(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "claude") || strings.Contains(m, "anthropic"):
		return "provider-anthropic"
	case strings.Contains(m, "gpt") || strings.Contains(m, "openai") || strings.Contains(m, "codex") ||
		strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") || strings.HasPrefix(m, "o4"):
		return "provider-openai"
	case strings.Contains(m, "gemini") || strings.Contains(m, "google"):
		return "provider-gemini"
	case strings.Contains(m, "deepseek"):
		return "provider-deepseek"
	case strings.Contains(m, "kimi") || strings.Contains(m, "moonshot"):
		return "provider-kimi-code"
	case strings.Contains(m, "qwen"):
		return "provider-qwen-portal"
	case strings.Contains(m, "grok") || strings.Contains(m, "xai"):
		return "provider-xai"
	case strings.Contains(m, "glm") || strings.Contains(m, "zhipu"):
		return "provider-zhipu-coding-plan"
	case strings.Contains(m, "minimax"):
		return "provider-minimax"
	case strings.Contains(m, "muse") || strings.Contains(m, "llama") || strings.Contains(m, "meta"):
		return "provider-meta"
	default:
		return "model"
	}
}

func isGroupableShell(it agent.Item) bool {
	return it.Kind == agent.ItemToolCall && it.Tool != nil &&
		it.Tool.Kind == agent.ToolShell &&
		it.Status == agent.ItemDone && !it.Tool.IsError
}

func (a *app) shellGroupNode(ids []string) tern.Element {
	var sig strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&sig, "%s:%d,", id, a.entries[id].ver)
	}
	fmt.Fprint(&sig, a.expandAll)
	if c, ok := a.shellGroups[ids[0]]; ok && c.sig == sig.String() {
		return c.node
	}
	node := a.buildShellGroup(ids)
	a.shellGroups[ids[0]] = cachedNode{sig: sig.String(), node: node}
	return node
}

func (a *app) buildShellGroup(ids []string) tern.Element {
	var kids []tern.Element
	var took time.Duration
	for _, id := range ids {
		e := a.entries[id]
		if e.item.Tool != nil {
			took += e.item.Tool.Duration
		}
		if e.node != nil {
			kids = append(kids, e.node)
		}
	}
	collapsed := !a.expandAll
	t := ui.Tool{
		CommonWithoutTitle: ui.CommonWithoutTitle{Key: "shells" + entryKey(ids[0]), Role: "omp.tool.bash"},
		Name:               "bash",
		Title:              ui.T("Ran"),
		Target:             ui.T(plural(len(ids), "command")),
		TargetKind:         ui.TargetText,
		Status:             ui.Done,
		Frame:              ui.FrameInline,
		Collapsible:        true,
		Collapsed:          &collapsed,
		Children:           kids,
	}
	if took > 0 {
		t.Took = ms(float64(took.Milliseconds()))
	}
	return t
}


func welcomeLogoIcon(name string) string {
	if strings.EqualFold(name, "pi") {
		return "pi-mark"
	}
	return "app-" + strings.ToLower(name)
}

type stepCategory int

const (
	stepOther stepCategory = iota
	stepSearch
	stepRead
	stepEdit
	stepShell
)

func isGroupableStep(it agent.Item) bool {
	if it.Kind == agent.ItemReasoning {
		return false
	}
	if it.Kind != agent.ItemToolCall || it.Tool == nil {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(it.Tool.Name))
	if name == "todowrite" || name == "todo_write" || name == "todo" || name == "update_plan" || name == "update_topic" {
		return false
	}
	return true
}

func classifyStep(tc *agent.ToolCall) stepCategory {
	if tc == nil {
		return stepOther
	}
	switch tc.Kind {
	case agent.ToolSearch, agent.ToolWeb:
		return stepSearch
	case agent.ToolRead:
		return stepRead
	case agent.ToolEdit:
		return stepEdit
	case agent.ToolShell:
		return stepShell
	}
	name := strings.ToLower(tc.Name)
	switch {
	case strings.Contains(name, "search") || strings.Contains(name, "grep") || strings.Contains(name, "glob") || strings.Contains(name, "find") || strings.Contains(name, "query") || strings.Contains(name, "lookup"):
		return stepSearch
	case strings.Contains(name, "read") || strings.Contains(name, "list") || strings.Contains(name, "stat") || strings.Contains(name, "view") || strings.Contains(name, "get") || strings.Contains(name, "fetch") || strings.Contains(name, "inspect") || strings.Contains(name, "check"):
		return stepRead
	case strings.Contains(name, "edit") || strings.Contains(name, "write") || strings.Contains(name, "patch") || strings.Contains(name, "create") || strings.Contains(name, "delete") || strings.Contains(name, "replace") || strings.Contains(name, "update"):
		return stepEdit
	case strings.Contains(name, "bash") || strings.Contains(name, "shell") || strings.Contains(name, "exec") || strings.Contains(name, "run") || strings.Contains(name, "cmd") || strings.Contains(name, "code"):
		return stepShell
	}
	return stepOther
}

func (a *app) stepGroupNode(ids []string) tern.Element {
	var sig strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&sig, "%s:%d,", id, a.entries[id].ver)
	}
	fmt.Fprintf(&sig, "%v:%v", a.expandAll, a.showThinking)
	if c, ok := a.shellGroups[ids[0]]; ok && c.sig == sig.String() {
		return c.node
	}
	node := a.buildStepGroup(ids)
	a.shellGroups[ids[0]] = cachedNode{sig: sig.String(), node: node}
	return node
}

func (a *app) buildStepGroup(ids []string) tern.Element {
	var kids []tern.Element
	var took time.Duration
	var nShell, nSearch, nRead, nEdit, nOther, nTools int
	var hasRunning, hasError bool
	var activeCat stepCategory = stepOther
	hasActive := false
	var lastTool *agent.ToolCall

	for _, id := range ids {
		e := a.entries[id]
		if e == nil {
			continue
		}
		if e.node != nil {
			kids = append(kids, e.node)
		}
		if e.item.Kind == agent.ItemReasoning {
			if e.item.Status == agent.ItemRunning {
				hasRunning = true
			}
			continue
		}
		tc := e.item.Tool
		if tc == nil {
			continue
		}
		nTools++
		lastTool = tc
		took += tc.Duration
		cat := classifyStep(tc)
		switch cat {
		case stepShell:
			nShell++
		case stepSearch:
			nSearch++
		case stepRead:
			nRead++
		case stepEdit:
			nEdit++
		default:
			nOther++
		}
		if e.item.Status == agent.ItemRunning {
			hasRunning = true
			activeCat = cat
			hasActive = true
		}
		if tc.IsError || e.item.Status == agent.ItemFailed {
			hasError = true
		}
	}

	var title, target, iconName string
	status := ui.Done
	if hasRunning {
		status = ui.Running
		if !hasActive && lastTool != nil {
			activeCat = classifyStep(lastTool)
		}
		switch activeCat {
		case stepSearch:
			title, iconName = "Searching…", "search"
		case stepRead:
			title, iconName = "Reading…", "read"
		case stepEdit:
			title, iconName = "Editing…", "edit"
		case stepShell:
			title, iconName = "Running…", "bash"
		default:
			title, iconName = "Working…", "plug"
		}
		if nTools > 1 {
			title = fmt.Sprintf("%s (%s)", title, plural(nTools, "step"))
		}
	} else {
		if hasError {
			status = runState(agent.ItemFailed, true)
		}
		switch {
		case nSearch > 0 && nShell == 0 && nRead == 0 && nEdit == 0 && nOther == 0:
			iconName = "search"
			title = "Ran " + plural(nSearch, "search")
		case nRead > 0 && nShell == 0 && nSearch == 0 && nEdit == 0 && nOther == 0:
			iconName = "read"
			title = "Read " + plural(nRead, "file")
		case nEdit > 0 && nShell == 0 && nSearch == 0 && nRead == 0 && nOther == 0:
			iconName = "edit"
			title = "Edited " + plural(nEdit, "file")
		case nShell > 0 && nSearch == 0 && nRead == 0 && nEdit == 0 && nOther == 0:
			iconName = "bash"
			title = "Ran " + plural(nShell, "command")
		case nOther > 0 && nShell == 0 && nSearch == 0 && nRead == 0 && nEdit == 0:
			iconName = "plug"
			title = "Used " + plural(nOther, "tool")
		case nShell == 0 && nEdit == 0 && nOther == 0:
			iconName = "search"
			var parts []string
			if nRead > 0 {
				parts = append(parts, plural(nRead, "file"))
			}
			if nSearch > 0 {
				parts = append(parts, plural(nSearch, "search"))
			}
			title = "Explored " + strings.Join(parts, ", ")
		default:
			iconName = "bash"
			var parts []string
			if nShell > 0 {
				parts = append(parts, plural(nShell, "command"))
			}
			if nSearch > 0 {
				parts = append(parts, plural(nSearch, "search"))
			}
			if nRead > 0 {
				parts = append(parts, "read "+plural(nRead, "file"))
			}
			if nEdit > 0 {
				parts = append(parts, "edited "+plural(nEdit, "file"))
			}
			if nOther > 0 {
				parts = append(parts, plural(nOther, "tool"))
			}
			if len(parts) > 0 {
				title = "Ran " + strings.Join(parts, ", ")
			} else {
				title = "Completed steps"
			}
		}
	}

	collapsed := !a.expandAll
	t := ui.Tool{
		CommonWithoutTitle: ui.CommonWithoutTitle{Key: "steps" + entryKey(ids[0]), Role: "agent.step-group"},
		Name:               iconName,
		Title:              ui.T(title),
		Target:             ui.T(target),
		TargetKind:         ui.TargetText,
		Status:             status,
		Frame:              ui.FrameInline,
		Collapsible:        true,
		Collapsed:          &collapsed,
		Children:           kids,
	}
	if !hasRunning && took > 0 {
		t.Took = ms(float64(took.Milliseconds()))
	}
	return t
}

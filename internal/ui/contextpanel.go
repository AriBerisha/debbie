package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"debbie/internal/agent"
	"debbie/internal/setup"
)

// /context (SPEC §11.1): the context size of the model in use and when the
// conversation is compacted by itself, on one screen. Two sliders: the
// size, its stops round sizes up to what the server takes per request,
// which is marked as recommended; and the auto-compaction point, whose
// stops follow the size chosen. ↑ ↓ or Tab move between them, ← → choose,
// Enter saves both for the model, s keeps them to this session, and Esc
// leaves them as they are.

// contextSetup is what /context shows and changes, for either UI.
type contextSetup struct {
	provider, model string
	used            int // the conversation's size now, in tokens
	window          int // the context size in effect; 0 when unknown
	autoCompact     int // the auto-compaction setting in effect (ChatOptions.AutoCompact)

	report  setup.ContextReport
	loading bool   // the server is being asked
	err     string // why the server didn't say

	size, auto *effortSlider
	focus      int  // 0 the size, 1 the auto-compaction
	sizeMoved  bool // the user moved the size's knob
	autoMoved  bool // and the auto-compaction's
}

func newContextSetup(opts *ChatOptions) *contextSetup {
	c := &contextSetup{provider: opts.Status.Provider, model: opts.Status.Model,
		window: opts.Status.ContextWindow, autoCompact: opts.AutoCompact}
	if opts.Session != nil {
		c.used = opts.Session.Size()
	}
	c.build()
	return c
}

// chosenSize and chosenAuto are what the knobs are on.
func (c *contextSetup) chosenSize() int { return c.size.stops[c.size.pos].tokens }
func (c *contextSetup) chosenAuto() int { return c.auto.stops[c.auto.pos].tokens }

// learned takes the server's answer and puts the sliders together again,
// the knobs where the user left them; a size knob the user hasn't moved
// goes to the recommended size when none was set.
func (c *contextSetup) learned(r setup.ContextReport, err error) {
	c.loading, c.report = false, r
	if err != nil && r.PerRequest == 0 && r.Trained == 0 {
		c.err = err.Error()
	}
	c.build()
}

// build makes the sliders from what is known.
func (c *contextSetup) build() {
	rec := setup.RecommendedContext(c.report, c.window)
	keep := c.window
	if c.sizeMoved {
		keep = c.chosenSize()
	} else if keep == 0 {
		keep = rec
	}
	sizes := setup.ContextChoices(c.report, c.window)
	stops := make([]effortStop, len(sizes))
	pos, now := -1, -1
	for i, n := range sizes {
		var about []string
		switch {
		case n == c.report.PerRequest:
			about = append(about, "what the server takes per request · recommended")
		case n == rec:
			about = append(about, "recommended")
		}
		if n == c.report.Trained && n != c.report.PerRequest {
			about = append(about, "what the model was trained for")
		}
		if c.report.PerRequest > 0 && n > c.report.PerRequest {
			about = append(about, "more than the server takes: requests would fail")
		}
		if n == c.window {
			about = append(about, "as it is now")
			now = i
		}
		stops[i] = effortStop{name: kTokens(n), about: joinAbout(about), heat: 1 + i*3/max(1, len(sizes)-1), tokens: n}
		if n == keep {
			pos = i
		}
	}
	if pos < 0 {
		pos = len(stops) - 1
		for i, st := range stops {
			if st.tokens == rec {
				pos = i
			}
		}
	}
	// Two sizes that round to the same words are told apart: a 1M set by
	// hand next to a server's 1,048,576 reads 1M and 1.05M.
	for i := 1; i < len(stops); i++ {
		if stops[i].name == stops[i-1].name {
			stops[i-1].name, stops[i].name = exactTokens(stops[i-1].tokens), exactTokens(stops[i].tokens)
		}
	}
	nowName := "unknown"
	if c.window > 0 {
		nowName = kTokens(c.window)
	}
	c.size = &effortSlider{title: "Context size", stops: stops, pos: pos, now: now, nowName: nowName, bare: true}
	c.buildAuto(0)
	c.focusOn(c.focus)
}

// exactTokens is kTokens with the digits that tell two close sizes apart:
// 1.05M, 262.1k.
func exactTokens(n int) string {
	trim := func(s string) string { return strings.TrimSuffix(strings.TrimRight(s, "0"), ".") }
	switch {
	case n >= 1_000_000:
		return trim(fmt.Sprintf("%.2f", float64(n)/1_000_000)) + "M"
	case n >= 10000:
		return trim(fmt.Sprintf("%.1f", float64(n)/1000)) + "k"
	}
	return kTokens(n)
}

// buildAuto makes the auto-compaction slider for the size chosen. from is
// the size it was made for before, 0 at first: the knob then goes on the
// setting in effect. Afterwards it follows the size: to the recommended
// point, or, once the user moved it, to the same share of the context;
// off stays off.
func (c *contextSetup) buildAuto(from int) {
	w := c.chosenSize()
	want := roundTokens(agent.AutoCompactAt(c.autoCompact, w))
	if c.auto != nil && from > 0 {
		switch was := c.chosenAuto(); {
		case was == 0:
			want = 0
		case c.autoMoved:
			want = int(int64(was) * int64(w) / int64(from))
		case w != c.window:
			want = agent.RecommendedAutoCompact(w)
		}
	}
	current := 0
	if w == c.window {
		current = roundTokens(agent.AutoCompactAt(c.autoCompact, w))
	}
	stops := autoCompactStops(w, current, agent.AutoCompactAt(agent.DefaultAutoCompact, w), agent.RecommendedAutoCompact(w))
	pos, now := 0, -1 // the first stop is never
	for i, st := range stops {
		if st.tokens == current && current > 0 {
			now = i
		}
		if want > 0 && st.tokens > 0 && (pos == 0 || abs(st.tokens-want) < abs(stops[pos].tokens-want)) {
			pos = i // the stop nearest to want
		}
	}
	nowName := "off"
	if at := agent.AutoCompactAt(c.autoCompact, c.window); at > 0 {
		nowName = "at " + kTokens(at)
	}
	c.auto = &effortSlider{title: "Compact by itself", stops: stops, pos: pos, now: now, nowName: nowName, bare: true}
}

// focusOn gives the keys to a slider: 0 the size, 1 the auto-compaction.
func (c *contextSetup) focusOn(i int) {
	c.focus = max(0, min(1, i))
	c.size.blur, c.auto.blur = c.focus != 0, c.focus != 1
}

// key applies a key press: it reports whether the user is done, and if
// so whether to apply the choice (ok) and save it (save).
func (c *contextSetup) key(p keyPress) (done, ok, save bool) {
	switch {
	case p.k == keyUp, p.k == keyBackTab:
		c.focusOn(c.focus - 1)
		return false, false, false
	case p.k == keyDown, p.k == keyTab:
		c.focusOn(c.focus + 1)
		return false, false, false
	}
	s := c.size
	if c.focus == 1 {
		s = c.auto
	}
	before := s.pos
	done, ok, save = s.key(p)
	if done {
		return true, ok, save
	}
	if s.pos != before {
		if c.focus == 0 {
			from := s.stops[before].tokens
			c.sizeMoved = true
			c.buildAuto(from)
			c.focusOn(0)
		} else {
			c.autoMoved = true
		}
	}
	return false, false, false
}

// header is what /context says above the sliders: the model, how much of
// its context the conversation takes, and what the server says.
func (c *contextSetup) header(t Terminal, frame, width int) [][]span {
	var rows [][]span
	title := []span{plain(" "), styled("Context", look{bold: true}), grayed(" · " + c.model + " on " + c.provider)}
	rows = append(rows, title)
	label := func(s string) span { return grayed(fmt.Sprintf(" %-11s ", s)) }
	use := kTokens(c.used) + " tokens"
	if w := c.chosenSize(); w > 0 {
		use = fmt.Sprintf("%s of %s tokens (%d%%)", kTokens(c.used), kTokens(w), c.used*100/w)
	}
	rows = append(rows, []span{label("in use"), plain(use)})
	return append(rows, c.serverRows(frame, width)...)
}

// serverRows say what the server said about the model's context, or that
// it is being asked.
func (c *contextSetup) serverRows(frame, width int) [][]span {
	label := func(s string) span { return grayed(fmt.Sprintf(" %-11s ", s)) }
	server := []span{label("the server")}
	switch {
	case c.loading:
		server = append(server, styled(spinnerFrames[frame%len(spinnerFrames)]+" ", look{fg: inkCyan, bold: true}), grayed("asking it…"))
	case c.report.PerRequest > 0:
		detail := c.report.Source
		if c.report.Slots > 1 {
			detail += fmt.Sprintf(", %d slots", c.report.Slots)
		}
		server = append(server, plain(kTokens(c.report.PerRequest)+" per request"), grayed(" ("+detail+")"))
		if c.report.Trained > 0 {
			server = append(server, grayed(" · trained for "+kTokens(c.report.Trained)))
		}
	case c.report.Trained > 0:
		server = append(server, plain("trained for "+kTokens(c.report.Trained)), grayed(" · doesn't say what it takes per request"))
	case c.err != "":
		server = append(server, inked("didn't say: "+c.err, inkYellow))
	default:
		server = append(server, grayed("doesn't say how much context the model has"))
	}
	return wrap(server, width, nil, []span{plain(strings.Repeat(" ", 13))})
}

const contextHints = "↑ ↓ switch · ← → choose · Enter save for this model · s this session only · Esc cancel"

// applyContext puts the sizes chosen into effect, saved for the model when
// save is set, and says what happened.
func (c *chat) applyContext(cs *contextSetup, save bool) []span {
	size, auto := cs.chosenSize(), cs.chosenAuto()
	c.opts.Status.ContextWindow, c.opts.AutoCompact = size, auto
	what := "no auto-compaction"
	if at := agent.AutoCompactAt(auto, size); at > 0 {
		what = "compacts at " + kTokens(at)
	}
	line := []span{plain("Context: " + kTokens(size) + " tokens · " + what)}
	switch {
	case !save:
		line = append(line, grayed(", for this session"))
	case c.opts.Providers == nil:
		line = append(line, grayed(", for this session (there is no config file to save it in)"))
	default:
		if err := c.opts.Providers.SetContext(cs.provider, cs.model, size, &auto); err != nil {
			line = append(line, inked(", for this session; not saved: "+err.Error(), inkYellow))
		} else {
			line = append(line, grayed(", saved for "+cs.model+" on "+cs.provider))
		}
	}
	return line
}

// contextArgs runs /context with arguments, for either UI: a size, and
// after it, when the conversation is compacted by itself (tokens, on or
// off). It saves them for the model and returns what to tell the user.
func (c *chat) contextArgs(arg string) (string, bool) {
	fields := strings.Fields(arg)
	if len(fields) > 2 {
		return "Give a context size, and when to compact: /context 128k 100k", false
	}
	size, ok := setup.ParseContext(fields[0])
	if !ok {
		return fmt.Sprintf("%q isn't a context size: give tokens such as 131072, 128k or 1m", fields[0]), false
	}
	cs := newContextSetup(&c.opts)
	cs.size = &effortSlider{stops: []effortStop{{tokens: size}}}
	auto := c.opts.AutoCompact
	if len(fields) == 2 {
		if auto, ok = setup.ParseTokens(fields[1]); !ok {
			return "Give when to compact as tokens such as 100k, or on or off.", false
		}
	}
	cs.auto = &effortSlider{stops: []effortStop{{tokens: auto}}}
	return spansText(c.applyContext(cs, true)) + ".", true
}

// The fullscreen UI.

// contextPanel is /context's screen.
type contextPanel struct {
	cs     *contextSetup
	cancel context.CancelFunc // stops asking the server
}

func (f *fullscreen) contextCommand(arg string) {
	if arg != "" {
		msg, ok := f.chat.contextArgs(arg)
		k := ink{}
		if !ok {
			k = inkYellow
		}
		f.say(msg, k)
		return
	}
	p := &contextPanel{cs: newContextSetup(&f.opts)}
	f.openPanel(p)
	if f.opts.ServerContext == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	p.cancel, p.cs.loading = cancel, true
	go func() {
		r, err := f.opts.ServerContext(ctx)
		f.post(func() {
			cancel()
			if f.panel == p {
				p.cs.learned(r, err)
			}
		})
	}()
}

func (p *contextPanel) rows(f *fullscreen, width int) [][]span {
	rows := [][]span{rule(width)}
	rows = append(rows, p.cs.header(f.term, f.frame, width)...)
	rows = append(rows, nil)
	rows = append(rows, p.cs.size.rows(f.term, f.frame, width)...)
	rows = append(rows, nil)
	rows = append(rows, p.cs.auto.rows(f.term, f.frame, width)...)
	hints := fitHint(width-3, contextHints, "↑↓ · ← → · Enter save · s session · Esc", "↑↓ ← → · Enter · s · Esc")
	rows = append(rows, []span{plain("  "), grayed(hints)})
	for i := range rows {
		rows[i] = cut(rows[i], width)
	}
	return rows
}

func (p *contextPanel) key(f *fullscreen, k keyPress) bool {
	done, ok, save := p.cs.key(k)
	if !done {
		return false
	}
	if p.cancel != nil {
		p.cancel()
	}
	if !ok {
		f.say("The context stays as it was.", inkGray)
		return true
	}
	f.tr.add(&noteBlock{spans: f.chat.applyContext(p.cs, save)})
	f.refreshBanner()
	f.scroll = 0
	return true
}

func (p *contextPanel) click(f *fullscreen, row int) bool { return false }

// Line mode.

// contextCommand runs /context in line mode: with a keyboard, it asks the
// server, says what it learned and shows the two sliders one after the
// other; without one, it says how things are.
func (c *chat) contextCommand(arg string) (quit bool) {
	if arg != "" {
		msg, ok := c.contextArgs(arg)
		if ok {
			c.r.println(msg)
		} else {
			c.r.println(c.st.yellow(msg))
		}
		return false
	}
	cs := newContextSetup(&c.opts)
	if c.opts.ServerContext != nil {
		ctx, stop := c.Interruptible()
		c.r.startSpinner("asking " + cs.provider + " about the context")
		tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		r, err := c.opts.ServerContext(tctx)
		cancel()
		c.r.stopSpinner()
		stop()
		cs.learned(r, err)
	}
	for _, row := range cs.header(c.term, 0, c.term.columns()) {
		c.r.println(encodeSpans(row, c.term))
	}
	if !c.boxed() || c.openKeys == nil || c.term.columns() < minSliderColumns {
		c.r.println(c.st.gray("/context <size> [compact-at] sets them, such as /context 128k 100k or /context 128k off."))
		return false
	}
	kb, err := c.openKeys(inputOptions{})
	if err != nil {
		return false
	}
	defer kb.close()
	cs.size.bare = false
	_, ok, _, quit := c.pickEffort(cs.size, kb)
	if quit || !ok {
		if !quit {
			c.r.println(c.st.gray("The context stays as it was."))
		}
		return quit
	}
	if from := cs.window; cs.chosenSize() != from {
		cs.sizeMoved = true
		cs.buildAuto(max(from, 1))
	}
	cs.auto.bare = false
	_, ok, save, quit := c.pickEffort(cs.auto, kb)
	if quit || !ok {
		if !quit {
			c.r.println(c.st.gray("The context stays as it was."))
		}
		return quit
	}
	c.r.println(encodeSpans(c.applyContext(cs, save), c.term))
	return false
}

// fitHint is the first of the hints, longest first, that fits in room
// columns; the last one, clipped, when none does.
func fitHint(room int, hints ...string) string {
	for _, h := range hints {
		if textWidth(h) <= room {
			return h
		}
	}
	return clip(hints[len(hints)-1], max(0, room))
}

package ui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"debbie/internal/effort"
	"debbie/internal/provider"
	"debbie/internal/setup"
)

// /provider workers alone picks what agents run on, a step at a time: the
// provider, or the conversation's own; then one of the models its server
// lists; then that model's context size and how hard the agents reason, on
// two sliders. In the fullscreen UI Esc goes back a step, and Enter on the
// sliders saves the whole choice at once. With arguments the command sets
// them in one line (workersCommand).

// workersQuestion asks the first step's question.
const workersQuestion = "Agents run on which provider?"

// workersOwn is the choice that isn't a provider: whatever the conversation
// runs on, as it changes.
const workersOwn = "The conversation's own provider and model"

// workersNow says what agents run on and how hard they reason, in a few
// words.
func workersNow(m *setup.Manager) string {
	level := "the conversation's effort, at most medium"
	if e := m.Config.Subagents.Effort; e != "" {
		level = "effort " + e
	}
	return workersOn(m) + ", at " + level
}

// workersOn says what agents run on: the provider, the model and, when one
// is set for the model, its context size.
func workersOn(m *setup.Manager) string {
	sc := m.Config.Subagents
	on, model := "the conversation's provider", sc.Model
	if p := m.Config.Providers[sc.Provider]; p != nil {
		on = sc.Provider
		if model == "" {
			model = p.Model
		}
		if model != "" {
			on += " · " + model
		}
		if n := p.KeptContext(model); n > 0 {
			on += " · " + kTokens(n) + " context"
		}
	} else if model != "" {
		on += " · " + model
	}
	return on
}

// workerProviders lists what the first step offers: the providers, by
// name, then the conversation's own. def is the one agents run on now.
func workerProviders(m *setup.Manager, active string) (names []string, options []setup.Option, def int) {
	cfg := m.Config
	names = providerNames(cfg)
	sc := cfg.Subagents
	def = len(names)
	for i, name := range names {
		detail := providerDetail(cfg, name, active)
		if name == sc.Provider {
			detail += " · agents now"
			def = i
		}
		options = append(options, setup.Option{Label: name, Detail: detail, Key: name})
	}
	own := setup.Option{Label: workersOwn, Detail: "follows /provider use and /model"}
	if sc.Provider == "" && sc.Model == "" {
		own.Detail += " · agents now"
	}
	return names, append(options, own), def
}

// workerModels says which of a provider's models agents run on now, "" when
// they run elsewhere, and which is the provider's own.
func workerModels(m *setup.Manager, name string) (now, own string) {
	if p := m.Config.Providers[name]; p != nil {
		own = p.Model
	}
	if sc := m.Config.Subagents; sc.Provider == name {
		if now = sc.Model; now == "" {
			now = own
		}
	}
	return now, own
}

// offeredModels are the models the second step lists: the server's, or,
// when it lists none, the provider's own, to have one to choose.
func offeredModels(models []provider.ModelInfo, own string) []provider.ModelInfo {
	if len(models) == 0 && own != "" {
		return []provider.ModelInfo{{ID: own}}
	}
	return models
}

// workerSetup is the last step: the context size of the model chosen and
// the agents' effort, each on a slider. For the conversation's own there is
// no size to set: the conversation's applies.
type workerSetup struct {
	provider, model string         // "" and "": the conversation's own
	level           effort.Level   // the agents' effort as the config has it
	levels          []effort.Level // the levels the model takes; nil when unknown
	cs              *contextSetup  // the model's context size; nil for the conversation's own
	effort          *effortSlider
	focus           int  // the slider with the keys: the size first, when there is one
	effortMoved     bool // the user moved the effort's knob
}

func newWorkerSetup(m *setup.Manager, name, model string) *workerSetup {
	level, _ := effort.Parse(m.Config.Subagents.Effort)
	w := &workerSetup{provider: name, model: model, level: level}
	if p := m.Config.Providers[name]; p != nil {
		if model == "" {
			w.model = p.Model
		}
		w.cs = &contextSetup{provider: name, model: w.model, window: p.KeptContext(w.model)}
	}
	w.build()
	return w
}

// build makes the sliders from what is known, the knobs where the user
// left them.
func (w *workerSetup) build() {
	if w.cs != nil {
		w.cs.build()
		if w.cs.window == 0 {
			// No size is set for the model: agents go by the server's.
			w.cs.size.nowName = "what the server says"
			if n := w.cs.report.PerRequest; n > 0 {
				w.cs.size.nowName = "the server's " + kTokens(n)
			}
		}
	}
	chosen := w.level
	if w.effortMoved {
		chosen = w.effort.stops[w.effort.pos].level
	}
	w.effort = workerEffortSlider(w.levels, w.level, chosen)
	w.focusOn(w.focus)
}

// workerEffortSlider is the agents' effort on a slider: auto first, the
// conversation's effort at most medium; then none and the levels the model
// takes. now is the level in effect; the knob is on chosen.
func workerEffortSlider(levels []effort.Level, now, chosen effort.Level) *effortSlider {
	stops := []effortStop{{name: "auto", level: effort.Default, about: "the conversation's effort, at most medium"}}
	all := effortStops(levels)
	stops = append(stops, all[:len(all)-1]...) // ultraworkflow is for the conversation
	var shown []effort.Level
	for _, st := range stops[2:] { // past auto and none
		shown = append(shown, st.level)
	}
	at := func(l effort.Level) int {
		if l == effort.Default {
			return 0
		}
		sent := effort.Fit(l, shown)
		for i, st := range stops {
			if i > 0 && st.level == sent {
				return i
			}
		}
		return 0
	}
	s := &effortSlider{title: "Reasoning effort", stops: stops, pos: at(chosen), now: at(now), nowName: "auto", bare: true}
	if now != effort.Default {
		s.nowName = string(now)
	}
	return s
}

// sliders are the step's sliders, top to bottom.
func (w *workerSetup) sliders() []*effortSlider {
	if w.cs != nil {
		return []*effortSlider{w.cs.size, w.effort}
	}
	return []*effortSlider{w.effort}
}

// focusOn gives the keys to a slider.
func (w *workerSetup) focusOn(i int) {
	list := w.sliders()
	w.focus = max(0, min(len(list)-1, i))
	for j, s := range list {
		s.blur = j != w.focus
	}
}

// learned takes what the server said about the model: its context there,
// and the effort levels it takes.
func (w *workerSetup) learned(r setup.ContextReport, levels []effort.Level, err error) {
	w.levels = levels
	if w.cs != nil {
		w.cs.loading, w.cs.report = false, r
		if err != nil && r.PerRequest == 0 && r.Trained == 0 {
			w.cs.err = errorText(err)
		}
	}
	w.build()
}

// key applies a key press: it reports whether the user is done, and if so
// whether with a choice to save (ok) or leaving the step.
func (w *workerSetup) key(p keyPress) (done, ok bool) {
	switch {
	case p.k == keyUp, p.k == keyBackTab:
		w.focusOn(w.focus - 1)
		return false, false
	case p.k == keyDown, p.k == keyTab:
		w.focusOn(w.focus + 1)
		return false, false
	case p.k == keyRune && (p.r == 's' || p.r == 'S'):
		return false, false // nothing here is for this session only
	}
	s := w.sliders()[w.focus]
	before := s.pos
	done, ok, _ = s.key(p)
	w.moved(s, before)
	return done, ok
}

// moved notes that the user moved a slider's knob from where it was.
func (w *workerSetup) moved(s *effortSlider, before int) {
	switch {
	case s.pos == before:
	case s == w.effort:
		w.effortMoved = true
	default:
		w.cs.sizeMoved = true
	}
}

// chosenLevel and chosenSize are what to save: the level the knob is on,
// and the size when the user set one; 0 leaves the size to what it was, or
// to the server.
func (w *workerSetup) chosenLevel() effort.Level {
	if w.effortMoved {
		return w.effort.stops[w.effort.pos].level
	}
	return w.level
}

func (w *workerSetup) chosenSize() int {
	if w.cs != nil && w.cs.sizeMoved {
		return w.cs.chosenSize()
	}
	return 0
}

// header is what stands above the sliders: what was chosen, and what the
// server says about the model's context.
func (w *workerSetup) header(frame, width int) [][]span {
	on := "the conversation's own provider and model"
	if w.cs != nil {
		on = w.model + " on " + w.provider
	}
	rows := [][]span{{plain(" "), styled("Agents", look{bold: true}), grayed(" · " + on)}}
	if w.cs != nil {
		rows = append(rows, w.cs.serverRows(frame, width)...)
	}
	return rows
}

// saveWorkers saves the choice, all of it at once, and returns the line
// that says what agents run on now.
func saveWorkers(opts *ChatOptions, w *workerSetup) []span {
	m := opts.Providers
	name, model := w.provider, w.model
	if w.cs == nil {
		name, model = "", ""
	}
	size := w.chosenSize()
	if err := m.SetWorkersContext(name, model, w.chosenLevel(), size); err != nil {
		return []span{inked("error: "+errorText(err), inkRed), grayed("; agents stay on " + workersNow(m))}
	}
	if size > 0 && name == opts.Status.Provider && model == opts.Status.Model {
		opts.Status.ContextWindow = size // the conversation runs on that model too
	}
	return []span{plain("Agents run on " + workersNow(m)), grayed(", saved")}
}

// The fullscreen UI.

// workersPicker opens the first step: which provider.
func (f *fullscreen) workersPicker() { f.workersProviders(-1) }

// workersProviders opens the first step with the cursor on option at: the
// one the user comes back from. -1 is the one agents run on now.
func (f *fullscreen) workersProviders(at int) {
	m := f.opts.Providers
	if m == nil {
		f.say("There is no config file to keep providers in.", inkYellow)
		return
	}
	names, offered, def := workerProviders(m, f.opts.Status.Provider)
	if at >= 0 && at < len(offered) {
		def = at
	}
	options := make([]string, 0, len(offered)+1)
	for _, o := range offered {
		options = append(options, o.Label+"  "+o.Detail)
	}
	options = append(options, "Keep it as it is")
	f.openPanel(&choicePanel{
		title:   []span{styled(workersQuestion, look{bold: true}), grayed(" · now " + workersNow(m))},
		options: options, sel: def,
		chosen: func(f *fullscreen, i int) {
			// The next step opens once this panel has closed.
			switch {
			case i >= 0 && i < len(names):
				f.post(func() { f.workersModels(names[i], "") })
			case i == len(names):
				f.post(func() { f.workersSettings("", "") })
			}
		}})
}

// workersModels opens the second step: which of the provider's models. The
// list fills in when the server has answered; a server that doesn't still
// leaves the provider's own model, and any model named by its ID. The cursor
// starts on the model at, the one the user comes back from; "" is the one
// agents run on now, or the provider's own.
func (f *fullscreen) workersModels(name, at string) {
	m := f.opts.Providers
	if m.Config.Providers[name] == nil {
		f.say("There is no provider named "+name+" anymore.", inkYellow)
		return
	}
	now, own := workerModels(m, name)
	ctx, cancel := context.WithCancel(context.Background())
	p := &modelPanel{provider: name, now: now, own: own, cancel: cancel,
		title: "Agents on " + name + ": which model?", action: "enter chooses it",
		pick: func(f *fullscreen, id string) { f.post(func() { f.workersSettings(name, id) }) },
		back: func(f *fullscreen) {
			f.post(func() { f.workersProviders(slices.Index(providerNames(f.opts.Providers.Config), name)) })
		}}
	listed := func(models []provider.ModelInfo, err error) {
		p.loading = false
		if err != nil {
			p.note = "Can't list the models of " + name + " (" + errorText(err) + "). Type a model's ID to use it anyway."
		}
		p.models = offeredModels(models, own)
		p.sel = 0
		for _, start := range []string{own, now, at} { // the last one listed wins
			if i := findModel(p.models, start); start != "" && i >= 0 {
				p.sel = i
			}
		}
	}
	f.openPanel(p)
	if f.opts.ProviderModels == nil {
		listed(nil, nil)
		return
	}
	p.loading = true
	go func() {
		models, err := f.opts.ProviderModels(ctx, name)
		f.post(func() {
			if f.panel == p || f.under == p { // not closed meanwhile
				listed(models, err)
			}
		})
	}()
}

// workersPanel is the last step's screen.
type workersPanel struct {
	w      *workerSetup
	cancel context.CancelFunc // stops asking the server
}

// workersSettings opens the last step for the model chosen, "" and "" for
// the conversation's own, and asks the server about the model meanwhile.
func (f *fullscreen) workersSettings(name, model string) {
	w := newWorkerSetup(f.opts.Providers, name, model)
	p := &workersPanel{w: w}
	f.openPanel(p)
	if w.cs == nil || f.opts.ModelInfo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	p.cancel, w.cs.loading = cancel, true
	go func() {
		r, levels, err := f.opts.ModelInfo(ctx, name, model)
		f.post(func() {
			cancel()
			if f.panel == p || f.under == p {
				w.learned(r, levels, err)
			}
		})
	}()
}

func (p *workersPanel) rows(f *fullscreen, width int) [][]span {
	rows := [][]span{rule(width)}
	rows = append(rows, p.w.header(f.frame, width)...)
	sliders := p.w.sliders()
	for _, s := range sliders {
		rows = append(rows, nil)
		rows = append(rows, s.rows(f.term, f.frame, width)...)
	}
	hints := fitHint(width-3, "↑ ↓ switch · ← → choose · Enter save · Esc back", "↑↓ · ← → · Enter save · Esc back", "↑↓ ← → · Enter · Esc")
	if len(sliders) == 1 {
		hints = fitHint(width-3, "← → choose · Enter save · Esc back", "← → · Enter · Esc")
	}
	rows = append(rows, []span{plain("  "), grayed(hints)})
	for i := range rows {
		rows[i] = cut(rows[i], width)
	}
	return rows
}

func (p *workersPanel) key(f *fullscreen, k keyPress) bool {
	done, ok := p.w.key(k)
	if !done {
		return false
	}
	if p.cancel != nil {
		p.cancel()
	}
	if !ok {
		// Back a step, once this panel has closed.
		if name, model := p.w.provider, p.w.model; p.w.cs != nil {
			f.post(func() { f.workersModels(name, model) })
		} else {
			f.post(func() { f.workersProviders(len(providerNames(f.opts.Providers.Config))) })
		}
		return true
	}
	f.tr.add(&noteBlock{spans: saveWorkers(&f.opts, p.w)})
	f.refreshBanner()
	f.scroll = 0
	return true
}

func (p *workersPanel) click(f *fullscreen, row int) bool { return false }

// Line mode.

// workersPicker runs /provider workers without arguments in line mode: the
// same steps, one question after the other. Without a keyboard to pick
// with, it says what agents run on.
func (c *chat) workersPicker() (quit bool) {
	m := c.opts.Providers
	if m == nil {
		c.r.println(c.st.yellow("There is no config file to keep providers in."))
		return false
	}
	if !c.canPick() || c.term.columns() < minSliderColumns {
		c.r.println(workersText(m))
		return false
	}
	stay := func() { c.r.println(c.st.gray("Agents stay on " + workersNow(m) + ".")) }
	names, options, def := workerProviders(m, c.opts.Status.Provider)
	i, _, err := c.Choose(setup.Choice{Question: workersQuestion, Options: options, Default: def})
	if err != nil {
		stay()
		return false
	}
	name, model := "", ""
	if i >= 0 && i < len(names) {
		name = names[i]
		var ok bool
		if model, ok = c.workersModel(name); !ok {
			stay()
			return false
		}
	}
	w := newWorkerSetup(m, name, model)
	if w.cs != nil && c.opts.ModelInfo != nil {
		ctx, stop := c.Interruptible()
		c.r.startSpinner("asking " + name + " about " + model)
		tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		r, levels, err := c.opts.ModelInfo(tctx, name, model)
		cancel()
		c.r.stopSpinner()
		stop()
		w.learned(r, levels, err)
	}
	for _, row := range w.header(0, c.term.columns()) {
		c.r.println(encodeSpans(row, c.term))
	}
	kb, err := c.openKeys(inputOptions{})
	if err != nil {
		stay()
		return false
	}
	defer kb.close()
	sliders := w.sliders()
	for i, s := range sliders {
		s.bare, s.blur = false, false
		s.keys = "← → choose · Enter next · Esc cancel"
		if i == len(sliders)-1 {
			s.keys = "← → choose · Enter save · Esc cancel"
		}
		before := s.pos
		_, ok, _, quit := c.pickEffort(s, kb)
		if quit || !ok {
			if !quit {
				stay()
			}
			return quit
		}
		w.moved(s, before)
	}
	c.r.println(encodeSpans(saveWorkers(&c.opts, w), c.term))
	return false
}

// workersModel asks which of a provider's models agents run on; ok is
// false when the user left the question.
func (c *chat) workersModel(name string) (model string, ok bool) {
	now, own := workerModels(c.opts.Providers, name)
	var models []provider.ModelInfo
	if c.opts.ProviderModels != nil {
		ctx, stop := c.Interruptible()
		c.r.startSpinner("listing the models of " + name)
		var err error
		models, err = c.opts.ProviderModels(ctx, name)
		c.r.stopSpinner()
		stop()
		switch {
		case errors.Is(err, context.Canceled):
			return "", false
		case err != nil:
			c.r.println(c.st.yellow("Can't list the models of " + name + " (" + errorText(err) + ")."))
		}
	}
	models = offeredModels(models, own)
	ch := setup.Choice{Question: "Agents on " + name + ": which model?", Other: "Another model, by its ID"}
	start := now
	if start == "" {
		start = own
	}
	for i, mi := range models {
		label, detail := modelLabel(mi)
		switch mi.ID {
		case now:
			detail = strings.TrimPrefix(detail+" · now", " · ")
		case own:
			detail = strings.TrimPrefix(detail+" · "+name+"'s own", " · ")
		}
		if mi.ID == start {
			ch.Default = i
		}
		ch.Options = append(ch.Options, setup.Option{Label: label, Detail: detail, Key: mi.ID})
	}
	i, typed, err := c.Choose(ch)
	switch {
	case err != nil:
		return "", false
	case i >= 0:
		return models[i].ID, true
	}
	return typed, typed != ""
}

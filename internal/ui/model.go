package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"debbie/internal/provider"
	"debbie/internal/setup"
)

// /model switches the model of the provider in use, as Claude Code's does:
// alone it lists the models the server offers and the user picks one; with
// text it switches to that model when the server lists it, and otherwise
// lists the models whose ID or name contains the text. The choice is saved
// as the provider's model, so the next session starts with it; /provider
// use switches providers.

// modelLabel is how a model shows in a list: Claude's by its display name
// with its ID after it, a server's by its ID; the context size follows when
// it is known.
func modelLabel(m provider.ModelInfo) (label, detail string) {
	label = m.ID
	if m.Name != "" {
		label = m.Name
		detail = m.ID
	}
	if m.ContextWindow > 0 {
		if detail != "" {
			detail += " · "
		}
		detail += kTokens(m.ContextWindow) + " context"
	}
	return label, detail
}

// filterModels returns the indexes of the models whose ID or name contains
// filter, ignoring case; all of them for an empty filter.
func filterModels(models []provider.ModelInfo, filter string) []int {
	q := strings.ToLower(strings.TrimSpace(filter))
	var out []int
	for i, m := range models {
		if q == "" || strings.Contains(strings.ToLower(m.ID), q) || strings.Contains(strings.ToLower(m.Name), q) {
			out = append(out, i)
		}
	}
	return out
}

// findModel returns the index of the model with this ID, or -1.
func findModel(models []provider.ModelInfo, id string) int {
	for i, m := range models {
		if m.ID == id {
			return i
		}
	}
	return -1
}

// savedModelNote says whether the model switched to was saved as the
// provider's, for the line that reports the switch.
func savedModelNote(opts *ChatOptions, conn *setup.Conn) (text string, k ink) {
	if opts.Providers == nil {
		return ", for this session (there is no config file to save it in)", inkGray
	}
	if err := opts.Providers.SetModel(opts.Status.Provider, conn); err != nil {
		return ", for this session; not saved: " + err.Error(), inkYellow
	}
	// Each model keeps its own context size and auto-compaction.
	opts.Status.ContextWindow, opts.AutoCompact = conn.ContextWindow, conn.AutoCompact
	return ", saved for " + opts.Status.Provider, inkGray
}

// The fullscreen UI.

// modelCommand runs /model: it opens the list of models, which fills in
// when the server has answered, or switches at once to a model named in
// full.
func (f *fullscreen) modelCommand(arg string) {
	if f.opts.Models == nil || f.opts.SetModel == nil {
		f.say("This session can't switch models; /provider use switches providers.", inkYellow)
		return
	}
	if f.busy {
		f.flash("wait for the turn to end, or press esc")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &modelPanel{provider: f.opts.Status.Provider, now: f.opts.Status.Model, loading: true, cancel: cancel}
	p.filter = []rune(arg)
	f.openPanel(p)
	go func() {
		models, err := f.opts.Models(ctx)
		f.post(func() {
			if f.panel != p {
				return // closed meanwhile
			}
			p.loading = false
			switch {
			case err != nil && arg != "":
				// A server that can't list its models may still serve the one
				// named.
				f.closePanel()
				f.say("Can't list the models ("+errorText(err)+"); using "+arg+" anyway.", inkYellow)
				f.switchModel(arg)
			case err != nil:
				p.err = errorText(err)
			case arg != "" && findModel(models, arg) >= 0:
				f.closePanel()
				f.switchModel(arg)
			case len(models) == 0:
				p.err = f.opts.Status.Provider + " lists no models; /model <id> names one"
			default:
				p.models = models
			}
		})
	}()
}

// switchModel switches the session to a model of the provider in use, on
// another goroutine, and reports.
func (f *fullscreen) switchModel(model string) {
	if model == f.opts.Status.Model {
		f.say("Already using "+model+".", inkGray)
		return
	}
	if f.busy {
		f.flash("wait for the turn to end, or press esc")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.busy, f.cancel, f.turnStart, f.firstDelta, f.deltas, f.activity = true, cancel, time.Now(), time.Time{}, 0, "Switching to "+model
	f.beginProviderChange()
	go func() {
		conn, warning, err := f.opts.SetModel(ctx, model)
		f.post(func() {
			f.changingProvider = false
			f.busy = false
			if f.cancel != nil {
				f.cancel()
				f.cancel = nil
			}
			switch {
			case errors.Is(err, context.Canceled):
				f.say("Interrupted; the model stays "+f.opts.Status.Model+".", inkYellow)
			case err != nil:
				f.say("error: "+errorText(err), inkRed)
			default:
				if warning != "" {
					f.say("warning: "+warning, inkYellow)
				}
				f.connected(conn)
				note, k := " in this Cozy session", inkGray
				if f.rc == nil || f.rc.shutdown == nil {
					note, k = savedModelNote(&f.opts, conn)
				}
				f.refreshBanner()
				f.tr.add(&noteBlock{spans: []span{plain("Now using " + conn.Provider.Model), inked(note, k)}})
				f.scroll = 0
			}
			f.sendQueued()
		})
	}()
}

// modelPanel lists the models of the provider in use: ↑ ↓ choose, Enter
// switches, typing narrows the list, Esc leaves the model as it is. With
// pick set it lists the models of any provider for something else to take
// the one chosen: the agents' picker (workers.go).
type modelPanel struct {
	finder
	provider string
	now      string // the model in use
	// title stands in for "Models of <provider>", and action for what the
	// hints say Enter does. own is the provider's own model, marked when it
	// isn't the one in use. note is a line above the list, such as why only
	// one model is offered.
	title, action, own, note string
	// pick takes the model chosen instead of the session switching to it;
	// back runs when Esc leaves the list.
	pick    func(f *fullscreen, id string)
	back    func(f *fullscreen)
	models  []provider.ModelInfo
	loading bool
	err     string
	cancel  context.CancelFunc // stops the listing
}

func (p *modelPanel) matched() []int { return filterModels(p.models, string(p.filter)) }

// choose switches to the model chosen, or, when nothing listed matches
// what was typed, to what was typed.
func (p *modelPanel) choose(f *fullscreen) bool {
	matched := p.matched()
	id := ""
	switch {
	case p.loading:
		return false
	case len(matched) > 0:
		p.sel = max(0, min(p.sel, len(matched)-1))
		id = p.models[matched[p.sel]].ID
	case strings.TrimSpace(string(p.filter)) != "":
		id = strings.TrimSpace(string(p.filter))
	default:
		return false
	}
	p.cancel()
	if p.pick != nil {
		p.pick(f, id)
	} else {
		f.switchModel(id)
	}
	return true
}

func (p *modelPanel) key(f *fullscreen, k keyPress) bool {
	switch k.k {
	case keyEsc:
		p.cancel()
		if p.back != nil {
			p.back(f)
		}
		return true
	case keyEnter:
		return p.choose(f)
	}
	p.press(k, len(p.matched()), k.r > ' ')
	return false
}

func (p *modelPanel) paste(_ *fullscreen, text string) { p.pasted(text, "") }

func (p *modelPanel) click(f *fullscreen, row int) bool { return p.clicked(row) && p.choose(f) }

func (p *modelPanel) wheel(_ *fullscreen, up bool) { p.turn(up, len(p.matched())) }

func (p *modelPanel) rows(f *fullscreen, width int) [][]span {
	p.begin(width)
	heading, esc, escs := "Models of "+p.provider, "esc cancel", "esc cancels"
	if p.title != "" {
		heading = p.title
	}
	if p.back != nil {
		esc, escs = "esc back", "esc goes back"
	}
	title := []span{plain(" "), styled(heading, look{bold: true})}
	if p.now != "" {
		title = append(title, grayed(" · now "+p.now))
	}
	p.add(-1, title)
	switch {
	case p.loading:
		p.add(-1, []span{plain(" "), styled(spinnerFrames[f.frame%len(spinnerFrames)]+" ", look{fg: inkCyan, bold: true}), grayed("Listing the models… (" + escs + ")")})
		return p.drawn
	case p.err != "":
		p.text(inked("error: "+p.err, inkRed))
		p.add(-1, []span{grayed("   esc closes")})
		return p.drawn
	}
	if p.note != "" {
		p.text(inked(p.note, inkYellow))
	}

	matched := p.matched()
	filter := strings.TrimSpace(string(p.filter))
	switch {
	case len(matched) == 0 && filter == "":
		// Nothing to list: the model is named by its ID.
		p.add(-1, []span{grayed("   the model's ID: "), styled(" ", look{reverse: true})})
		p.add(-1, []span{grayed("   type it · " + esc)})
		return p.drawn
	case len(matched) == 0:
		p.text(inked(fmt.Sprintf("No listed model matches %q.", filter), inkYellow))
		p.add(-1, []span{grayed("   enter uses it anyway · backspace edits · " + esc)})
		return p.drawn
	}
	from, to := p.window(len(matched), f.listRoom()-len(p.drawn)-2) // the filter line and the hints follow
	labelW := 0
	for _, i := range matched {
		label, _ := modelLabel(p.models[i])
		labelW = max(labelW, textWidth(label))
	}
	labelW = min(labelW, max(12, width/2))
	for j := from; j < to; j++ {
		m := p.models[matched[j]]
		label, detail := modelLabel(m)
		label = clip(label, labelW)
		mark, l := f.marker(j == p.sel)
		row := []span{styled(mark, l), styled(label, l), plain(strings.Repeat(" ", labelW-textWidth(label)+2))}
		if detail != "" {
			row = append(row, grayed(detail))
		}
		switch m.ID {
		case p.now:
			row = append(row, inked(" · now", inkCyan))
		case p.own:
			row = append(row, grayed(" · "+p.provider+"'s own"))
		}
		p.add(j, row)
	}
	p.add(-1, p.filterRow("type to filter", "filter"))
	action := "enter switches and saves it for " + p.provider
	if p.action != "" {
		action = p.action
	}
	hints := "↑↓ choose · " + action + " · " + esc + p.place(len(matched))
	p.add(-1, []span{grayed("   " + clip(hints, max(1, width-4)))})
	return p.drawn
}

// Line mode.

// modelCommand runs /model in line mode: alone, it lists the models to
// pick from; with an ID, it switches to that model.
func (c *chat) modelCommand(arg string) {
	if c.opts.Models == nil || c.opts.SetModel == nil {
		c.r.println(c.st.yellow("This session can't switch models; /provider use switches providers."))
		return
	}
	ctx, stop := c.Interruptible()
	defer stop()
	c.r.startSpinner("listing the models of " + c.opts.Status.Provider)
	models, err := c.opts.Models(ctx)
	c.r.stopSpinner()
	model := arg
	switch {
	case errors.Is(err, context.Canceled):
		c.r.println(c.st.yellow("Cancelled; the model stays " + c.opts.Status.Model + "."))
		return
	case err != nil && arg != "":
		c.r.println(c.st.yellow("Can't list the models (" + errorText(err) + "); using " + arg + " anyway."))
	case err != nil:
		c.r.println(c.st.red("error: " + errorText(err)))
		return
	case arg != "" && findModel(models, arg) >= 0:
	case len(models) == 0:
		c.r.println(c.st.yellow(c.opts.Status.Provider + " lists no models; /model <id> names one."))
		return
	default:
		matched := filterModels(models, arg)
		if len(matched) == 0 {
			c.r.println(c.st.yellow(fmt.Sprintf("No listed model matches %q; using it anyway.", arg)))
			break
		}
		ch := setup.Choice{Question: "Which model?", Other: "Another model, by its ID"}
		for j, i := range matched {
			label, detail := modelLabel(models[i])
			if models[i].ID == c.opts.Status.Model {
				detail = strings.TrimPrefix(detail+" · now", " · ")
				ch.Default = j
			}
			ch.Options = append(ch.Options, setup.Option{Label: label, Detail: detail, Key: models[i].ID})
		}
		i, typed, err := c.Choose(ch)
		if err != nil {
			c.r.println(c.st.yellow("Cancelled; the model stays " + c.opts.Status.Model + "."))
			return
		}
		model = typed
		if i >= 0 {
			model = models[matched[i]].ID
		}
	}
	if model == c.opts.Status.Model {
		c.r.println(c.st.gray("Already using " + model + "."))
		return
	}
	c.r.startSpinner("switching to " + model)
	conn, warning, err := c.opts.SetModel(ctx, model)
	c.r.stopSpinner()
	switch {
	case errors.Is(err, context.Canceled):
		c.r.println(c.st.yellow("Cancelled; the model stays " + c.opts.Status.Model + "."))
		return
	case err != nil:
		c.r.println(c.st.red("error: " + errorText(err)))
		return
	}
	if warning != "" {
		c.r.println(c.st.yellow("warning: " + warning))
	}
	c.connected(conn)
	note, k := savedModelNote(&c.opts, conn)
	if k == inkYellow {
		note = c.st.yellow(note)
	} else {
		note = c.st.gray(note)
	}
	c.r.println("Now using " + conn.Provider.Model + note)
}

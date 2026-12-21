package ui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"debbie/internal/agent"
	"debbie/internal/provider"
	"debbie/internal/sessions"
	"debbie/internal/setup"
)

// /resume (SPEC §12): every conversation is saved as it goes, in a folder
// for the workspace. /resume lists the others, the most recent first, and
// the one picked takes the place of the conversation, which stays saved;
// it goes on in its own file. --continue resumes the latest at the start.

// maxReplayed is how many steps of a resumed conversation the fullscreen
// UI shows again: the latest ones.
const maxReplayed = 300

// sessionAge says in words how long before now t was.
func sessionAge(t, now time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return count(int(d.Minutes()), "minute") + " ago"
	case d < 24*time.Hour:
		return count(int(d.Hours()), "hour") + " ago"
	case d < 7*24*time.Hour:
		return count(int(d.Hours()/24), "day") + " ago"
	}
	return t.Format("2 Jan 2006")
}

func count(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// sessionDetail describes a saved session beside its title.
func sessionDetail(s sessions.Info, now time.Time) string {
	parts := []string{sessionAge(s.Updated, now), count(s.Messages, "message")}
	if s.Model != "" {
		parts = append(parts, s.Model)
	}
	return strings.Join(parts, " · ")
}

// otherSessions lists the saved sessions of the workspace but the one in
// progress, the most recent first.
func (c *chat) otherSessions() ([]sessions.Info, error) {
	if c.opts.Sessions == nil {
		return nil, errors.New("conversations aren't saved in this session")
	}
	all, err := sessions.List(c.opts.Sessions.Dir())
	if err != nil {
		return nil, err
	}
	current := c.opts.Sessions.Path()
	var out []sessions.Info
	for _, s := range all {
		if s.Path != current {
			out = append(out, s)
		}
	}
	return out, nil
}

// loadSession makes the session in path the conversation.
func (c *chat) loadSession(path string) ([]provider.Message, error) {
	history, tainted, err := sessions.Load(path)
	if err != nil {
		return nil, err
	}
	c.opts.Session.Resume(history, tainted)
	c.opts.Sessions.Resume(path, history, tainted)
	c.lastUsage, c.goal = contextEstimate(c.opts.Session.Size()), nil
	return history, nil
}

// resumedTitle is the name of the conversation just resumed: the one it was
// saved under, since after a compaction its first message is the summary.
func (c *chat) resumedTitle(history []provider.Message) string {
	if t := c.opts.Sessions.CurrentTitle(); t != "" {
		return t
	}
	return sessions.Title(history)
}

// contextEstimate is the status line's context use before the next reply
// says what it really is.
func contextEstimate(tokens int) []string {
	return []string{"ctx about " + kTokens(tokens)}
}

// resumedOn says what a resumed conversation goes on with, when that isn't
// what it ran on: it may well be meant for the other provider.
func (c *chat) resumedOn(path string) string {
	info, err := sessions.Describe(path)
	now := c.opts.Status
	if err != nil || info.Provider == "" || info.Provider == now.Provider && info.Model == now.Model {
		return ""
	}
	return fmt.Sprintf("It ran on %s (%s) and goes on with %s (%s); /provider use %s switches back.",
		info.Provider, info.Model, now.Provider, now.Model, info.Provider)
}

// unsavedWarning says, once, that the conversation can't be saved.
func (c *chat) unsavedWarning() string {
	if c.unsavedWarned {
		return ""
	}
	if err := c.opts.Sessions.Err(); err != nil {
		c.unsavedWarned = true
		return "this conversation isn't being saved for /resume: " + err.Error()
	}
	return ""
}

// Line mode.

// resumeCommand lists the saved sessions to pick one; with text, it lists
// those whose title contains it.
func (c *chat) resumeCommand(arg string) {
	list, err := c.otherSessions()
	if err != nil {
		c.r.println(c.st.yellow(err.Error()))
		return
	}
	list = filterSessions(list, arg)
	if len(list) == 0 {
		c.r.println(c.st.gray("No other saved conversations for this folder yet."))
		return
	}
	list = list[:min(len(list), 30)]
	now := time.Now()
	ch := setup.Choice{Question: "Resume which conversation?"}
	for _, s := range list {
		ch.Options = append(ch.Options, setup.Option{Label: s.Title, Detail: sessionDetail(s, now)})
	}
	i, _, err := c.Choose(ch)
	if err != nil {
		c.r.println(c.st.yellow("Cancelled; the conversation stays as it is."))
		return
	}
	c.resume(list[i].Path)
}

// resume resumes the session in path and shows how it ended.
func (c *chat) resume(path string) {
	history, err := c.loadSession(path)
	if err != nil {
		c.r.println(c.st.red("error: " + err.Error()))
		return
	}
	steps := agent.Replay(history)
	c.r.println(c.st.gray(fmt.Sprintf("Resumed %q: %s. Where it left off:", c.resumedTitle(history), count(len(history), "message"))))
	var lastUser, lastText string
	for _, s := range steps {
		if s.User != "" {
			lastUser, lastText = s.User, ""
		}
		if s.Text != "" {
			lastText = s.Text
		}
	}
	if lastUser != "" {
		c.r.println(c.st.cyan("> ") + firstLine(lastUser, 200))
	}
	if lastText != "" {
		c.r.println(lastText)
	}
	if on := c.resumedOn(path); on != "" {
		c.r.println(c.st.yellow(on))
	}
}

func filterSessions(list []sessions.Info, filter string) []sessions.Info {
	q := strings.ToLower(strings.TrimSpace(filter))
	if q == "" {
		return list
	}
	var out []sessions.Info
	for _, s := range list {
		if strings.Contains(strings.ToLower(s.Title), q) {
			out = append(out, s)
		}
	}
	return out
}

// The fullscreen UI.

func (f *fullscreen) resumeCommand(arg string) {
	if f.busy {
		f.flash("wait for the turn to end, or press esc")
		return
	}
	list, err := f.otherSessions()
	switch {
	case err != nil:
		f.say(err.Error(), inkYellow)
	case len(list) == 0:
		f.say("No other saved conversations for this folder yet. Each one is saved as it goes, for /resume and --continue.", inkGray)
	default:
		p := &resumePanel{items: list, now: time.Now()}
		p.filter = []rune(arg)
		f.openPanel(p)
	}
}

// resume resumes the session in path and shows it again.
func (f *fullscreen) resume(path string) {
	history, err := f.loadSession(path)
	if err != nil {
		f.say("error: "+err.Error(), inkRed)
		return
	}
	f.lastContext = 0
	if f.rc != nil {
		f.rc.tuning = remoteTuning{}
	}
	f.tr.entries = f.tr.entries[:1] // the banner stays
	f.forgetSubagents()
	f.scroll = 0
	f.replay(history)
	f.say(fmt.Sprintf("Resumed %q: %s. It goes on from here.", f.resumedTitle(history), count(len(history), "message")), inkGray)
	if on := f.resumedOn(path); on != "" {
		f.say(on, inkYellow)
	}
	f.refreshBanner()
	f.scr.redraw()
}

func (f *fullscreen) replay(history []provider.Message) {
	steps := agent.Replay(history)
	if skip := len(steps) - maxReplayed; skip > 0 {
		f.say(fmt.Sprintf("(%d earlier steps aren't shown again.)", skip), inkGray)
		steps = steps[skip:]
	}
	for _, s := range steps {
		switch {
		case s.Summarized:
			f.say("(The conversation before this was summarized when it was compacted.)", inkGray)
		case s.User != "":
			text := s.User
			if s.Attached > 0 {
				text += fmt.Sprintf("\n(%s attached)", count(s.Attached, "file"))
			}
			f.tr.add(&userBlock{text: text})
		default:
			if s.Text != "" {
				b := &replyBlock{done: true, unfold: &f.showThinking}
				b.text.WriteString(s.Text)
				f.tr.add(b)
			}
			for _, run := range s.Calls {
				f.tr.add(&toolBlock{run: run, state: toolDone, details: &f.showThinking})
			}
		}
	}
}

// resumePanel lists the saved conversations: ↑ ↓ choose, Enter resumes,
// typing narrows the list by title, Esc closes it.
type resumePanel struct {
	finder
	items []sessions.Info
	now   time.Time
}

func (p *resumePanel) matched() []int {
	q := strings.ToLower(strings.TrimSpace(string(p.filter)))
	var out []int
	for i, s := range p.items {
		if q == "" || strings.Contains(strings.ToLower(s.Title), q) {
			out = append(out, i)
		}
	}
	return out
}

func (p *resumePanel) choose(f *fullscreen) bool {
	matched := p.matched()
	if len(matched) == 0 {
		return false
	}
	p.sel = max(0, min(p.sel, len(matched)-1))
	path := p.items[matched[p.sel]].Path
	f.post(func() { f.resume(path) }) // once the panel is closed
	return true
}

func (p *resumePanel) key(f *fullscreen, k keyPress) bool {
	switch k.k {
	case keyEsc:
		return true
	case keyEnter:
		return p.choose(f)
	}
	p.press(k, len(p.matched()), k.r > ' ' || k.r == ' ' && len(p.filter) > 0)
	return false
}

func (p *resumePanel) paste(_ *fullscreen, text string) { p.pasted(text, " ") }

func (p *resumePanel) click(f *fullscreen, row int) bool { return p.clicked(row) && p.choose(f) }

func (p *resumePanel) wheel(_ *fullscreen, up bool) { p.turn(up, len(p.matched())) }

func (p *resumePanel) rows(f *fullscreen, width int) [][]span {
	p.begin(width)
	p.add(-1, []span{plain(" "), styled("Resume a conversation", look{bold: true}), grayed(" · this conversation stays saved")})
	matched := p.matched()
	if len(matched) == 0 {
		p.add(-1, []span{inked(fmt.Sprintf(" No saved conversation's title has %q.", strings.TrimSpace(string(p.filter))), inkYellow)})
	}
	from, to := p.window(len(matched), f.listRoom()-len(p.drawn)-2) // the filter line and the hints follow
	for j := from; j < to; j++ {
		s := p.items[matched[j]]
		mark, l := f.marker(j == p.sel)
		detail := "  " + sessionDetail(s, p.now)
		title := clip(s.Title, max(10, width-textWidth(mark)-textWidth(detail)-1))
		p.add(j, []span{styled(mark, l), styled(title, l), grayed(detail)})
	}
	p.add(-1, p.filterRow("type to search the titles", "search"))
	p.add(-1, []span{grayed("   ↑↓ choose · enter resumes · esc cancel" + p.place(len(matched)))})
	return p.drawn
}

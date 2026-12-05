package ui

import (
	"fmt"
	"strings"
	"unicode"
)

// Keys for daily use (SPEC §14.4): Ctrl+R searches the messages sent
// before, Ctrl+F finds text in the conversation, and Ctrl+↑ ↓ (or Alt)
// jump from one of the user's messages to the next.

// The history search.

// historyPanel lists the messages sent before, newest first, narrowed by
// what is typed: ↑ or Ctrl+R goes to older ones, ↓ to newer, Enter puts
// the one chosen in the input box to edit or send, and Esc leaves the box
// as it was.
type historyPanel struct {
	filter  []rune
	sel     int   // the chosen one, among the matches
	top     int   // the first match shown
	owners  []int // the match each row drawn shows, or -1
	visible int
}

// matches lists the history's entries that hold the filter, newest first,
// by their place in the history.
func (p *historyPanel) matches(f *fullscreen) []int {
	q := strings.ToLower(strings.TrimSpace(string(p.filter)))
	var out []int
	seen := map[string]bool{}
	for i := len(f.ed.history) - 1; i >= 0; i-- {
		h := f.ed.history[i]
		if seen[h] {
			continue
		}
		seen[h] = true
		if q == "" || strings.Contains(strings.ToLower(f.ed.display(h)), q) {
			out = append(out, i)
		}
	}
	return out
}

func (f *fullscreen) openHistory() {
	if len(f.ed.history) == 0 {
		f.flash("no messages sent yet")
		return
	}
	f.openPanel(&historyPanel{})
}

func (p *historyPanel) rows(f *fullscreen, width int) (rows [][]span) {
	defer func() {
		for i := range rows {
			rows[i] = cut(rows[i], width)
		}
	}()
	p.owners = p.owners[:0]
	add := func(owner int, r []span) {
		rows = append(rows, r)
		p.owners = append(p.owners, owner)
	}
	add(-1, rule(width))
	title := []span{plain(" "), styled("History", look{bold: true}), grayed(" · search: ")}
	if len(p.filter) == 0 {
		title = append(title, grayed("type to narrow"))
	} else {
		title = append(title, styled(string(p.filter), look{bold: true}))
	}
	add(-1, title)
	matched := p.matches(f)
	if len(matched) == 0 {
		add(-1, []span{plain(" "), inked(fmt.Sprintf("No message sent holds %q.", string(p.filter)), inkYellow)})
	}
	p.visible = max(1, min(8, f.panelLimit-4))
	p.sel = max(0, min(p.sel, len(matched)-1))
	p.top = max(0, min(p.top, p.sel))
	if p.sel >= p.top+p.visible {
		p.top = p.sel - p.visible + 1
	}
	pointer := f.term.sym().pointer
	for i := p.top; i < min(len(matched), p.top+p.visible); i++ {
		text := f.ed.display(f.ed.history[matched[i]])
		first, _, _ := strings.Cut(text, "\n")
		more := ""
		if n := strings.Count(text, "\n"); n > 0 {
			more = fmt.Sprintf(" +%d lines", n)
		}
		line := clip(first, max(10, width-6-textWidth(more)))
		if i == p.sel {
			add(i, []span{styled(" "+pointer+" "+line, look{fg: inkCyan, bold: true}), grayed(more)})
		} else {
			add(i, []span{plain("   " + line), grayed(more)})
		}
	}
	add(-1, []span{grayed("   " + fitHint(width-4, "↑ ctrl+r older · ↓ newer · Enter puts it in the box · Esc closes",
		"↑↓ choose · Enter takes it · Esc closes", "↑↓ · Enter · Esc closes"))})
	return rows
}

func (p *historyPanel) key(f *fullscreen, k keyPress) bool {
	n := len(p.matches(f))
	switch {
	case k.k == keyEsc:
		return true
	case k.k == keyEnter:
		if matched := p.matches(f); len(matched) > 0 {
			p.take(f, matched[max(0, min(p.sel, len(matched)-1))])
		}
		return true
	case k.k == keyUp, k.ctrl('r'), k.ctrl('p'):
		p.sel++
	case k.k == keyDown, k.ctrl('s'), k.ctrl('n'):
		p.sel--
	case k.k == keyPgUp:
		p.sel += p.visible
	case k.k == keyPgDn:
		p.sel -= p.visible
	case k.k == keyBackspace:
		if len(p.filter) > 0 {
			p.filter = p.filter[:len(p.filter)-1]
			p.sel = 0
		}
	case k.ctrl('u'):
		p.filter, p.sel = nil, 0
	case k.k == keyRune && k.mod&(modCtrl|modAlt) == 0 && unicode.IsPrint(k.r):
		p.filter = append(p.filter, k.r)
		p.sel = 0
	}
	p.sel = max(0, min(p.sel, n-1))
	return false
}

// take puts a message from the history in the input box, as ↑ would: it
// can be changed before it is sent, and Ctrl+Z brings back what was there.
func (p *historyPanel) take(f *fullscreen, i int) {
	done := f.ed.change("")
	f.ed.set(f.ed.history[i])
	done()
	f.ed.browse, f.ed.draft = len(f.ed.history), ""
	f.completion = -1
}

func (p *historyPanel) paste(f *fullscreen, text string) {
	p.filter = append(p.filter, []rune(strings.Join(strings.Fields(text), " "))...)
	p.sel = 0
}

func (p *historyPanel) click(f *fullscreen, row int) bool {
	if row < 0 || row >= len(p.owners) || p.owners[row] < 0 {
		return false
	}
	matched := p.matches(f)
	if i := p.owners[row]; i < len(matched) {
		p.take(f, matched[i])
		return true
	}
	return false
}

func (p *historyPanel) wheel(f *fullscreen, up bool) {
	if up {
		p.sel++
	} else {
		p.sel--
	}
	p.sel = max(0, min(p.sel, len(p.matches(f))-1))
}

// Finding text in the conversation.

// findMatch is a place the text sought appears: a row of the conversation
// and the columns it takes there.
type findMatch struct {
	row, from, to int
}

// findPanel finds text in the conversation: as it is typed, the matches
// light up and the view goes to the nearest one, from the end; ↑ or Enter
// goes to the one before, ↓ to the one after, and Esc closes, leaving the
// view where it is.
type findPanel struct {
	query   []rune
	matches []findMatch
	cur     int // the match the view went to, -1 for none
	width   int // the width the matches were found at
	convLen int // and the number of the conversation's rows
}

func (f *fullscreen) openFind() {
	f.openPanel(&findPanel{cur: -1})
}

// search finds the query in the conversation's rows; a new query goes to
// the match nearest the end.
func (p *findPanel) search(f *fullscreen, fresh bool) {
	cv := &f.convo
	if f.viewing != nil {
		cv = &f.viewing.convo
	}
	conv, _ := cv.tr.rows(f.width)
	p.width, p.convLen = f.width, len(conv)
	p.matches = p.matches[:0]
	q := strings.ToLower(string(p.query))
	if q == "" {
		p.cur = -1
		return
	}
	for i, row := range conv {
		text := strings.ToLower(spansText(row))
		for at := 0; ; {
			j := strings.Index(text[at:], q)
			if j < 0 {
				break
			}
			from := textWidth(text[:at+j])
			p.matches = append(p.matches, findMatch{row: i, from: from, to: from + textWidth(q)})
			at += j + len(q)
		}
	}
	switch {
	case len(p.matches) == 0:
		p.cur = -1
	case fresh || p.cur < 0 || p.cur >= len(p.matches):
		p.cur = len(p.matches) - 1
		f.jumpTo = p.matches[p.cur].row
	}
}

// step goes to the match before (-1) or after (1) the one shown.
func (p *findPanel) step(f *fullscreen, dir int) {
	if len(p.matches) == 0 {
		return
	}
	p.cur = (p.cur + dir + len(p.matches)) % len(p.matches)
	f.jumpTo = p.matches[p.cur].row
}

func (p *findPanel) rows(f *fullscreen, width int) [][]span {
	status := grayed("  type to search")
	switch {
	case len(p.query) > 0 && len(p.matches) == 0:
		status = inked("  no match", inkYellow)
	case len(p.matches) > 0:
		status = grayed(fmt.Sprintf("  %d of %d", p.cur+1, len(p.matches)))
	}
	line := []span{plain(" "), styled("Find: ", look{bold: true}), styled(string(p.query), look{fg: inkCyan, bold: true}),
		styled(" ", look{reverse: true}), status}
	return [][]span{rule(width), cut(line, width),
		cut([]span{grayed("   " + fitHint(width-4, "↑ or Enter earlier · ↓ later · Esc closes, the view stays",
			"↑ earlier · ↓ later · Esc closes", "↑↓ · Esc closes"))}, width)}
}

func (p *findPanel) key(f *fullscreen, k keyPress) bool {
	switch {
	case k.k == keyEsc:
		return true
	case k.k == keyEnter && k.mod&modShift != 0, k.k == keyDown, k.ctrl('n'):
		p.step(f, 1)
	case k.k == keyEnter, k.k == keyUp, k.ctrl('p'), k.ctrl('f'):
		p.step(f, -1)
	case k.k == keyBackspace:
		if len(p.query) > 0 {
			p.query = p.query[:len(p.query)-1]
			p.search(f, true)
		}
	case k.ctrl('u'):
		p.query = nil
		p.search(f, true)
	case k.k == keyRune && k.mod&(modCtrl|modAlt) == 0 && unicode.IsPrint(k.r):
		p.query = append(p.query, k.r)
		p.search(f, true)
	case k.k == keyPgUp:
		f.scrollBy(max(1, f.viewHeight()/2))
	case k.k == keyPgDn:
		f.scrollBy(-max(1, f.viewHeight()/2))
	}
	return false
}

func (p *findPanel) paste(f *fullscreen, text string) {
	p.query = append(p.query, []rune(strings.Join(strings.Fields(text), " "))...)
	p.search(f, true)
}

func (p *findPanel) click(f *fullscreen, row int) bool { return false }

// marks lights up the matches on a row of the conversation: the one the
// view went to in yellow, the others reversed.
func (p *findPanel) marks(row int, spans []span) []span {
	for i, m := range p.matches {
		if m.row != row {
			continue
		}
		l := func(l look) look { l.reverse = !l.reverse; return l }
		if i == p.cur {
			l = func(look) look { return look{fg: rgbInk(rgb{0, 0, 0}), bg: inkYellow, bold: true} }
		}
		spans = restyleCells(spans, m.from, m.to, l)
	}
	return spans
}

// restyleCells changes the look of the cells from to to of a row.
func restyleCells(spans []span, from, to int, restyle func(look) look) []span {
	var out []span
	col := 0
	for _, s := range spans {
		var cur strings.Builder
		in := false
		emit := func() {
			if cur.Len() > 0 {
				l := s.look
				if in {
					l = restyle(l)
				}
				out = append(out, span{cur.String(), l})
				cur.Reset()
			}
		}
		for _, r := range s.text {
			w := runeWidth(r)
			now := col < to && col+w > from
			if now != in {
				emit()
				in = now
			}
			cur.WriteRune(r)
			col += w
		}
		emit()
	}
	return out
}

// Jumping between the user's messages.

// jumpMessage scrolls the conversation so the user's message before (dir
// -1) or after (1) the top of the view is at the top; after the last one,
// it follows the end again.
func (f *fullscreen) jumpMessage(dir int) {
	cv := &f.convo
	if f.viewing != nil {
		cv = &f.viewing.convo
	}
	conv, owners := cv.tr.rows(f.width)
	var starts []int
	for i := range conv {
		if owners[i] == nil || i > 0 && owners[i-1] == owners[i] {
			continue
		}
		if _, ok := owners[i].b.(*userBlock); ok {
			starts = append(starts, i)
		}
	}
	top := f.viewStart
	target := -1
	if dir < 0 {
		for _, s := range starts {
			if s < top {
				target = s
			}
		}
		if target < 0 && len(starts) > 0 {
			f.flash("this is the first message")
			return
		}
	} else {
		for i := len(starts) - 1; i >= 0; i-- {
			if starts[i] > top {
				target = starts[i]
			}
		}
		if target < 0 {
			f.scroll = 0
			return
		}
	}
	if target < 0 {
		return
	}
	f.jumpTop = target
}

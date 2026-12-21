package ui

import (
	"fmt"
	"strconv"
	"strings"
)

// What the panels that list something share: their rows and what each of
// them shows, options with the chosen one marked, and lists that typing
// narrows.

// listing is what a panel draws: its rows and, for a click, what each of
// them shows: an option or an item of a list by number, -1 for neither.
type listing struct {
	width  int
	drawn  [][]span
	owners []int
}

// begin starts the panel over, with the line above it.
func (l *listing) begin(width int) {
	l.width, l.drawn, l.owners = width, nil, nil
	l.add(-1, rule(width))
}

func (l *listing) add(owner int, rows ...[]span) {
	for _, r := range rows {
		l.drawn = append(l.drawn, cut(r, l.width)) // an indent can be wider than a narrow screen
		l.owners = append(l.owners, owner)
	}
}

// text adds a paragraph, a space from the edge.
func (l *listing) text(spans ...span) {
	margin := []span{plain(" ")}
	l.add(-1, wrap(spans, l.width, margin, margin)...)
}

// addOptions adds a list of options, the chosen one marked. One too long
// for a row takes more, all of them its own.
func (l *listing) addOptions(f *fullscreen, options []string, sel int) {
	digits := len(strconv.Itoa(len(options))) // ten options and more keep their texts in line
	for i, o := range options {
		mark, k := f.marker(i == sel)
		l.add(i, wrap([]span{styled(fmt.Sprintf("%s%*d. ", mark, digits, i+1), k), styled(o, k)}, l.width, nil,
			[]span{plain(strings.Repeat(" ", 5+digits))})...)
	}
}

// shows is what a row shows, as in owners.
func (l *listing) shows(row int) int {
	if row < 0 || row >= len(l.owners) {
		return -1
	}
	return l.owners[row]
}

// marker is what stands before an entry of a list, and the look of both:
// the chosen one is pointed at.
func (f *fullscreen) marker(chosen bool) (string, look) {
	if chosen {
		return " " + f.term.sym().pointer + " ", look{fg: inkCyan, bold: true}
	}
	return "   ", look{}
}

// finder is a list that typing narrows, its rows numbered by their place
// among the matches. The chosen one stays in sight.
type finder struct {
	listing
	filter  []rune
	sel     int // the chosen one, among the matches
	top     int // the first one shown
	visible int // how many are shown at once
}

// press moves through the n matches, or edits the filter.
func (l *finder) press(k keyPress, n int, takes bool) {
	page := max(1, l.visible-1)
	switch {
	case k.k == keyUp, k.k == keyBackTab:
		l.sel--
	case k.k == keyDown, k.k == keyTab:
		l.sel++
	case k.k == keyPgUp:
		l.sel -= page
	case k.k == keyPgDn:
		l.sel += page
	case k.k == keyHome:
		l.sel = 0
	case k.k == keyEnd:
		l.sel = n - 1
	default:
		l.edit(k, takes)
	}
	l.within(n)
}

// edit changes the filter, and goes back to the first match. takes says
// whether the filter takes the character typed.
func (l *finder) edit(k keyPress, takes bool) {
	switch {
	case k.k == keyBackspace && len(l.filter) > 0:
		l.filter = l.filter[:len(l.filter)-1]
	case k.ctrl('u'):
		l.filter = nil
	case takes && k.k == keyRune && k.mod&(modCtrl|modAlt) == 0:
		l.filter = append(l.filter, k.r)
	default:
		return
	}
	l.sel = 0
}

// pasted adds pasted text to the filter, on one line, its words joined by
// sep.
func (l *finder) pasted(text, sep string) {
	l.filter = append(l.filter, []rune(strings.Join(strings.Fields(text), sep))...)
	l.sel = 0
}

// turn moves one of the n matches up or down, as the wheel does.
func (l *finder) turn(up bool, n int) {
	if up {
		l.sel--
	} else {
		l.sel++
	}
	l.within(n)
}

func (l *finder) within(n int) { l.sel = max(0, min(l.sel, n-1)) }

// clicked chooses what a row shows; false when that is none of the list.
func (l *finder) clicked(row int) bool {
	i := l.shows(row)
	if i >= 0 {
		l.sel = i
	}
	return i >= 0
}

// window is the part of the n matches to show in as many rows.
func (l *finder) window(n, rows int) (from, to int) {
	l.visible = max(1, rows)
	l.within(n)
	l.top = max(l.sel-l.visible+1, min(l.top, l.sel))
	l.top = max(0, min(l.top, n-l.visible))
	return l.top, min(n, l.top+l.visible)
}

// listRoom is how many rows a panel with a long list takes: what the
// screen leaves for panels, at most two thirds of it.
func (f *fullscreen) listRoom() int { return min(f.panelLimit, max(8, f.height*2/3)) }

// filterRow is the line typing goes to: hint until something is typed,
// then the text after label.
func (l *finder) filterRow(hint, label string) []span {
	cursor := styled(" ", look{reverse: true})
	if len(l.filter) == 0 {
		return []span{grayed("   " + hint + " "), cursor}
	}
	return []span{grayed("   " + label + ": "), plain(string(l.filter)), cursor}
}

// place says which of the n matches is chosen, when not all are shown.
func (l *finder) place(n int) string {
	if n <= l.visible {
		return ""
	}
	return fmt.Sprintf(" · %d of %d", l.sel+1, n)
}

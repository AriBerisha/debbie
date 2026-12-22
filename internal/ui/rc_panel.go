package ui

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"

	"debbie/internal/netguard"
	"debbie/internal/remote"
)

// rows deliberately stays out of the transcript. Nothing in this panel
// is shared with the browser or included in saved history.
func (p *rcPanel) rows(f *fullscreen, width int) [][]span {
	p.owners = nil
	if p.stage == "open" || p.stage == "verify" || p.stage == "enroll" {
		return p.pairRows(f, width)
	}
	cfg := f.rcConfig()
	p.begin(width)
	line := func(text string, k ink) {
		p.text(inked(text, k))
	}
	if p.stage == "manage" {
		line("Remote control · authenticator on", inkCyan)
		line("Changing the key requires a current code and signs the browser out.", inkGray)
	} else {
		port := "a free port"
		if p.port != 0 {
			port = "port " + strconv.Itoa(p.port)
		}
		line("Remote control · off · "+port, inkCyan)
		line("A signed-in browser reads this chat and the project's files, sends prompts and approves commands as you. Commands run as your OS user and can reach other folders.", inkYellow)
		if cfg.OTPSecret != "" {
			line("Signing in takes a fresh code from your authenticator, on any device.", inkGray)
		} else {
			line("Signing in takes a code from an authenticator app. Set it up once here: it takes a minute.", inkYellow)
		}
		if addrs, all, _ := p.listening(); all || len(addrs) > 0 {
			text := "Other devices connect over plain HTTP, which that network can read: tick only networks you trust."
			if runtime.GOOS == "windows" {
				text += " Windows may ask to let debbie through its firewall."
			}
			line(text, inkRed)
			for _, ip := range addrs {
				if netguard.Public(ip) {
					line(ip.String()+" is a public address: the internet can reach it.", inkRed)
				}
			}
			if all {
				line("All interfaces takes in any public address this computer has.", inkRed)
			}
		} else if len(p.nets) > 0 {
			line("No network is ticked, so only this computer can open the page. For a phone, go up to the list with ↑ and tick your network with Space.", inkYellow)
		}
		if cfg.PublicURL != "" {
			line("The page is at your address "+cfg.PublicURL+" too. Whatever serves it can read what passes. /rc url off forgets it.", inkYellow)
		}
		if mode := f.opts.Session.Mode(); mode != "default" {
			line("Current mode · "+mode+" · "+modeDescriptions[mode], inkYellow)
		}
		line(fmt.Sprintf("A session ends after %d idle minutes. /rc off or Ctrl+G stops it and closes extra sessions.", int(remote.IdleTimeout.Minutes())), inkGray)
	}
	if p.err != "" {
		line(p.err, inkRed)
	}
	if p.stage == "warning" {
		for i, row := range p.listRows(f, width) {
			owner := -1
			if i >= 2 { // after the heading and this computer's own row
				owner = rcListRow + i - 2
			}
			p.add(owner, row)
		}
		p.add(-1, []span{inked(" ← → Theme   "+strings.Join(p.themeLabels(), "   "), inkCyan)})
	}
	sel := p.sel
	if p.row >= 0 {
		sel = -1 // the cursor is in the list
	}
	p.addOptions(f, p.choices, sel)
	return p.drawn
}

// listRows draws where remote control listens: a heading, this computer's
// own address, which always does, then a row to tick for each address
// another device can reach and one for all of them.
func (p *rcPanel) listRows(f *fullscreen, width int) [][]span {
	names := []string{"This computer"}
	for _, n := range p.nets {
		names = append(names, n.name)
	}
	names = append(names, "All interfaces")
	wide := 0
	for _, name := range names {
		wide = max(wide, textWidth(name))
	}
	wide = max(8, min(wide, 30, width-32))
	pad := func(name string) string { // a name as wide as the column of names
		name = cutText(name, wide)
		return name + strings.Repeat(" ", max(0, wide-textWidth(name)))
	}
	row := func(i int, ticked bool, name, address, note string, k ink) []span {
		mark, l := f.marker(i == p.row)
		box := "[ ] "
		if ticked {
			box = "[x] "
		}
		spans := []span{styled(mark+box+pad(name)+"  "+address, l)}
		if note != "" {
			spans = append(spans, inked("  "+note, k))
		}
		return cut(spans, width)
	}
	rows := [][]span{
		cut([]span{inked(" Listen on", inkCyan), grayed("   ↑ ↓ move · Space tick")}, width),
		cut([]span{grayed("   [x] " + pad(names[0]) + "  127.0.0.1  always")}, width),
	}
	for i, n := range p.nets {
		note, k := "", inkGray
		if netguard.Public(n.ip) {
			note, k = "public address", inkRed
		}
		rows = append(rows, row(i, p.all || n.ticked, n.name, n.ip.String(), note, k))
	}
	return append(rows, row(len(p.nets), p.all, "All interfaces", "every address it has", "", inkGray))
}

func (p *rcPanel) themeLabels() []string {
	labels := []string{"Cozy", "Dark", "Plain"}
	for i, name := range rcThemes {
		if name == p.theme {
			labels[i] = "[" + labels[i] + "]"
		}
	}
	return labels
}

func (p *rcPanel) pairRows(f *fullscreen, width int) [][]span {
	var text []span
	showCode := false
	line := func(s string, k ink) { text = append(text, inked(s+"\n", k)) }
	switch p.stage {
	case "enroll":
		line("Set up an authenticator", inkCyan)
		line("Scan with a TOTP app or enter this private key manually.", ink{})
		line(p.secret, inkYellow)
		line("6 digits · 30 seconds · SHA-1", inkGray)
		line("A code verifies and saves the key. Sign in with the next one.", inkGray)
		showCode = true
	case "verify":
		action := "replace"
		if p.remove {
			action = "remove"
		}
		line("Enter a fresh code to "+action+" the current authenticator.", inkYellow)
		line("This signs the browser out when saved.", inkGray)
	case "open":
		if f.rc == nil {
			return [][]span{{grayed(" Remote control is off.")}}
		}
		st := f.rc.server.Status()
		line(fmt.Sprintf("Remote control is on · port %d", st.Port), inkCyan)
		if p.note != "" {
			line(p.note, inkYellow)
		}
		line("Open this address on any device and sign in with a code from your authenticator:", ink{})
		line(p.address, inkGreen)
		if st.SignedIn {
			line("A browser is signed in.", inkGreen)
		}
		// Who the address is for, and for a tunnel or proxy of the user's
		// own where to point it.
		switch {
		case st.Origin != "" && p.address == st.Origin:
			line("Your own address. Its tunnel or proxy points at "+st.Local, inkGray)
		case p.address != st.Local:
			line("For devices on that network, over plain HTTP.", inkGray)
		case len(st.Addresses) > 1:
			line("For a browser on this computer.", inkGray)
		default:
			line("Only this computer can open it. For a phone: /rc off, then /rc, and tick your network in the list.", inkYellow)
		}
		keys := "c copy"
		if len(st.Addresses) > 1 {
			keys += " · a other address"
		}
		line(keys+" · Esc hide · Ctrl+G stop", inkCyan)
		showCode = true
	}
	if p.stage != "open" {
		line("Code  "+strings.Repeat("●", len(p.digits))+strings.Repeat("·", 6-len(p.digits)), inkCyan)
		line("Enter verify · Esc cancel", inkGray)
	}
	if p.err != "" {
		line(p.err, inkRed)
	}
	if showCode && len(p.qr) > 0 {
		qw := textWidth(p.qr[0])
		// Let the normal panel layout make room for the whole code.
		// A cut-off QR is worse than the address or the manual key.
		if width >= qw+30 && f.height >= len(p.qr)+1 {
			rows := wrap(text, width-qw-3, nil, nil)
			style := look{fg: rgbInk(rgb{0, 0, 0}), bg: rgbInk(rgb{255, 255, 255}), reverse: !f.term.Color}
			for len(rows) < len(p.qr) {
				rows = append(rows, nil)
			}
			for i, row := range rows {
				if i < len(p.qr) {
					rows[i] = append([]span{plain(" "), styled(p.qr[i], style), plain("  ")}, row...)
				} else {
					rows[i] = append([]span{plain(strings.Repeat(" ", qw+3))}, row...)
				}
			}
			if len(rows) < f.height {
				return rows
			}
		}
		line(fmt.Sprintf("QR fits at %d columns × %d rows.", qw+30, len(p.qr)+1), inkGray)
	}
	return wrap(text, width, []span{plain(" ")}, []span{plain(" ")})
}

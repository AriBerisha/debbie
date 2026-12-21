package ui

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"debbie/internal/config"
	"debbie/internal/netguard"
	"debbie/internal/remote"
	"debbie/internal/tools"
)

// /rc is managed only from the local terminal. The pairing link, enrollment
// key and typed codes live in a temporary panel, never in the transcript,
// input history, session files or the model's conversation.
type remoteSession struct {
	group         *cozyGroup
	number        uint64
	title, folder string
	shutdown      context.CancelFunc
	agent         int
	models        *remote.ModelList
	stopListing   context.CancelFunc
	loaded        time.Time
	server        *remote.Server
	files         *tools.SharedFiles
	theme         string
	tuning        remoteTuning
	remoteMirror
	status remote.Status
}

const rcHelp = "/rc [cozy|dark|plain] [--bind <address or all>] [--port <number>] · /rc url <https://your-address | off> · /rc status · /rc off · /rc otp [setup|edit|remove]"

var rcThemes = []string{"cozy", "dark", "plain"}

// The choices of the start panel. The first one, where Enter lands, keeps
// remote control off.
const (
	rcKeepOff  = "Keep remote control off"
	rcWithCode = "Start with link and authenticator"
	rcLinkOnly = "Start with a link only"
	rcEnroll   = "Set up an authenticator and start"
)

// rcAddresses lists this computer's addresses for the start panel. A test
// puts its own there.
var rcAddresses = netguard.LocalAddresses

func (c *chat) rcConfig() config.RemoteControl {
	if m := c.opts.Providers; m != nil && m.Config != nil {
		return m.Config.RC
	}
	return config.RemoteControl{}
}

func (c *chat) remoteStatus(rc *remoteSession) string {
	auth := "authenticator off"
	if c.rcConfig().OTPSecret != "" {
		auth = "authenticator on"
	}
	if rc == nil {
		return "Remote control off · " + auth + " · /rc to start · /rc otp to manage codes"
	}
	st := rc.server.Status()
	state := "waiting for pairing"
	if st.Paired {
		state = "browser unlocked"
	} else if !st.Link {
		state = "locked"
	}
	msg := fmt.Sprintf("Remote control on · %s · %s · %s · %s · /rc off or Ctrl+G to stop", strings.Join(st.Addresses, ", "), state, auth, rc.theme)
	if rc.group != nil {
		for _, s := range rc.group.navigation().Sessions {
			folder := s.Folder
			if folder == "" {
				folder = "."
			}
			msg += fmt.Sprintf("\n  %s · %s · %s · %s", s.Title, folder, s.Model, s.Status)
		}
	}
	return msg
}

// rcNet is a row of the start panel's list: one of this computer's
// addresses that another device can reach.
type rcNet struct {
	name   string // its network interface
	ip     netip.Addr
	ticked bool
}

type rcPanel struct {
	listing
	stage string
	theme string
	// The start panel's list of where to listen beside this computer
	// itself: its other addresses, and all for every interface. row is the
	// row the cursor is on, the last one being all's, or -1 while the cursor
	// is on the choices.
	nets []rcNet
	all  bool
	row  int
	port int // the port to ask for; 0 for a free one

	activate, remove    bool
	secret, digits, err string
	link, note          string // note is a word on the start, shown with the link
	qr                  []string
	sel                 int
	choices             []string
}

// listen fills the list with this computer's addresses, ticked as --bind
// says or, without one, as the last time.
func (p *rcPanel) listen(saved, binds []string) error {
	for _, a := range rcAddresses() {
		p.nets = append(p.nets, rcNet{name: a.Name, ip: a.IP})
	}
	if len(binds) == 0 {
		p.all = slices.Contains(saved, config.ListenAll)
		for i := range p.nets {
			p.nets[i].ticked = slices.Contains(saved, p.nets[i].name)
		}
		return nil
	}
	for _, bind := range binds {
		if bind == "all" || bind == config.ListenAll || bind == "0.0.0.0" {
			p.all = true
			continue
		}
		ip, err := netip.ParseAddr(bind)
		// This computer itself always listens, so naming it changes nothing.
		found := bind == "localhost" || err == nil && ip.Unmap() == netip.AddrFrom4([4]byte{127, 0, 0, 1})
		for i, n := range p.nets {
			if err == nil && n.ip == ip.Unmap() || err != nil && strings.EqualFold(n.name, bind) {
				p.nets[i].ticked, found = true, true
			}
		}
		if !found {
			return fmt.Errorf("This computer has no address %s. /rc lists the ones it has.", clean(bind))
		}
	}
	return nil
}

// listening is what the list says: the addresses to listen on beside
// loopback, or all of them, and the interfaces' names to keep for next time.
func (p *rcPanel) listening() (addrs []netip.Addr, all bool, names []string) {
	if p.all {
		return nil, true, []string{config.ListenAll}
	}
	for _, n := range p.nets {
		if n.ticked {
			addrs = append(addrs, n.ip)
			if !slices.Contains(names, n.name) {
				names = append(names, n.name)
			}
		}
	}
	return addrs, false, names
}

// tick turns a row of the list on or off.
func (p *rcPanel) tick(row int) {
	if row == len(p.nets) {
		p.all = !p.all
		return
	}
	if p.all {
		// Out of all of them, one is taken away: the others stay ticked.
		p.all = false
		for i := range p.nets {
			p.nets[i].ticked = true
		}
	}
	p.nets[row].ticked = !p.nets[row].ticked
}

// Keep setup notices and old status reports on the terminal. They can
// contain local addresses and are stale by the time a browser pairs.
// remoteMessage only mirrors ordinary noteBlock entries.
type localRCNote struct{ *noteBlock }

func (f *fullscreen) rcNote(text string, k ink) {
	f.tr.add(&localRCNote{note(text, k)})
	f.scroll = 0
}

func (f *fullscreen) remoteCommand(arg string) {
	cfg := f.rcConfig()
	if arg == "off" || arg == "stop" {
		f.stopRemote()
		f.rcNote(f.remoteStatus(nil), inkGray)
		return
	}
	if arg == "status" {
		f.rcNote(f.remoteStatus(f.rc), inkGray)
		return
	}
	if arg == "help" {
		f.rcNote(rcHelp, inkGray)
		return
	}
	p := &rcPanel{stage: "warning", theme: cfg.Theme, activate: true, row: -1, port: cfg.Port}
	if p.theme == "" {
		p.theme = "cozy"
	}
	if f.rc != nil {
		p.theme = f.rc.theme
	}
	if sub, ok := subArgument(arg, "otp"); ok {
		if f.opts.Providers == nil || f.opts.Providers.Path == "" {
			f.rcNote("An authenticator needs a private config file.", inkYellow)
			return
		}
		p.activate = false
		switch sub {
		case "":
			if cfg.OTPSecret != "" {
				p.stage, p.choices = "manage", []string{"Keep current authenticator", "Replace authenticator", "Remove authenticator"}
			} else {
				p.enroll()
			}
		case "setup", "add", "edit", "replace", "remove":
			p.remove = sub == "remove"
			if cfg.OTPSecret != "" {
				p.stage = "verify"
			} else if p.remove {
				f.rcNote("No authenticator is set up.", inkGray)
				return
			} else {
				p.enroll()
			}
		default:
			f.rcNote("/rc otp [setup|edit|remove]", inkYellow)
			return
		}
		f.openPanel(p)
		return
	}
	if raw, ok := subArgument(arg, "url"); ok {
		f.remoteURL(p, raw)
		return
	}
	var binds []string
	where := false // an argument says where to listen
	args := strings.Fields(arg)
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		switch {
		case a == "on" || a == "start" || a == "link":
		case slices.Contains(rcThemes, a):
			p.theme = a
		case a == "--theme" && len(args) > 0 && slices.Contains(rcThemes, args[0]):
			p.theme, args = args[0], args[1:]
		case a == "--bind" && len(args) > 0:
			binds, args, where = append(binds, args[0]), args[1:], true
		case a == "--port" && len(args) > 0:
			n, err := strconv.Atoi(args[0])
			if err != nil || n < 1 || n > 65535 {
				f.rcNote("/rc --port takes a port, 1 to 65535.", inkYellow)
				return
			}
			p.port, args, where = n, args[1:], true
		default:
			f.rcNote(rcHelp, inkYellow)
			return
		}
	}
	if f.rc != nil {
		if where {
			f.rcNote("Use /rc off before changing where remote control listens.", inkYellow)
			return
		}
		f.rc.theme = p.theme
		f.showLink(p)
		return
	}
	if err := p.listen(cfg.Listen, binds); err != nil {
		f.rcNote(err.Error(), inkYellow)
		return
	}
	// Pairing takes what the user set up: a link alone, or with an
	// authenticator its code as well. Which networks the page is on is
	// theirs to tick, and so is how a device elsewhere gets to it.
	p.choices = []string{rcKeepOff}
	switch {
	case cfg.OTPSecret != "":
		p.choices = append(p.choices, rcWithCode)
	case f.opts.Providers != nil && f.opts.Providers.Path != "":
		p.choices = append(p.choices, rcLinkOnly, rcEnroll)
	default: // no config file to keep an authenticator in
		p.choices = append(p.choices, rcLinkOnly)
	}
	f.openPanel(p)
}

// remoteURL is /rc url: the HTTPS address of the user's own tunnel or
// proxy, which pairing links are made for from then on. It is kept in the
// config, so it is given once; "off" forgets it.
func (f *fullscreen) remoteURL(p *rcPanel, raw string) {
	origin := ""
	switch raw {
	case "":
		now := f.rcConfig().PublicURL
		if f.rc != nil {
			now = f.rc.server.Status().Origin
		}
		if now == "" {
			now = "none"
		}
		f.rcNote("/rc url https://your-address makes pairing links for your own tunnel or proxy, and /rc url off forgets it. Now: "+now, inkGray)
		return
	case "off", "none", "remove", "forget":
	default:
		var err error
		if origin, err = config.RemoteOrigin(raw); err != nil {
			f.rcNote("Give the HTTPS address of your tunnel or proxy, as in /rc url https://your-address", inkYellow)
			return
		}
	}
	kept, failed := false, false
	if m := f.opts.Providers; m != nil && m.Path != "" && m.Config != nil {
		if kept = m.SetRCURL(origin) == nil; !kept {
			failed = true
			f.rcNote("Couldn't save the address. Check your config permissions.", inkYellow)
		}
	}
	if f.rc == nil {
		switch {
		case failed: // said above; what was kept before still is
		case origin == "":
			f.rcNote("Pairing links are for this computer's own addresses again.", inkGray)
		case kept:
			f.rcNote("Saved. /rc makes its pairing links for "+origin+".", inkGreen)
		default:
			f.rcNote("Start /rc first, then give the address: there is no config file to keep it in.", inkYellow)
		}
		return
	}
	if err := f.rc.server.SetOrigin(origin); err != nil {
		f.rcNote(err.Error(), inkYellow)
		return
	}
	f.showLink(p)
}

// showLink opens the panel on a new pairing link of a running remote
// control, or says why there is none.
func (f *fullscreen) showLink(p *rcPanel) {
	if p.setLink(f, ""); p.stage != "link" {
		f.rcNote("No pairing link: "+p.err+".", inkYellow)
		return
	}
	f.openPanel(p)
}

// startRemote opens remote control where where says. The rest of the
// options is the session's.
func (f *fullscreen) startRemote(where remote.Options, theme string) error {
	o := remote.Options{Listen: where.Listen, All: where.All, Port: where.Port, Config: f.rcConfig(), Commands: rcCommands}
	if m := f.opts.Providers; m != nil {
		o.ConfigPath = m.Path
	}
	if f.opts.Files != nil {
		shared, err := f.opts.Files.Share(o.ConfigPath, f.opts.Redactor)
		if err != nil {
			return errors.New("Couldn't open the workspace for remote access.")
		}
		o.Files = shared
	}
	server, err := remote.Start(o)
	if err != nil {
		if o.Files != nil {
			o.Files.Close()
		}
		return err
	}
	f.rc = &remoteSession{server: server, files: o.Files, theme: theme}
	f.initCozy()
	f.rcRequests = server.Requests()
	f.publishRemote()
	return nil
}

func (f *fullscreen) stopRemote() {
	if f.rc == nil {
		return
	}
	if f.rc.stopListing != nil {
		f.rc.stopListing()
	}
	for _, child := range f.rc.group.sessions[1:] {
		child.closeCozy()
	}
	f.rc.server.Close()
	f.rc, f.rcRequests = nil, nil
	if _, ok := f.panel.(*rcPanel); ok {
		f.closePanel()
	}
	if _, ok := f.under.(*rcPanel); ok {
		f.under = nil
	}
}

func (p *rcPanel) enroll() {
	p.stage, p.secret, p.digits, p.err = "enroll", remote.NewSecret(), "", ""
	p.setQR(remote.EnrollmentURI(p.secret))
}

func (p *rcPanel) setQR(text string) {
	p.qr = remote.QR(text)
}

// setLink shows a new pairing link: for base, one of the server's
// addresses, or with "" for the address of the last link.
func (p *rcPanel) setLink(f *fullscreen, base string) {
	link, err := f.rc.server.Link(base)
	if err != nil {
		p.err = err.Error()
		return
	}
	if p.theme != "cozy" {
		link += "&theme=" + p.theme
	}
	p.stage, p.link, p.err = "link", link, ""
	p.setQR(link)
}

func (p *rcPanel) start(f *fullscreen) bool {
	addrs, all, names := p.listening()
	if err := f.startRemote(remote.Options{Listen: addrs, All: all, Port: p.port}, p.theme); err != nil {
		f.rcNote("Remote control stayed off. "+f.redact(err.Error()), inkYellow)
		return true
	}
	port := f.rc.server.Status().Port
	keep := port
	if p.port != 0 && port != p.port {
		// Taken for now, by another debbie perhaps: it stays the port to ask
		// for, since it is the one a tunnel or proxy of the user's points at.
		keep = p.port
		p.note = fmt.Sprintf("Port %d is in use, so remote control is on port %d this time. A tunnel or proxy of yours has to point at that one for now.", p.port, port)
		f.rcNote(p.note, inkYellow)
	}
	// What was started is offered again the next time, with the same port:
	// a tunnel or proxy the user points at it keeps working.
	if m := f.opts.Providers; m != nil && m.Path != "" && m.Config != nil {
		if rc := m.Config.RC; !slices.Equal(rc.Listen, names) || rc.Port != keep {
			if m.SetRCListen(names, keep) != nil {
				f.rcNote("Couldn't save where remote control listens. Check your config permissions.", inkGray)
			}
		}
	}
	p.setLink(f, "")
	return false
}

func (p *rcPanel) submitCode(f *fullscreen) bool {
	m := f.opts.Providers
	key := p.secret
	if p.stage == "verify" {
		key = f.rcConfig().OTPSecret
	}
	err := remote.UseCode(m.Path, key, p.digits, time.Now())
	p.digits = ""
	if err != nil {
		p.err = err.Error()
		return false
	}
	if p.stage == "verify" && !p.remove {
		p.enroll()
		return false
	}
	if err := m.SetRCOTP(p.secret); err != nil {
		p.err = "Couldn't save the authenticator. Check your config permissions."
		return false
	}
	if p.secret != "" && f.opts.Redactor != nil {
		f.opts.Redactor.Add(p.secret)
	}
	p.secret, p.qr = "", nil
	if f.rc != nil {
		f.stopRemote()
	}
	if p.remove {
		f.rcNote("Authenticator removed. Remote control is off.", inkGray)
		return true
	}
	f.rcNote("Authenticator saved. Use the next code when pairing.", inkGreen)
	if p.activate {
		return p.start(f)
	}
	return true
}

func (p *rcPanel) choose(f *fullscreen, i int) bool {
	if i < 0 {
		return i == -2
	}
	if i == 0 {
		return true
	}
	if p.stage == "manage" {
		p.stage, p.remove = "verify", i == 2
		return false
	}
	if i < len(p.choices) && p.choices[i] == rcEnroll {
		p.enroll()
		return false
	}
	return p.start(f)
}

func (p *rcPanel) key(f *fullscreen, k keyPress) bool {
	switch {
	case k.k == keyEsc:
		return true
	case p.stage == "link":
		if f.rc == nil {
			return true
		}
		switch {
		case k.k == keyEnter:
			return true
		case k.k == keyRune && k.r == 'c':
			if f.rc.server.Status().Link {
				f.copyText(p.link)
			}
		case k.k == keyRune && k.r == 'n':
			p.setLink(f, "")
		case k.k == keyRune && k.r == 'a':
			// The link for the next of the addresses the page has.
			if all := f.rc.server.Status().Addresses; len(all) > 1 {
				base, _, _ := strings.Cut(p.link, "/#t=")
				p.setLink(f, all[(slices.Index(all, base)+1)%len(all)])
			}
		}
	case p.stage == "verify" || p.stage == "enroll":
		switch {
		case k.k == keyRune && k.r >= '0' && k.r <= '9' && len(p.digits) < 6:
			p.err = ""
			p.digits += string(k.r)
		case k.k == keyBackspace && p.digits != "":
			p.digits = p.digits[:len(p.digits)-1]
		case k.k == keyEnter:
			return p.submitCode(f)
		}
	case p.stage == "warning":
		return p.startKey(f, k)
	default:
		return p.choose(f, choiceKey(k, &p.sel, len(p.choices)))
	}
	return false
}

// startKey moves through the start panel: the list of where to listen, then
// the choices under it. Space or Enter ticks a row of the list, and only a
// choice starts anything.
func (p *rcPanel) startKey(f *fullscreen, k keyPress) bool {
	rows := len(p.nets) + 1 // the addresses, and all of them
	down := k.k == keyDown || k.k == keyTab
	switch {
	case k.k == keyLeft || k.k == keyRight:
		i := slices.Index(rcThemes, p.theme) + 1
		if k.k == keyLeft {
			i -= 2
		}
		p.theme = rcThemes[(i+len(rcThemes))%len(rcThemes)]
	case k.k == keyUp && p.row < 0 && p.sel == 0:
		p.row = rows - 1
	case k.k == keyUp && p.row == 0:
		p.row, p.sel = -1, len(p.choices)-1
	case k.k == keyUp && p.row > 0:
		p.row--
	case down && p.row >= 0:
		if p.row++; p.row == rows {
			p.row, p.sel = -1, 0
		}
	case down && p.sel == len(p.choices)-1:
		p.row = 0
	case p.row >= 0 && (k.k == keyEnter || k.k == keyRune && k.r == ' ' && k.mod == 0):
		p.tick(p.row)
	case p.row >= 0 && k.k == keyRune && k.r >= '1' && int(k.r-'0') <= len(p.choices):
		return p.choose(f, int(k.r-'1'))
	case p.row >= 0:
	default:
		return p.choose(f, choiceKey(k, &p.sel, len(p.choices)))
	}
	return false
}

func (p *rcPanel) paste(_ *fullscreen, text string) {
	if p.stage != "verify" && p.stage != "enroll" {
		return
	}
	code := strings.TrimSpace(text)
	if len(code) == 6 && strings.Trim(code, "0123456789") == "" {
		p.digits = code
		p.err = ""
	}
}

// rcListRow is added to a row of the list in owners, which has a choice's
// number for its rows and -1 for the rest.
const rcListRow = 1000

func (p *rcPanel) click(f *fullscreen, row int) bool {
	switch owner := p.shows(row); {
	case owner >= rcListRow:
		p.row = owner - rcListRow
		p.tick(p.row)
	case owner >= 0:
		return p.choose(f, owner)
	}
	return false
}

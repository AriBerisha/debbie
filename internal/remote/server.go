package remote

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"debbie/internal/config"
	"debbie/internal/netguard"
	"debbie/internal/tools"
)

//go:embed web/*
var assets embed.FS

type Options struct {
	// Listen is the addresses of this computer to listen on beside
	// loopback, and All every IPv4 interface instead: what the user ticked
	// in the terminal.
	Listen []netip.Addr
	All    bool
	// Port is asked for first, so that a tunnel or proxy of the user's that
	// points at it keeps working; 0, or a port that is taken, gets a free one.
	Port       int
	Config     config.RemoteControl
	ConfigPath string
	Files      *tools.SharedFiles
	Commands   []Command
}

type Server struct {
	local    string   // this computer's own address of the page
	others   []string // the page's addresses for other devices, one per address listened on
	port     int
	open     []net.Listener
	access   access
	feed     feed
	http     *http.Server
	commands []Command
	files    *tools.SharedFiles
	requests chan Request
	streams  chan struct{}
	reads    chan struct{}
	closed   chan struct{}
	once     sync.Once

	mu     sync.Mutex
	origin string // the HTTPS address of the user's own tunnel or proxy, if they gave one
	base   string // the address the last link was made for
}

// Start is called after the local confirmation. It listens where the user
// said and does nothing else: there is no global mux, persistent service,
// outbound request or helper program. How a device elsewhere gets to the
// port (a VPN, a tunnel, a proxy) is the user's own setup.
func Start(o Options) (*Server, error) {
	var origin string
	var err error
	if o.Config.PublicURL != "" {
		origin, err = config.RemoteOrigin(o.Config.PublicURL)
		if err != nil {
			return nil, err
		}
	}
	listeners, err := netguard.ListenRemote(o.Listen, o.All, o.Port)
	if err != nil && o.Port != 0 {
		// The port of the last time is taken. Any other will do: the
		// terminal shows which one it is.
		listeners, err = netguard.ListenRemote(o.Listen, o.All, 0)
	}
	if err != nil {
		return nil, err
	}
	port := listeners[0].Addr().(*net.TCPAddr).Port
	page := func(ip netip.Addr) string {
		return "http://" + netip.AddrPortFrom(ip, uint16(port)).String()
	}
	loopback := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	s := &Server{
		local: page(loopback), port: port, origin: origin, open: listeners,
		access: access{secret: o.Config.OTPSecret, path: o.ConfigPath},
		feed:   feed{changed: make(chan struct{})},
		files:  o.Files, commands: o.Commands, requests: make(chan Request),
		closed: make(chan struct{}), streams: make(chan struct{}, 3), reads: make(chan struct{}, 3),
	}
	for _, ln := range listeners {
		ip := ln.Addr().(*net.TCPAddr).AddrPort().Addr().Unmap()
		switch {
		case ip.IsUnspecified(): // every interface: the addresses it has now
			for _, a := range netguard.LocalAddresses() {
				s.others = append(s.others, page(a.IP))
			}
		case ip != loopback:
			s.others = append(s.others, page(ip))
		}
	}
	s.http = &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 35 * time.Second, MaxHeaderBytes: 16 << 10,
		ErrorLog: log.New(io.Discard, "", 0)}
	for _, ln := range listeners {
		go func() {
			if err := s.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.Close()
			}
		}()
	}
	return s, nil
}

// Close revokes access immediately, including open streams, and closes
// every listener.
func (s *Server) Close() {
	s.once.Do(func() {
		close(s.closed)
		s.access.stop()
		s.http.Close()
		// A listener the server has not begun to serve is not its own to
		// close yet: the ports are shut by the time this returns.
		for _, ln := range s.open {
			ln.Close()
		}
		if s.files != nil {
			s.files.Close()
		}
	})
}

func (s *Server) Requests() <-chan Request { return s.requests }

type Status struct {
	// Local is the page's address on this computer itself, and Origin the
	// user's own HTTPS address if they gave one. Addresses is every address
	// a link can be made for: Origin, then those for other devices, then Local.
	Local, Origin        string
	Addresses            []string
	Port                 int
	Paired, Link, Closed bool
}

func (s *Server) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	paired, link := s.access.status()
	st := Status{Local: s.local, Origin: s.origin, Addresses: s.addresses(), Port: s.port, Paired: paired, Link: link}
	select {
	case <-s.closed:
		st.Closed = true
	default:
	}
	return st
}

// addresses, with mu held, is what a link can start with, the likeliest
// first: the user's own address, then other devices', then this computer's.
func (s *Server) addresses() []string {
	var all []string
	if s.origin != "" {
		all = append(all, s.origin)
	}
	return append(append(all, s.others...), s.local)
}

// SetOrigin takes the HTTPS address of the user's own tunnel or proxy, from
// the terminal alone: links are made for it and the page answers to its
// name. "" forgets it. Whoever serves that address can read what passes.
func (s *Server) SetOrigin(publicURL string) error {
	origin := ""
	if publicURL != "" {
		var err error
		if origin, err = config.RemoteOrigin(publicURL); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.origin, s.base = origin, ""
	return nil
}

// Link makes a single-use pairing link for one of the server's addresses:
// base, or with "" the one of the last link, at first the likeliest. The
// token is in the fragment, never the request URL.
func (s *Server) Link(base string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.addresses()
	switch {
	case base != "" && !slices.Contains(all, base):
		return "", errors.New("remote control has no such address")
	case base != "":
		s.base = base
	case !slices.Contains(all, s.base):
		s.base = all[0]
	}
	ticket := s.access.issue()
	if ticket == "" {
		return "", errors.New("remote control is off")
	}
	return s.base + "/#t=" + ticket, nil
}

// allowed keeps other sites' pages out. A request names this computer by
// an address or as localhost, or it names the user's own HTTPS address. Any
// other name is refused: a page that has its name point at this computer
// (DNS rebinding) would otherwise read the answers as its own.
func (s *Server) allowed(r *http.Request) bool {
	s.mu.Lock()
	origin := s.origin
	s.mu.Unlock()
	direct := byAddress(r.Host)
	if !direct && (origin == "" || "https://"+r.Host != origin) {
		return false
	}
	// A link from a camera or messaging app can be a cross-site navigation.
	// The static shell contains no session data. API calls must be same-origin.
	landing := r.Method == "GET" && r.URL.Path == "/" && r.Header.Get("Sec-Fetch-Mode") == "navigate"
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" && !landing {
		return false
	}
	// A proxy may hand on the browser's Origin with this computer's address
	// as the host, so either goes with either.
	if from := r.Header.Get("Origin"); from != "" && (origin == "" || from != origin) && (!direct || from != "http://"+r.Host) {
		return false
	}
	return true
}

// byAddress reports whether a Host header names its computer by an IP
// address or as localhost, with or without a port.
func byAddress(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	if host == "localhost" {
		return true
	}
	_, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil
}

// unknownName answers a browser that opened the page by a name the terminal
// was never told: it says what to type there. The name is the request's own
// and goes out as plain text.
func (s *Server) unknownName(w http.ResponseWriter, r *http.Request) {
	origin, err := config.RemoteOrigin("https://" + r.Host)
	if err != nil || r.Method != "GET" || r.URL.Path != "/" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	fmt.Fprintf(w, "debbie doesn't know this address yet.\n\nIf it is your own tunnel or proxy, type this in the terminal where debbie runs,\nthen open the new link it shows:\n\n    /rc url %s\n\nOtherwise open the address the terminal shows.\n", origin)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	h.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' blob:; object-src 'none'")
	if !s.allowed(r) {
		if byAddress(r.Host) {
			w.WriteHeader(http.StatusForbidden)
		} else {
			s.unknownName(w, r)
		}
		return
	}
	if r.Method == "GET" && !strings.HasPrefix(r.URL.Path, "/api/") {
		s.asset(w, r)
		return
	}
	if r.Method != "POST" && r.Method != "GET" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Header.Get("Authorization") == token || token == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method == "POST" {
		if strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]) != "application/json" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		if r.URL.Path == "/api/pair" {
			s.pair(w, r, token)
			return
		}
	}
	g := s.access.check(token, r.Method == "POST" && r.URL.Path == "/api/activity")
	if g == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/events":
		if !acquire(w, r, s.streams, 0) {
			return
		}
		defer func() { <-s.streams }()
		s.feed.stream(w, r, g)
	case "GET /api/state":
		s.feed.poll(w, r)
	case "GET /api/commands":
		writeJSON(w, http.StatusOK, s.commands)
	case "GET /api/files", "GET /api/file", "GET /api/thumb", "GET /api/folders":
		if !acquire(w, r, s.reads, 15*time.Second) {
			return
		}
		defer func() { <-s.reads }()
		s.file(w, r, g)
	case "POST /api/action":
		s.action(w, r, g)
	case "POST /api/activity":
		w.WriteHeader(http.StatusNoContent)
	case "POST /api/lock", "POST /api/logout":
		s.access.lock(g, r.URL.Path == "/api/logout")
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *Server) asset(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Path
	if name == "/" {
		name = "/index.html"
	}
	kind := map[string]string{
		"/index.html": "text/html; charset=utf-8", "/style.css": "text/css; charset=utf-8",
		"/app.js": "text/javascript; charset=utf-8", "/markdown.js": "text/javascript; charset=utf-8",
		"/client.js": "text/javascript; charset=utf-8", "/dom.js": "text/javascript; charset=utf-8",
		"/files.js": "text/javascript; charset=utf-8", "/sessions.js": "text/javascript; charset=utf-8",
		"/messages.js": "text/javascript; charset=utf-8",
		"/debbie.svg":  "image/svg+xml",
		"/tuning.js":   "text/javascript; charset=utf-8",
	}[name]
	if kind == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, err := assets.ReadFile("web" + name)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Write(data)
}

// acquire takes one of a few slots. It may wait for one: a folder of
// pictures asks for more of them at once than are read at a time.
func acquire(w http.ResponseWriter, r *http.Request, slots chan struct{}, wait time.Duration) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	if wait > 0 {
		select {
		case slots <- struct{}{}:
			return true
		case <-r.Context().Done():
		case <-time.After(wait):
		}
	}
	w.WriteHeader(http.StatusTooManyRequests)
	return false
}

func decode(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) pair(w http.ResponseWriter, r *http.Request, token string) {
	var in struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &in, 256) {
		return
	}
	result, err := s.access.pair(token, in.Code, time.Now())
	if err != nil {
		code := http.StatusUnauthorized
		switch err {
		case errLimited:
			code = http.StatusTooManyRequests
		case errCode:
			code = http.StatusForbidden
		case errSaveCode:
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	if result.Token != "" {
		// The terminal can be cleared or switched while nobody is paired.
		// Let the next UI tick supply a fresh snapshot for this grant.
		s.Publish(State{}, nil, nil)
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) action(w http.ResponseWriter, r *http.Request, g *grant) {
	var a Action
	if !decode(w, r, &a, 128<<10) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	req := Request{Action: a, reply: make(chan error, 1), ctx: ctx, revoked: g.done}
	select {
	case <-g.done:
		w.WriteHeader(http.StatusUnauthorized)
		return
	case <-ctx.Done():
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	case s.requests <- req:
	}
	select {
	case <-g.done:
		w.WriteHeader(http.StatusUnauthorized)
	case <-ctx.Done():
		w.WriteHeader(http.StatusServiceUnavailable)
	case err := <-req.reply:
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

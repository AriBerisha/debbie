package desktop

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// A small X11 client, the core protocol and the XTEST extension, which is
// all the desktop tools need on Linux and the BSDs: GetImage for
// screenshots, the window manager's properties for the windows, and XTEST
// for the mouse and the keys, as xdotool does it. It only talks to an X
// server on this machine, through its socket (SPEC §8.5): never over TCP.
// It compiles everywhere, so its tests run on every system.

// xConn is a connection to an X server.
type xConn struct {
	c   io.ReadWriteCloser
	r   *bufio.Reader
	seq uint16
	// failed is an error the server sent about a request that has no
	// reply, which the next round trip reports.
	failed error

	ridBase       uint32 // the ids this client may give its own windows
	ridMask       uint32
	root          uint32
	width, height int
	rootVisual    uint32
	msbImages     bool
	minKey        byte
	maxKey        byte
	formats       map[byte]pixFormat  // by depth
	visuals       map[uint32]pixMasks // by visual id
	atoms         map[string]uint32
	xtest         byte // XTEST's major opcode, 0 until found
	keysyms       []uint32
	perKey        int
	borrowed      byte // a keycode with no keys, mapped to characters the keyboard lacks while typing
}

type pixFormat struct{ bpp, pad int }

type pixMasks struct{ r, g, b uint32 }

// dialX11 connects to the X server DISPLAY names.
func dialX11(display string) (*xConn, error) {
	host, num, screen, err := parseDisplay(display)
	if err != nil {
		return nil, err
	}
	if host != "" && host != "unix" {
		return nil, fmt.Errorf("DISPLAY is %s, an X server reached over the network: debbie only uses one on this machine, through its socket", display)
	}
	sock := "/tmp/.X11-unix/X" + num
	var c net.Conn
	if runtime.GOOS == "linux" {
		c, err = net.DialTimeout("unix", "@"+sock, 2*time.Second) // the abstract socket, which most servers open too
	}
	if c == nil {
		c, err = net.DialTimeout("unix", sock, 2*time.Second)
	}
	if err != nil {
		return nil, fmt.Errorf("connecting to the X server of DISPLAY %s: %w", display, err)
	}
	name, data := xauthCookie(num)
	x, err := newXConn(c, name, data, screen)
	if err != nil {
		c.Close()
		return nil, err
	}
	return x, nil
}

// parseDisplay reads DISPLAY, such as ":0", ":1.0" or "unix:0".
func parseDisplay(d string) (host, num string, screen int, err error) {
	i := strings.LastIndexByte(d, ':')
	if i < 0 {
		return "", "", 0, fmt.Errorf("DISPLAY %q isn't of the form :0", d)
	}
	host, rest := d[:i], d[i+1:]
	num, scr, hasScreen := strings.Cut(rest, ".")
	if num == "" || strings.Trim(num, "0123456789") != "" {
		return "", "", 0, fmt.Errorf("DISPLAY %q isn't of the form :0", d)
	}
	if hasScreen {
		if _, err := fmt.Sscanf(scr, "%d", &screen); err != nil {
			return "", "", 0, fmt.Errorf("DISPLAY %q isn't of the form :0.0", d)
		}
	}
	return host, num, screen, nil
}

// xauthCookie finds the MIT-MAGIC-COOKIE-1 of display num in the user's
// .Xauthority; a server that doesn't ask for one gets none.
func xauthCookie(num string) (string, []byte) {
	path := os.Getenv("XAUTHORITY")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil
		}
		path = filepath.Join(home, ".Xauthority")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	host, _ := os.Hostname()
	return findCookie(data, host, num)
}

func findCookie(data []byte, host, num string) (string, []byte) {
	field := func() ([]byte, bool) {
		if len(data) < 2 {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(data))
		if len(data) < 2+n {
			return nil, false
		}
		f := data[2 : 2+n]
		data = data[2+n:]
		return f, true
	}
	for len(data) >= 2 {
		family := binary.BigEndian.Uint16(data)
		data = data[2:]
		addr, ok1 := field()
		number, ok2 := field()
		name, ok3 := field()
		cookie, ok4 := field()
		if !(ok1 && ok2 && ok3 && ok4) {
			break
		}
		const familyLocal, familyWild = 256, 65535
		if (family == familyLocal && string(addr) == host || family == familyWild) &&
			(string(number) == num || len(number) == 0) && string(name) == "MIT-MAGIC-COOKIE-1" {
			return string(name), cookie
		}
	}
	return "", nil
}

// xbuf builds a request, little-endian, as the connection said it speaks.
type xbuf []byte

func (b *xbuf) u8(v byte)    { *b = append(*b, v) }
func (b *xbuf) u16(v uint16) { *b = binary.LittleEndian.AppendUint16(*b, v) }
func (b *xbuf) u32(v uint32) { *b = binary.LittleEndian.AppendUint32(*b, v) }
func (b *xbuf) pad() {
	for len(*b)%4 != 0 {
		*b = append(*b, 0)
	}
}

// request makes a request: its opcode, the byte after it, and its body.
func request(op, data byte, body func(b *xbuf)) []byte {
	b := xbuf{op, data, 0, 0}
	if body != nil {
		body(&b)
	}
	b.pad()
	binary.LittleEndian.PutUint16(b[2:], uint16(len(b)/4))
	return b
}

func le16(b []byte) int    { return int(binary.LittleEndian.Uint16(b)) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func les16(b []byte) int   { return int(int16(binary.LittleEndian.Uint16(b))) }

// newXConn does the handshake on a connection.
func newXConn(c io.ReadWriteCloser, authName string, authData []byte, screen int) (*xConn, error) {
	b := xbuf{'l', 0}
	b.u16(11)
	b.u16(0)
	b.u16(uint16(len(authName)))
	b.u16(uint16(len(authData)))
	b.u16(0)
	b = append(b, authName...)
	b.pad()
	b = append(b, authData...)
	b.pad()
	if _, err := c.Write(b); err != nil {
		return nil, fmt.Errorf("the X server: %w", err)
	}
	x := &xConn{c: c, r: bufio.NewReaderSize(c, 1<<16), atoms: map[string]uint32{}, formats: map[byte]pixFormat{}, visuals: map[uint32]pixMasks{}}
	head := make([]byte, 8)
	if _, err := io.ReadFull(x.r, head); err != nil {
		return nil, fmt.Errorf("the X server's answer: %w", err)
	}
	rest := make([]byte, le16(head[6:])*4)
	if _, err := io.ReadFull(x.r, rest); err != nil {
		return nil, fmt.Errorf("the X server's answer: %w", err)
	}
	switch head[0] {
	case 0:
		reason := rest[:min(int(head[1]), len(rest))]
		return nil, fmt.Errorf("the X server refused the connection: %s", strings.TrimSpace(string(reason)))
	case 2:
		return nil, errors.New("the X server wants a kind of authentication debbie doesn't speak")
	}
	s := append(head, rest...)
	if len(s) < 40 {
		return nil, errors.New("the X server's answer is too short")
	}
	x.ridBase, x.ridMask = le32(s[12:]), le32(s[16:])
	vendor, nScreens, nFormats := le16(s[24:]), int(s[28]), int(s[29])
	x.msbImages = s[30] == 1
	x.minKey, x.maxKey = s[34], s[35]
	at := 40 + (vendor+3)/4*4
	for range nFormats {
		if at+8 > len(s) {
			return nil, errors.New("the X server's answer is cut short")
		}
		x.formats[s[at]] = pixFormat{bpp: int(s[at+1]), pad: int(s[at+2])}
		at += 8
	}
	if screen >= nScreens {
		return nil, fmt.Errorf("the X server has no screen %d", screen)
	}
	for i := range nScreens {
		if at+40 > len(s) {
			return nil, errors.New("the X server's answer is cut short")
		}
		scr := s[at:]
		if i == screen {
			x.root, x.width, x.height, x.rootVisual = le32(scr), le16(scr[20:]), le16(scr[22:]), le32(scr[32:])
		}
		depths := int(scr[39])
		at += 40
		for range depths {
			if at+8 > len(s) {
				return nil, errors.New("the X server's answer is cut short")
			}
			nVisuals := le16(s[at+2:])
			at += 8
			for range nVisuals {
				if at+24 > len(s) {
					return nil, errors.New("the X server's answer is cut short")
				}
				v := s[at:]
				x.visuals[le32(v)] = pixMasks{le32(v[8:]), le32(v[12:]), le32(v[16:])}
				at += 24
			}
		}
	}
	return x, nil
}

func (x *xConn) close() { x.c.Close() }

// xError is an error the X server sent.
type xError struct {
	code  byte
	major byte
}

var xErrorNames = map[byte]string{
	1: "BadRequest", 2: "BadValue", 3: "BadWindow", 4: "BadPixmap", 5: "BadAtom", 8: "BadMatch",
	9: "BadDrawable", 10: "BadAccess", 11: "BadAlloc", 16: "BadLength", 17: "BadImplementation",
}

func (e *xError) Error() string {
	name := xErrorNames[e.code]
	if name == "" {
		name = fmt.Sprintf("error %d", e.code)
	}
	return fmt.Sprintf("the X server answered %s to request %d", name, e.major)
}

// send sends a request that has no reply.
func (x *xConn) send(req []byte) error {
	if _, err := x.c.Write(req); err != nil {
		return fmt.Errorf("the X server: %w", err)
	}
	x.seq++
	return nil
}

// call sends a request and reads its reply, passing over events.
func (x *xConn) call(req []byte) ([]byte, error) {
	if err := x.send(req); err != nil {
		return nil, err
	}
	want := x.seq
	for {
		head := make([]byte, 32)
		if _, err := io.ReadFull(x.r, head); err != nil {
			return nil, fmt.Errorf("the X server: %w", err)
		}
		seq := uint16(le16(head[2:]))
		switch head[0] {
		case 0:
			err := &xError{code: head[1], major: head[10]}
			if seq == want {
				return nil, err
			}
			if x.failed == nil {
				x.failed = err
			}
		case 1:
			body := make([]byte, 32+int(le32(head[4:]))*4)
			copy(body, head)
			if _, err := io.ReadFull(x.r, body[32:]); err != nil {
				return nil, fmt.Errorf("the X server: %w", err)
			}
			if seq != want {
				continue
			}
			if err := x.failed; err != nil {
				x.failed = nil
				return nil, err
			}
			return body, nil
		case 35: // a GenericEvent, which can be longer
			if _, err := io.CopyN(io.Discard, x.r, int64(le32(head[4:]))*4); err != nil {
				return nil, fmt.Errorf("the X server: %w", err)
			}
		}
	}
}

// sync waits until the server has handled every request sent, and reports
// an error any of them got.
func (x *xConn) sync() error {
	_, err := x.call(request(43, 0, nil)) // GetInputFocus
	return err
}

func (x *xConn) atom(name string) (uint32, error) {
	if a, ok := x.atoms[name]; ok {
		return a, nil
	}
	rep, err := x.call(request(16, 1, func(b *xbuf) { // InternAtom, only if it exists
		b.u16(uint16(len(name)))
		b.u16(0)
		*b = append(*b, name...)
	}))
	if err != nil {
		return 0, err
	}
	a := le32(rep[8:])
	x.atoms[name] = a
	return a, nil
}

// The atoms every server has.
const (
	atomCardinal = 6
	atomString   = 31
	atomWindow   = 33
	atomWMName   = 39
	atomWMClass  = 67
)

// property reads a window's property: its type and value.
func (x *xConn) property(win, prop uint32) (uint32, []byte, error) {
	if prop == 0 {
		return 0, nil, nil
	}
	rep, err := x.call(request(20, 0, func(b *xbuf) { // GetProperty
		b.u32(win)
		b.u32(prop)
		b.u32(0) // any type
		b.u32(0)
		b.u32(1 << 16)
	}))
	if err != nil {
		return 0, nil, err
	}
	format, n := int(rep[1]), int(le32(rep[16:]))
	size := n * format / 8
	if 32+size > len(rep) {
		size = len(rep) - 32
	}
	return le32(rep[8:]), rep[32 : 32+size], nil
}

func (x *xConn) namedProperty(win uint32, name string) (uint32, []byte) {
	a, err := x.atom(name)
	if err != nil || a == 0 {
		return 0, nil
	}
	t, v, err := x.property(win, a)
	if err != nil {
		return 0, nil
	}
	return t, v
}

func ids(v []byte) []uint32 {
	out := make([]uint32, 0, len(v)/4)
	for i := 0; i+4 <= len(v); i += 4 {
		out = append(out, le32(v[i:]))
	}
	return out
}

func (x *xConn) children(win uint32) []uint32 {
	rep, err := x.call(request(15, 0, func(b *xbuf) { b.u32(win) })) // QueryTree
	if err != nil {
		return nil
	}
	n := le16(rep[16:])
	return ids(rep[32 : 32+4*n])
}

// geometry returns where a window is on the screen and its size.
func (x *xConn) geometry(win uint32) (rect, error) {
	rep, err := x.call(request(14, 0, func(b *xbuf) { b.u32(win) })) // GetGeometry
	if err != nil {
		return rect{}, err
	}
	w, h := le16(rep[16:]), le16(rep[18:])
	if win == x.root {
		return rect{0, 0, w, h}, nil
	}
	rep, err = x.call(request(40, 0, func(b *xbuf) { // TranslateCoordinates
		b.u32(win)
		b.u32(x.root)
		b.u16(0)
		b.u16(0)
	}))
	if err != nil {
		return rect{}, err
	}
	return rect{les16(rep[12:]), les16(rep[14:]), w, h}, nil
}

// viewable says whether a window is mapped and not one the window manager
// leaves alone, such as a menu.
func (x *xConn) viewable(win uint32) bool {
	rep, err := x.call(request(3, 0, func(b *xbuf) { b.u32(win) })) // GetWindowAttributes
	return err == nil && rep[26] == 2 && rep[27] == 0
}

// clients lists the windows of the programs, bottom to top: the window
// manager's list, or the top-level windows that have WM_STATE.
func (x *xConn) clients() []uint32 {
	for _, name := range []string{"_NET_CLIENT_LIST_STACKING", "_NET_CLIENT_LIST"} {
		if t, v := x.namedProperty(x.root, name); t == atomWindow && len(v) >= 4 {
			return ids(v)
		}
	}
	wmState, _ := x.atom("WM_STATE")
	var out []uint32
	for _, top := range x.children(x.root) {
		if !x.viewable(top) {
			continue
		}
		if t, _, _ := x.property(top, wmState); t != 0 {
			out = append(out, top)
			continue
		}
		for _, c := range x.children(top) { // a frame the window manager made
			if t, _, _ := x.property(c, wmState); t != 0 {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func (x *xConn) title(win uint32) string {
	if _, v := x.namedProperty(win, "_NET_WM_NAME"); len(v) > 0 && utf8.Valid(v) {
		return string(v)
	}
	t, v, _ := x.property(win, atomWMName)
	if t == atomString {
		return latin1(v)
	}
	return string(v)
}

func (x *xConn) windows() ([]window, error) {
	list := x.clients()
	var active uint32
	if t, v := x.namedProperty(x.root, "_NET_ACTIVE_WINDOW"); t == atomWindow && len(v) >= 4 {
		active = le32(v)
	}
	hidden, _ := x.atom("_NET_WM_STATE_HIDDEN")
	var ws []window
	for i := len(list) - 1; i >= 0; i-- {
		id := list[i]
		area, err := x.geometry(id)
		if err != nil {
			continue // closed meanwhile
		}
		w := window{ID: uint64(id), Title: x.title(id), Area: area, Focused: id == active}
		if _, v, _ := x.property(id, atomWMClass); len(v) > 0 {
			parts := strings.Split(strings.TrimRight(string(v), "\x00"), "\x00")
			w.App = parts[len(parts)-1]
		}
		if _, v := x.namedProperty(id, "WM_STATE"); len(v) >= 4 && le32(v) == 3 {
			w.Minimized = true
		}
		if _, v := x.namedProperty(id, "_NET_WM_STATE"); hidden != 0 {
			for _, s := range ids(v) {
				if s == hidden {
					w.Minimized = true
				}
			}
		}
		ws = append(ws, w)
	}
	return ws, nil
}

// image reads part of a window or of the screen.
func (x *xConn) image(drawable uint32, area rect) (*image.RGBA, error) {
	out := image.NewRGBA(image.Rect(0, 0, area.W, area.H))
	rows := max(1, (4<<20)/max(1, area.W*4)) // a few MB a reply
	for y := 0; y < area.H; y += rows {
		h := min(rows, area.H-y)
		rep, err := x.call(request(73, 2, func(b *xbuf) { // GetImage, ZPixmap
			b.u32(drawable)
			b.u16(uint16(int16(area.X)))
			b.u16(uint16(int16(area.Y + y)))
			b.u16(uint16(area.W))
			b.u16(uint16(h))
			b.u32(0xffffffff)
		}))
		if err != nil {
			return nil, err
		}
		depth, visual := rep[1], le32(rep[8:])
		if visual == 0 {
			visual = x.rootVisual
		}
		if err := x.decode(out, y, area.W, h, depth, visual, rep[32:]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// decode turns ZPixmap rows into RGBA.
func (x *xConn) decode(out *image.RGBA, y0, w, h int, depth byte, visual uint32, data []byte) error {
	f, ok := x.formats[depth]
	masks, ok2 := x.visuals[visual]
	if !ok || !ok2 || f.bpp != 32 && f.bpp != 24 && f.bpp != 16 {
		return fmt.Errorf("the X server's pixels are a format debbie doesn't read (depth %d, %d bits a pixel)", depth, f.bpp)
	}
	pad := max(8, f.pad)
	stride := (w*f.bpp + pad - 1) / pad * pad / 8
	if len(data) < stride*h {
		return errors.New("the X server sent fewer pixels than asked for")
	}
	order := binary.ByteOrder(binary.LittleEndian)
	if x.msbImages {
		order = binary.BigEndian
	}
	channel := func(p, mask uint32) uint8 {
		if mask == 0 {
			return 0
		}
		shift := 0
		for mask>>shift&1 == 0 {
			shift++
		}
		v, top := (p&mask)>>shift, mask>>shift
		return uint8(v * 255 / top)
	}
	for y := range h {
		row := data[y*stride:]
		o := out.Pix[(y0+y)*out.Stride:]
		for i := range w {
			var p uint32
			switch f.bpp {
			case 32:
				p = order.Uint32(row[i*4:])
			case 24:
				b := row[i*3 : i*3+3]
				if x.msbImages {
					p = uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
				} else {
					p = uint32(b[2])<<16 | uint32(b[1])<<8 | uint32(b[0])
				}
			case 16:
				p = uint32(order.Uint16(row[i*2:]))
			}
			o[i*4], o[i*4+1], o[i*4+2], o[i*4+3] = channel(p, masks.r), channel(p, masks.g), channel(p, masks.b), 0xff
		}
	}
	return nil
}

func (x *xConn) screen() (shot, error) {
	area, err := x.geometry(x.root)
	if err != nil {
		return shot{}, err
	}
	img, err := x.image(x.root, area)
	if err != nil {
		return shot{}, err
	}
	return shot{img, area}, nil
}

func (x *xConn) windowShot(id uint64) (shot, error) {
	win := uint32(id)
	area, err := x.geometry(win)
	if err != nil {
		return shot{}, fmt.Errorf("window %d is gone: desktop_windows lists the open ones", id)
	}
	if img, err := x.image(win, rect{0, 0, area.W, area.H}); err == nil {
		return shot{img, area}, nil
	}
	// A window partly off the screen can't be read itself: what the
	// screen shows of it can.
	root, err := x.geometry(x.root)
	if err != nil {
		return shot{}, err
	}
	part := area.intersect(root)
	if part.empty() {
		return shot{}, fmt.Errorf("window %d isn't on the screen", id)
	}
	img, err := x.image(x.root, part)
	if err != nil {
		return shot{}, err
	}
	return shot{img, part}, nil
}

func (x *xConn) pointer() (int, int, bool) {
	rep, err := x.call(request(38, 0, func(b *xbuf) { b.u32(x.root) })) // QueryPointer
	if err != nil {
		return 0, 0, false
	}
	return les16(rep[16:]), les16(rep[18:]), true
}

// focus brings a window to the front and gives it the keyboard: it asks
// the window manager (_NET_ACTIVE_WINDOW, which also restores a minimized
// window), and without one raises and focuses the window itself.
func (x *xConn) focus(id uint64) error {
	win := uint32(id)
	if _, err := x.geometry(win); err != nil {
		return fmt.Errorf("window %d is gone: desktop_windows lists the open ones", id)
	}
	active, _ := x.atom("_NET_ACTIVE_WINDOW")
	if active != 0 {
		err := x.send(request(25, 0, func(b *xbuf) { // SendEvent
			b.u32(x.root)
			b.u32(0x180000) // SubstructureNotify | SubstructureRedirect
			b.u8(33)        // ClientMessage
			b.u8(32)
			b.u16(0)
			b.u32(win)
			b.u32(active)
			b.u32(2) // from a pager, as a person's choice
			for range 4 {
				b.u32(0)
			}
		}))
		if err != nil {
			return err
		}
	}
	x.send(request(8, 0, func(b *xbuf) { b.u32(win) })) // MapWindow
	x.send(request(12, 0, func(b *xbuf) {               // ConfigureWindow: above the rest
		b.u32(win)
		b.u16(0x40)
		b.u16(0)
		b.u32(0)
	}))
	if err := x.sync(); err != nil {
		return err
	}
	for range 20 {
		if t, v := x.namedProperty(x.root, "_NET_ACTIVE_WINDOW"); t == atomWindow && len(v) >= 4 && le32(v) == win {
			return nil
		}
		if rep, err := x.call(request(43, 0, nil)); err == nil && le32(rep[8:]) == win {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
		if active == 0 {
			x.send(request(42, 1, func(b *xbuf) { b.u32(win); b.u32(0) })) // SetInputFocus
			x.sync()
		}
	}
	return fmt.Errorf("the window manager didn't bring window %d to the front", id)
}

// startXTest finds the XTEST extension, which makes the input.
func (x *xConn) startXTest() error {
	if x.xtest != 0 {
		return nil
	}
	const name = "XTEST"
	rep, err := x.call(request(98, 0, func(b *xbuf) { // QueryExtension
		b.u16(uint16(len(name)))
		b.u16(0)
		*b = append(*b, name...)
	}))
	if err != nil {
		return err
	}
	if rep[8] == 0 {
		return errors.New("the X server has no XTEST extension, which debbie moves the mouse and types with")
	}
	x.xtest = rep[9]
	return nil
}

// The events XTEST fakes.
const (
	xKeyPress      = 2
	xKeyRelease    = 3
	xButtonPress   = 4
	xButtonRelease = 5
	xMotion        = 6
)

func (x *xConn) fake(typ, detail byte, px, py int) error {
	if err := x.startXTest(); err != nil {
		return err
	}
	root := uint32(0)
	if typ == xMotion {
		root = x.root
	}
	return x.send(request(x.xtest, 2, func(b *xbuf) { // XTestFakeInput
		b.u8(typ)
		b.u8(detail)
		b.u16(0)
		b.u32(0) // now
		b.u32(root)
		b.u32(0)
		b.u32(0)
		b.u16(uint16(int16(px)))
		b.u16(uint16(int16(py)))
		*b = append(*b, 0, 0, 0, 0, 0, 0, 0, 0) // the rest, with device 0
	}))
}

// xInjector is the mouse of an X server, for perform.
type xInjector struct{ x *xConn }

func (in xInjector) moveTo(px, py int) error {
	if err := in.x.fake(xMotion, 0, px, py); err != nil {
		return err
	}
	if err := in.x.sync(); err != nil {
		return err
	}
	// A click that follows a move the server ignored would land somewhere
	// else: on Wayland the compositor owns the pointer, and XWayland moves
	// it only where the compositor lets programs, as GNOME and KDE do once
	// the user allows remote control.
	if x, y, ok := in.x.pointer(); ok && (abs(x-px) > 1 || abs(y-py) > 1) {
		return fmt.Errorf("the pointer didn't move to %d,%d (it is at %d,%d), so nothing was clicked: this desktop doesn't let programs move the pointer through XWayland; on Wayland, a click or scroll without x and y happens where the user's pointer is, and desktop_keys works", px, py, x, y)
	}
	return nil
}

func (in xInjector) button(b int, down bool) error {
	typ := byte(xButtonRelease)
	if down {
		typ = xButtonPress
	}
	if err := in.x.fake(typ, byte(b), 0, 0); err != nil {
		return err
	}
	return in.x.sync()
}

func (in xInjector) wheel(dx, dy int) error {
	// The wheel is buttons 4 and 5, and 6 and 7 sideways.
	var b byte
	switch {
	case dy < 0:
		b = 4
	case dy > 0:
		b = 5
	case dx < 0:
		b = 6
	case dx > 0:
		b = 7
	default:
		return nil
	}
	if err := in.x.fake(xButtonPress, b, 0, 0); err != nil {
		return err
	}
	if err := in.x.fake(xButtonRelease, b, 0, 0); err != nil {
		return err
	}
	if dx != 0 && dy != 0 {
		return in.wheel(dx, 0)
	}
	return in.x.sync()
}

func (in xInjector) modifier(name string, down bool) error {
	code, _, err := in.x.keycode(xKeysyms[name])
	if err != nil {
		return err
	}
	typ := byte(xKeyRelease)
	if down {
		typ = xKeyPress
	}
	if err := in.x.fake(typ, code, 0, 0); err != nil {
		return err
	}
	return in.x.sync()
}

// xKeysyms are the keysyms of our key names.
var xKeysyms = map[string]uint32{
	"enter": 0xff0d, "tab": 0xff09, "escape": 0xff1b, "backspace": 0xff08, "delete": 0xffff, "insert": 0xff63,
	"home": 0xff50, "end": 0xff57, "pageup": 0xff55, "pagedown": 0xff56,
	"left": 0xff51, "up": 0xff52, "right": 0xff53, "down": 0xff54,
	"space": 0x20, "capslock": 0xffe5, "printscreen": 0xff61, "menu": 0xff67,
	"ctrl": 0xffe3, "shift": 0xffe1, "alt": 0xffe9, "super": 0xffeb,
}

// keysymOf returns the keysym of a character: Latin-1 ones are their own,
// the rest are Unicode's plus 0x1000000.
func keysymOf(r rune) uint32 {
	switch {
	case r == '\n':
		return 0xff0d
	case r == '\t':
		return 0xff09
	case r >= 0x20 && r <= 0x7e || r >= 0xa0 && r <= 0xff:
		return uint32(r)
	}
	return 0x01000000 | uint32(r)
}

func (x *xConn) loadKeymap() error {
	if x.keysyms != nil {
		return nil
	}
	count := int(x.maxKey) - int(x.minKey) + 1
	rep, err := x.call(request(101, 0, func(b *xbuf) { // GetKeyboardMapping
		b.u8(x.minKey)
		b.u8(byte(count))
		b.u16(0)
	}))
	if err != nil {
		return err
	}
	x.perKey = int(rep[1])
	x.keysyms = ids(rep[32:])
	return nil
}

// keycode finds the key that types a keysym, and whether it takes shift.
// A keysym no key has is mapped to a key that has none, while it is typed.
func (x *xConn) keycode(sym uint32) (byte, bool, error) {
	if err := x.loadKeymap(); err != nil {
		return 0, false, err
	}
	n := len(x.keysyms) / max(1, x.perKey)
	for level := range min(2, x.perKey) {
		for i := range n {
			if x.keysyms[i*x.perKey+level] == sym {
				return x.minKey + byte(i), level == 1, nil
			}
		}
	}
	if sym >= 'A' && sym <= 'Z' { // a letter whose key lists only the small one
		for i := range n {
			if x.keysyms[i*x.perKey] == sym+32 {
				return x.minKey + byte(i), true, nil
			}
		}
	}
	return x.borrow(sym)
}

// borrow maps a keysym to a key that types nothing, as xdotool does, and
// waits for programs to see the new mapping.
func (x *xConn) borrow(sym uint32) (byte, bool, error) {
	if x.borrowed == 0 {
		n := len(x.keysyms) / max(1, x.perKey)
		for i := n - 1; i >= 0 && x.borrowed == 0; i-- {
			free := true
			for _, s := range x.keysyms[i*x.perKey : (i+1)*x.perKey] {
				free = free && s == 0
			}
			if free {
				x.borrowed = x.minKey + byte(i)
			}
		}
		if x.borrowed == 0 {
			return 0, false, errors.New("the keyboard has no key free to type this character with")
		}
	}
	if err := x.mapKey(x.borrowed, sym); err != nil {
		return 0, false, err
	}
	time.Sleep(20 * time.Millisecond)
	return x.borrowed, false, nil
}

func (x *xConn) mapKey(code byte, sym uint32) error {
	err := x.send(request(100, 1, func(b *xbuf) { // ChangeKeyboardMapping, one key
		b.u8(code)
		b.u8(byte(x.perKey))
		b.u16(0)
		for i := range x.perKey {
			if i < 2 {
				b.u32(sym)
			} else {
				b.u32(0)
			}
		}
	}))
	if err == nil {
		err = x.sync()
	}
	i := int(code-x.minKey) * x.perKey
	for j := range x.perKey {
		if j < 2 {
			x.keysyms[i+j] = sym
		} else {
			x.keysyms[i+j] = 0
		}
	}
	return err
}

// release gives the borrowed key back its nothing.
func (x *xConn) release() {
	if x.borrowed != 0 {
		time.Sleep(20 * time.Millisecond)
		x.mapKey(x.borrowed, 0)
		x.borrowed = 0
	}
}

// press presses and lets go of a key, with shift if it needs it.
func (x *xConn) press(sym uint32, mods []string) error {
	code, shift, err := x.keycode(sym)
	if err != nil {
		return err
	}
	if shift && !slices.Contains(mods, "shift") {
		mods = append(mods[:len(mods):len(mods)], "shift")
	}
	var codes []byte
	for _, m := range mods {
		c, _, err := x.keycode(xKeysyms[m])
		if err != nil {
			return err
		}
		codes = append(codes, c)
	}
	for _, c := range codes {
		x.fake(xKeyPress, c, 0, 0)
	}
	x.fake(xKeyPress, code, 0, 0)
	x.fake(xKeyRelease, code, 0, 0)
	for i := len(codes) - 1; i >= 0; i-- {
		x.fake(xKeyRelease, codes[i], 0, 0)
	}
	return x.sync()
}

func (x *xConn) keys(combos []combo) error {
	defer x.release()
	for i, c := range combos {
		if i > 0 {
			time.Sleep(30 * time.Millisecond)
		}
		sym, ok := xKeysyms[c.Key]
		switch {
		case ok:
		case len(c.Key) > 1:
			n, isF := fKey(c.Key)
			if !isF {
				return fmt.Errorf("X has no key %q", c.Key)
			}
			sym = 0xffbe + uint32(n-1)
		default:
			r, _ := utf8.DecodeRuneInString(c.Key)
			sym = keysymOf(r)
		}
		if err := x.press(sym, c.Mods); err != nil {
			return err
		}
	}
	return nil
}

func (x *xConn) typeText(text string) error {
	defer x.release()
	for _, r := range strings.ReplaceAll(text, "\r\n", "\n") {
		if r == '\r' {
			continue
		}
		if err := x.press(keysymOf(r), nil); err != nil {
			return err
		}
		time.Sleep(3 * time.Millisecond)
	}
	return nil
}

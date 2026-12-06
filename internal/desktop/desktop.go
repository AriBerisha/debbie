// Package desktop lets a model that sees images use the user's desktop
// (SPEC §8.5): it lists the windows, takes screenshots of the screen or of
// one window, moves and clicks the mouse and types, on Windows, macOS and
// Linux, so models stop writing scripts of their own to do it. The tools
// exist only while the model in use sees images.
package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"debbie/internal/prompt"
	"debbie/internal/provider"
	"debbie/internal/tools"
)

// rect is an area of the screen in the units the mouse moves in: physical
// pixels on Windows and X11, points on macOS, where a Retina screen has two
// pixels to a point.
type rect struct{ X, Y, W, H int }

func (r rect) empty() bool { return r.W <= 0 || r.H <= 0 }

func (r rect) intersect(o rect) rect {
	x0, y0 := max(r.X, o.X), max(r.Y, o.Y)
	x1, y1 := min(r.X+r.W, o.X+o.W), min(r.Y+r.H, o.Y+o.H)
	if x1 <= x0 || y1 <= y0 {
		return rect{}
	}
	return rect{x0, y0, x1 - x0, y1 - y0}
}

// shot is a picture of an area of the screen, which may have more pixels
// than the area has units.
type shot struct {
	img  *image.RGBA
	area rect
}

// window is one of the windows on the desktop.
type window struct {
	ID        uint64
	App       string
	Title     string
	Area      rect
	Focused   bool
	Minimized bool
}

// The mouse buttons.
const (
	buttonLeft   = 1
	buttonMiddle = 2
	buttonRight  = 3
)

// mouseAction is a desktop_mouse call in screen units.
type mouseAction struct {
	Kind   string   `json:"kind"`   // move, click, drag or scroll
	Button int      `json:"button"` // for click and drag
	Clicks int      `json:"clicks"` // 2 for a double click
	At     bool     `json:"at"`     // X and Y are given; a click or scroll without them stays where the pointer is
	X      int      `json:"x"`
	Y      int      `json:"y"`
	ToX    int      `json:"toX"` // where a drag ends
	ToY    int      `json:"toY"`
	DX     int      `json:"dx"` // scroll notches: right when positive
	DY     int      `json:"dy"` // down when positive
	Hold   []string `json:"hold"`
}

// backend is what a system offers. Every call opens one and closes it.
type backend interface {
	screen(ctx context.Context) (shot, error)
	windowShot(ctx context.Context, id uint64) (shot, error)
	windows(ctx context.Context) ([]window, error)
	// focus brings a window to the front and gives it the keyboard,
	// restoring it if it is minimized, and fails if the system wouldn't.
	focus(ctx context.Context, id uint64) error
	// cursor says where the pointer is; ok is false when the system can't.
	cursor(ctx context.Context) (x, y int, ok bool)
	mouse(ctx context.Context, a mouseAction) error
	keys(ctx context.Context, combos []combo) error
	typeText(ctx context.Context, text string) error
	close()
}

// Desktop is a session's desktop tools.
type Desktop struct {
	Registry *tools.Registry
	Vision   func() bool     // the model in use sees images
	Env      func() []string // the environment of the programs it starts, secrets left out (SPEC §3.5)

	open      func(env []string) (backend, error) // the system's; tests set it
	available func() string                       // why there is no desktop, "" when there is

	mu    sync.Mutex
	frame *frame
	// moved says desktop_focus brought a window to the front since the
	// latest screenshot: keys go to that one, not the screenshot's.
	moved bool
}

// New returns the desktop tools of a session; Refresh offers them.
func New(reg *tools.Registry, vision func() bool, env func() []string) *Desktop {
	return &Desktop{Registry: reg, Vision: vision, Env: env, open: openBackend, available: supported}
}

// Refresh offers the tools exactly while the model sees images and the
// system has a desktop debbie can use; call it after switching providers
// or models.
func (d *Desktop) Refresh() {
	want := d.Vision != nil && d.Vision() && d.available() == ""
	_, has := d.Registry.Lookup("desktop_screenshot")
	switch {
	case want && !has:
		d.Registry.Add(Windows{d}, Screenshot{d}, Focus{d}, Mouse{d}, Keys{d})
	case !want && has:
		d.Registry.Remove("desktop_")
	}
}

// use opens the system's desktop for one call, which holds it: there is
// one mouse and one keyboard.
func (d *Desktop) use(ctx context.Context, f func(be backend) (tools.Result, error)) (tools.Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var env []string
	if d.Env != nil {
		env = d.Env()
	}
	be, err := d.open(env)
	if err != nil {
		return tools.Result{}, err
	}
	defer be.close()
	return f(be)
}

// latest is the frame of the latest screenshot, for a call being prepared
// while another may take one.
func (d *Desktop) latest() *frame {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.frame
}

// frame is what the latest screenshot showed, which the x and y of the
// mouse refer to.
type frame struct {
	window uint64 // the window shot, 0 for the whole desktop
	title  string // its title and app, to say which
	source rect   // the window's area, or the desktop's, when shot
	zoom   rect   // the part of the source shown, from its corner; empty for all of it
	area   rect   // the screen units the image shows
	w, h   int    // the image's size as sent
}

func (f *frame) what() string {
	if f.window == 0 {
		return "the desktop"
	}
	return "the window " + f.title
}

// point returns where pixel x, y of the screenshot is on the screen: its
// middle, since a pixel may be several screen units.
func (f *frame) point(area rect, x, y int) (int, int) {
	return area.X + int((float64(x)+0.5)*float64(area.W)/float64(f.w)),
		area.Y + int((float64(y)+0.5)*float64(area.H)/float64(f.h))
}

// pixel is the other way: where a point of the screen is in the
// screenshot; ok is false outside it.
func (f *frame) pixel(x, y int) (int, int, bool) {
	a := f.area
	if x < a.X || y < a.Y || x >= a.X+a.W || y >= a.Y+a.H {
		return 0, 0, false
	}
	return (x - a.X) * f.w / a.W, (y - a.Y) * f.h / a.H, true
}

// now returns the area the screenshot shows as it is now: a window moved
// since takes its pixels along. With front, a window that isn't in front is
// brought there first, so that a click lands on it and keys go to it, not
// to whatever covers it: a window's screenshot shows it even behind others.
func (f *frame) now(ctx context.Context, be backend, front bool) (rect, error) {
	if f.window == 0 {
		return f.area, nil
	}
	for try := 0; ; try++ {
		ws, err := be.windows(ctx)
		if err != nil {
			return rect{}, err
		}
		i := slices.IndexFunc(ws, func(w window) bool { return w.ID == f.window })
		if i < 0 {
			return rect{}, fmt.Errorf("the window %s is gone: take a new screenshot", f.title)
		}
		w := ws[i]
		if front && try == 0 && (w.Minimized || !w.Focused) {
			if err := be.focus(ctx, w.ID); err != nil {
				return rect{}, err
			}
			if err := pause(ctx, 150*time.Millisecond); err != nil {
				return rect{}, err
			}
			continue
		}
		if w.Minimized {
			return rect{}, fmt.Errorf("the window %s is minimized now: desktop_focus restores it", f.title)
		}
		a := f.area
		a.X += w.Area.X - f.source.X
		a.Y += w.Area.Y - f.source.Y
		return a, nil
	}
}

// capture takes the screenshot a frame describes: its window or the whole
// desktop, and the part of it zoomed into.
func capture(ctx context.Context, be backend, window uint64, zoom rect) (shot, rect, error) {
	var s shot
	var err error
	if window != 0 {
		s, err = be.windowShot(ctx, window)
	} else {
		s, err = be.screen(ctx)
	}
	if err != nil {
		return shot{}, rect{}, err
	}
	if s.img == nil || s.area.empty() || s.img.Bounds().Empty() {
		return shot{}, rect{}, errors.New("the screenshot came back empty")
	}
	source := s.area
	if !zoom.empty() {
		part := rect{source.X + zoom.X, source.Y + zoom.Y, zoom.W, zoom.H}.intersect(source)
		if part.empty() {
			return shot{}, rect{}, errors.New("the area zoomed into isn't on the screen any more: take a new screenshot")
		}
		s = crop(s, part)
	}
	return s, source, nil
}

// crop cuts the part of a shot that shows an area of the screen.
func crop(s shot, part rect) shot {
	b := s.img.Bounds()
	sx := func(x int) int { return (x - s.area.X) * b.Dx() / s.area.W }
	sy := func(y int) int { return (y - s.area.Y) * b.Dy() / s.area.H }
	x0, y0 := sx(part.X), sy(part.Y)
	x1, y1 := max(x0+1, sx(part.X+part.W)), max(y0+1, sy(part.Y+part.H))
	out := image.NewRGBA(image.Rect(0, 0, x1-x0, y1-y0))
	for y := y0; y < y1; y++ {
		i := s.img.PixOffset(b.Min.X+x0, b.Min.Y+y)
		copy(out.Pix[(y-y0)*out.Stride:], s.img.Pix[i:i+(x1-x0)*4])
	}
	return shot{img: out, area: part}
}

// take takes a screenshot and makes it the frame the mouse's x and y refer
// to, and returns what the model gets.
func (d *Desktop) take(ctx context.Context, be backend, window uint64, title string, zoom rect) (tools.Result, error) {
	s, source, err := capture(ctx, be, window, zoom)
	if err != nil {
		return tools.Result{}, err
	}
	img := fit(s.img)
	data, media, err := encode(img)
	if err != nil {
		return tools.Result{}, err
	}
	f := &frame{window: window, title: title, source: source, zoom: zoom, area: s.area, w: img.Bounds().Dx(), h: img.Bounds().Dy()}
	d.frame, d.moved = f, false

	var b strings.Builder
	fmt.Fprintf(&b, "A screenshot of %s comes with this result: %d×%d pixels", f.what(), f.w, f.h)
	if !zoom.empty() {
		fmt.Fprintf(&b, ", zoomed into %d×%d screen pixels at %d,%d", s.area.W, s.area.H, s.area.X, s.area.Y)
	}
	if sw := s.img.Bounds().Dx(); sw != f.w {
		fmt.Fprintf(&b, ", scaled down from %d×%d", sw, s.img.Bounds().Dy())
	}
	b.WriteString(". From now on the x and y of desktop_mouse are pixels of this image.")
	if cx, cy, ok := be.cursor(ctx); ok {
		if px, py, in := f.pixel(cx, cy); in {
			fmt.Fprintf(&b, " The mouse pointer is at %d,%d in it.", px, py)
		}
	}
	return tools.Result{
		Output:  b.String(),
		Display: fmt.Sprintf("%d×%d", f.w, f.h),
		Tainted: true, // the screen shows what pages and messages say (SPEC §19.5)
		Images:  []provider.Image{{MediaType: media, Data: data}},
	}, nil
}

// seeing makes a call ask before the model sees the screen, once a session,
// in every approval mode but yolo (SPEC §8.5).
func seeing(c *tools.Call) *tools.Call {
	c.Ask, c.SessionKey, c.SessionFor, c.YoloSkips = "Let the model see your screen?", "desktop:see", "screenshots and the window list", true
	return c
}

// acting makes a call ask before the model uses the mouse or the keyboard,
// as a command does: "yes for this session" covers them all.
func acting(c *tools.Call) *tools.Call {
	c.Ask, c.SessionKey, c.SessionFor, c.YoloSkips = "Let the model use your mouse and keyboard?", "desktop:act", "the mouse and keyboard", true
	return c
}

// Windows is the desktop_windows tool.
type Windows struct{ d *Desktop }

func (Windows) Name() string          { return "desktop_windows" }
func (Windows) Kind() tools.Kind      { return tools.Read }
func (Windows) Description() string   { return prompt.Tool("desktop_windows") }
func (Windows) Params() []tools.Param { return nil }

func (t Windows) Prepare(context.Context, *tools.Env, tools.Args) (*tools.Call, error) {
	call := seeing(&tools.Call{Kind: tools.Read, Summary: "desktop_windows",
		Preview: "The model gets the titles and places of the open windows."})
	call.Run = func(ctx context.Context) (tools.Result, error) {
		return t.d.use(ctx, func(be backend) (tools.Result, error) {
			ws, err := be.windows(ctx)
			if err != nil {
				return tools.Result{}, err
			}
			return tools.Result{Output: listWindows(ws), Display: tools.Count(len(ws), "window", "windows"), Tainted: true}, nil
		})
	}
	return call, nil
}

func listWindows(ws []window) string {
	if len(ws) == 0 {
		return "No windows are open."
	}
	var b strings.Builder
	b.WriteString("Open windows, front to back (a window's id, or part of its title, picks it for desktop_screenshot; places are screen pixels):\n")
	untitled := 0
	for _, w := range ws {
		title := w.Title
		if title == "" {
			untitled++
			title = "(no title)"
		}
		fmt.Fprintf(&b, "- id %d · %s · %q", w.ID, orDash(w.App), title)
		if w.Minimized {
			b.WriteString(" · minimized")
		} else {
			fmt.Fprintf(&b, " · at %d,%d, %d×%d", w.Area.X, w.Area.Y, w.Area.W, w.Area.H)
		}
		if w.Focused {
			b.WriteString(" · has the focus")
		}
		b.WriteByte('\n')
	}
	if untitled == len(ws) && untitledNote != "" {
		b.WriteString(untitledNote + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// pick finds the window a desktop_screenshot names: by id, or by part of
// its title or app, the frontmost when several match.
func pick(ws []window, name string) (window, error) {
	name = strings.TrimSpace(name)
	lower := strings.ToLower(name)
	var id uint64
	var err error
	if hex, ok := strings.CutPrefix(lower, "0x"); ok {
		id, err = strconv.ParseUint(hex, 16, 64)
	} else {
		id, err = strconv.ParseUint(lower, 10, 64)
	}
	if err == nil {
		for _, w := range ws {
			if w.ID == id {
				return w, nil
			}
		}
	}
	q := strings.ToLower(name)
	for _, in := range []func(window) string{func(w window) string { return w.Title }, func(w window) string { return w.App }} {
		for _, w := range ws {
			if q != "" && strings.Contains(strings.ToLower(in(w)), q) {
				return w, nil
			}
		}
	}
	return window{}, fmt.Errorf("no open window has the id or a title or app with %q: desktop_windows lists them", name)
}

// Screenshot is the desktop_screenshot tool.
type Screenshot struct{ d *Desktop }

func (Screenshot) Name() string        { return "desktop_screenshot" }
func (Screenshot) Kind() tools.Kind    { return tools.Read }
func (Screenshot) Description() string { return prompt.Tool("desktop_screenshot") }
func (Screenshot) Params() []tools.Param {
	return []tools.Param{
		{Name: "window", Type: "string", Description: "A window's id from desktop_windows, or part of its title or app; leave it out for the whole desktop."},
		{Name: "x", Type: "integer", Description: "To zoom in: the left of an area of the latest screenshot, in its pixels."},
		{Name: "y", Type: "integer", Description: "To zoom in: the top of the area."},
		{Name: "width", Type: "integer", Description: "To zoom in: the area's width."},
		{Name: "height", Type: "integer", Description: "To zoom in: the area's height."},
	}
}

func (t Screenshot) Prepare(_ context.Context, _ *tools.Env, args tools.Args) (*tools.Call, error) {
	name := strings.TrimSpace(args.String("window"))
	n := 0
	for _, p := range []string{"x", "y", "width", "height"} {
		if args.Has(p) {
			n++
		}
	}
	zooming := n > 0
	if zooming && n < 4 {
		return nil, errors.New("to zoom in, give x, y, width and height together")
	}
	if zooming && name != "" {
		return nil, errors.New("give either window or an area of the latest screenshot to zoom into, not both")
	}
	summary := "desktop_screenshot"
	var area [4]int
	if zooming {
		area = [4]int{args.Int("x", 0), args.Int("y", 0), args.Int("width", 0), args.Int("height", 0)}
		summary += fmt.Sprintf(" zoom %d,%d %d×%d", area[0], area[1], area[2], area[3])
	} else if name != "" {
		summary += " " + name
	}
	call := seeing(&tools.Call{Kind: tools.Read, Summary: summary, Preview: "The model gets a screenshot, which goes to its provider."})
	call.Run = func(ctx context.Context) (tools.Result, error) {
		return t.d.use(ctx, func(be backend) (tools.Result, error) {
			if zooming {
				f := t.d.frame
				if f == nil {
					return tools.Result{}, errors.New("there is no screenshot to zoom into yet: take one first")
				}
				x, y, w, h := area[0], area[1], area[2], area[3]
				if w < 1 || h < 1 || x < 0 || y < 0 || x+w > f.w || y+h > f.h {
					return tools.Result{}, fmt.Errorf("the area %d,%d %d×%d isn't inside the latest screenshot, which is %d×%d pixels", x, y, w, h, f.w, f.h)
				}
				// The area in screen units, from the corner of what the
				// screenshot zoomed into shows.
				ux := func(px int) int { return px * f.area.W / f.w }
				uy := func(py int) int { return py * f.area.H / f.h }
				zoom := rect{f.area.X - f.source.X + ux(x), f.area.Y - f.source.Y + uy(y), max(1, ux(x+w)-ux(x)), max(1, uy(y+h)-uy(y))}
				return t.d.take(ctx, be, f.window, f.title, zoom)
			}
			if name == "" {
				return t.d.take(ctx, be, 0, "", rect{})
			}
			ws, err := be.windows(ctx)
			if err != nil {
				return tools.Result{}, err
			}
			w, err := pick(ws, name)
			if err != nil {
				return tools.Result{}, err
			}
			if w.Minimized {
				return tools.Result{}, fmt.Errorf("the window %q is minimized: restore it first, as from the taskbar or the dock", w.Title)
			}
			title := fmt.Sprintf("%q (%s)", w.Title, orDash(w.App))
			res, err := t.d.take(ctx, be, w.ID, title, rect{})
			if err == nil && !w.Focused {
				// Models took a window's screenshot for bringing it forward.
				res.Output += " The window isn't in front, and a screenshot changes nothing on the screen: desktop_focus brings it to the front, as a click in it does."
			}
			return res, err
		})
	}
	return call, nil
}

// settle is how long an action's screenshot waits for the screen to
// change.
var settle = 500 * time.Millisecond

// after takes the screenshot that comes after an action, of what the
// latest one showed.
func (d *Desktop) after(ctx context.Context, be backend, done string) (tools.Result, error) {
	select {
	case <-ctx.Done():
		return tools.Result{}, ctx.Err()
	case <-time.After(settle):
	}
	var res tools.Result
	var err error
	if f := d.frame; f != nil {
		res, err = d.take(ctx, be, f.window, f.title, f.zoom)
	} else {
		res, err = d.take(ctx, be, 0, "", rect{})
	}
	if err != nil {
		return tools.Result{Output: done + " The screenshot after it failed: " + err.Error(), Display: "done", Warn: true}, nil
	}
	res.Output = done + " " + res.Output
	return res, nil
}

// Focus is the desktop_focus tool.
type Focus struct{ d *Desktop }

func (Focus) Name() string        { return "desktop_focus" }
func (Focus) Kind() tools.Kind    { return tools.Execute }
func (Focus) Description() string { return prompt.Tool("desktop_focus") }
func (Focus) Params() []tools.Param {
	return []tools.Param{
		{Name: "window", Type: "string", Required: true, Description: "The window's id from desktop_windows, or part of its title or app."},
		{Name: "screenshot", Type: "boolean", Description: "true to get a screenshot of the window once it is in front."},
	}
}

func (t Focus) Prepare(_ context.Context, _ *tools.Env, args tools.Args) (*tools.Call, error) {
	name := strings.TrimSpace(args.String("window"))
	if name == "" {
		return nil, errors.New("window names the window: its id from desktop_windows, or part of its title or app")
	}
	shoot := args.Bool("screenshot")
	call := acting(&tools.Call{Kind: tools.Execute, Summary: "desktop_focus " + name,
		Preview: "The model brings a window to the front: " + name + "."})
	call.Run = func(ctx context.Context) (tools.Result, error) {
		return t.d.use(ctx, func(be backend) (tools.Result, error) {
			ws, err := be.windows(ctx)
			if err != nil {
				return tools.Result{}, err
			}
			w, err := pick(ws, name)
			if err != nil {
				return tools.Result{}, err
			}
			if err := be.focus(ctx, w.ID); err != nil {
				return tools.Result{}, err
			}
			t.d.moved = true
			title := fmt.Sprintf("%q (%s)", w.Title, orDash(w.App))
			done := "Done: the window " + title + " is in front and has the keyboard focus."
			if !shoot {
				return tools.Result{Output: done, Display: "in front"}, nil
			}
			if err := pause(ctx, settle); err != nil {
				return tools.Result{}, err
			}
			res, err := t.d.take(ctx, be, w.ID, title, rect{})
			if err != nil {
				return tools.Result{Output: done + " The screenshot after it failed: " + err.Error(), Display: "in front", Warn: true}, nil
			}
			res.Output = done + " " + res.Output
			return res, nil
		})
	}
	return call, nil
}

// Mouse is the desktop_mouse tool.
type Mouse struct{ d *Desktop }

func (Mouse) Name() string        { return "desktop_mouse" }
func (Mouse) Kind() tools.Kind    { return tools.Execute }
func (Mouse) Description() string { return prompt.Tool("desktop_mouse") }
func (Mouse) Params() []tools.Param {
	return []tools.Param{
		{Name: "action", Type: "string", Required: true, Description: "move, click, double_click, triple_click, right_click, middle_click, drag or scroll."},
		{Name: "x", Type: "integer", Description: "Pixels from the left of the latest screenshot; a click or scroll without x and y happens where the pointer is."},
		{Name: "y", Type: "integer", Description: "Pixels from the top of the latest screenshot."},
		{Name: "to_x", Type: "integer", Description: "For drag: where it ends, in the same pixels."},
		{Name: "to_y", Type: "integer", Description: "For drag: where it ends."},
		{Name: "direction", Type: "string", Description: "For scroll: up, down, left or right."},
		{Name: "amount", Type: "integer", Description: "For scroll: notches of the wheel, 3 if left out."},
		{Name: "hold", Type: "string", Description: "Keys held down during the action, such as ctrl or shift+alt."},
		{Name: "screenshot", Type: "boolean", Description: "true to get a new screenshot of the same view after the action."},
	}
}

var mouseActions = map[string]mouseAction{
	"move":            {Kind: "move"},
	"mouse_move":      {Kind: "move"},
	"click":           {Kind: "click", Button: buttonLeft, Clicks: 1},
	"left_click":      {Kind: "click", Button: buttonLeft, Clicks: 1},
	"double_click":    {Kind: "click", Button: buttonLeft, Clicks: 2},
	"triple_click":    {Kind: "click", Button: buttonLeft, Clicks: 3},
	"right_click":     {Kind: "click", Button: buttonRight, Clicks: 1},
	"middle_click":    {Kind: "click", Button: buttonMiddle, Clicks: 1},
	"drag":            {Kind: "drag", Button: buttonLeft},
	"left_click_drag": {Kind: "drag", Button: buttonLeft},
	"scroll":          {Kind: "scroll"},
}

func (t Mouse) Prepare(_ context.Context, _ *tools.Env, args tools.Args) (*tools.Call, error) {
	name := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(args.String("action"))))
	a, ok := mouseActions[name]
	if !ok {
		return nil, fmt.Errorf("action is move, click, double_click, triple_click, right_click, middle_click, drag or scroll, not %q", args.String("action"))
	}
	hold, err := parseMods(args.String("hold"))
	if err != nil {
		return nil, err
	}
	a.Hold = hold
	a.At = args.Has("x") || args.Has("y")
	if a.At && !(args.Has("x") && args.Has("y")) {
		return nil, errors.New("give x and y together")
	}
	if !a.At && (a.Kind == "move" || a.Kind == "drag") {
		return nil, fmt.Errorf("%s needs x and y", name)
	}
	x, y := args.Int("x", 0), args.Int("y", 0)
	toX, toY := args.Int("to_x", 0), args.Int("to_y", 0)
	if a.Kind == "drag" && !(args.Has("to_x") && args.Has("to_y")) {
		return nil, errors.New("drag needs to_x and to_y, where it ends")
	}
	what := strings.ReplaceAll(name, "_", " ")
	if a.Kind == "scroll" {
		amount := args.Int("amount", 3)
		if amount < 1 || amount > 50 {
			return nil, errors.New("amount is a number of notches from 1 to 50")
		}
		switch strings.ToLower(strings.TrimSpace(args.String("direction"))) {
		case "up":
			a.DY = -amount
		case "down":
			a.DY = amount
		case "left":
			a.DX = -amount
		case "right":
			a.DX = amount
		default:
			return nil, errors.New("scroll needs a direction: up, down, left or right")
		}
		what = fmt.Sprintf("scroll %s %d", strings.ToLower(strings.TrimSpace(args.String("direction"))), amount)
	}
	summary := "desktop_mouse " + what
	if a.At {
		summary += fmt.Sprintf(" at %d,%d", x, y)
	}
	if a.Kind == "drag" {
		summary += fmt.Sprintf(" to %d,%d", toX, toY)
	}
	if len(hold) > 0 {
		summary += " holding " + strings.Join(hold, "+")
	}
	preview := "The model uses your mouse: " + summary[len("desktop_mouse "):] + "."
	if f := t.d.latest(); f != nil && a.At {
		preview += fmt.Sprintf("\nx and y are pixels of the latest screenshot, of %s.", f.what())
	}
	shoot := args.Bool("screenshot")
	call := acting(&tools.Call{Kind: tools.Execute, Summary: summary, Preview: preview})
	call.Run = func(ctx context.Context) (tools.Result, error) {
		return t.d.use(ctx, func(be backend) (tools.Result, error) {
			if a.At {
				f := t.d.frame
				if f == nil {
					return tools.Result{}, errors.New("take a screenshot first: x and y are pixels of the latest desktop_screenshot. To bring a window to the front, use desktop_focus")
				}
				points := [][2]int{{x, y}}
				if a.Kind == "drag" {
					points = append(points, [2]int{toX, toY})
				}
				for _, p := range points {
					if p[0] < 0 || p[1] < 0 || p[0] >= f.w || p[1] >= f.h {
						return tools.Result{}, fmt.Errorf("%d,%d is outside the latest screenshot, which is %d×%d pixels", p[0], p[1], f.w, f.h)
					}
				}
				area, err := f.now(ctx, be, true)
				if err != nil {
					return tools.Result{}, err
				}
				a.X, a.Y = f.point(area, x, y)
				a.ToX, a.ToY = f.point(area, toX, toY)
			}
			if err := be.mouse(ctx, a); err != nil {
				return tools.Result{}, err
			}
			done := "Done: " + what + "."
			if shoot {
				return t.d.after(ctx, be, done)
			}
			return tools.Result{Output: done, Display: "done"}, nil
		})
	}
	return call, nil
}

// Keys is the desktop_keys tool.
type Keys struct{ d *Desktop }

func (Keys) Name() string        { return "desktop_keys" }
func (Keys) Kind() tools.Kind    { return tools.Execute }
func (Keys) Description() string { return prompt.Tool("desktop_keys") }
func (Keys) Params() []tools.Param {
	return []tools.Param{
		{Name: "text", Type: "string", Description: "Text to type, as it is."},
		{Name: "keys", Type: "string", Description: "Keys to press after the text: combinations such as ctrl+s, enter or alt+f4, several separated by spaces."},
		{Name: "screenshot", Type: "boolean", Description: "true to get a new screenshot of the same view afterwards."},
	}
}

// maxTyped is the most text one desktop_keys call types.
const maxTyped = 10000

func (t Keys) Prepare(_ context.Context, _ *tools.Env, args tools.Args) (*tools.Call, error) {
	text, keyList := args.String("text"), strings.TrimSpace(args.String("keys"))
	if text == "" && keyList == "" {
		return nil, errors.New("give text to type, keys to press, or both")
	}
	if len([]rune(text)) > maxTyped {
		return nil, fmt.Errorf("text is %d characters; one call types at most %d", len([]rune(text)), maxTyped)
	}
	combos, err := parseKeys(keyList)
	if err != nil {
		return nil, err
	}
	var parts, preview []string
	if text != "" {
		parts = append(parts, strconv.Quote(clip(text, 60)))
		preview = append(preview, "Type: "+text)
	}
	if keyList != "" {
		parts = append(parts, keyList)
		preview = append(preview, "Press: "+keyList)
	}
	shoot := args.Bool("screenshot")
	call := acting(&tools.Call{Kind: tools.Execute, Summary: "desktop_keys " + strings.Join(parts, " then "),
		Preview: "The keys go to the window that has the focus.\n" + strings.Join(preview, "\n")})
	call.Run = func(ctx context.Context) (tools.Result, error) {
		return t.d.use(ctx, func(be backend) (tools.Result, error) {
			// The keys go to the window of the latest screenshot, if it was
			// one, unless desktop_focus picked another since.
			if f := t.d.frame; f != nil && f.window != 0 && !t.d.moved {
				if _, err := f.now(ctx, be, true); err != nil {
					return tools.Result{}, err
				}
			}
			if text != "" {
				if err := be.typeText(ctx, text); err != nil {
					return tools.Result{}, err
				}
			}
			if len(combos) > 0 {
				if err := be.keys(ctx, combos); err != nil {
					return tools.Result{}, err
				}
			}
			done := "Done: " + strings.Join(parts, " then ") + "."
			if shoot {
				return t.d.after(ctx, be, done)
			}
			return tools.Result{Output: done, Display: "done"}, nil
		})
	}
	return call, nil
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// injector is the mouse at its simplest, which perform drives: Windows and
// X11 have one.
type injector interface {
	moveTo(x, y int) error
	button(b int, down bool) error
	wheel(dx, dy int) error // one notch: -1, 0 or 1 each
	modifier(name string, down bool) error
}

// pause waits between the steps of an action, so programs see them apart.
func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// perform does a mouse action through an injector.
func perform(ctx context.Context, in injector, a mouseAction) (err error) {
	for i, m := range a.Hold {
		if err := in.modifier(m, true); err != nil {
			for _, held := range a.Hold[:i] {
				in.modifier(held, false)
			}
			return err
		}
	}
	defer func() {
		for i := len(a.Hold) - 1; i >= 0; i-- {
			if e := in.modifier(a.Hold[i], false); err == nil {
				err = e
			}
		}
	}()
	if a.At {
		if err := in.moveTo(a.X, a.Y); err != nil {
			return err
		}
		if a.Kind != "move" {
			if err := pause(ctx, 30*time.Millisecond); err != nil {
				return err
			}
		}
	}
	switch a.Kind {
	case "click":
		for i := range max(1, a.Clicks) {
			if i > 0 {
				if err := pause(ctx, 40*time.Millisecond); err != nil {
					return err
				}
			}
			if err := in.button(a.Button, true); err != nil {
				return err
			}
			pause(ctx, 15*time.Millisecond)
			if err := in.button(a.Button, false); err != nil {
				return err
			}
		}
	case "drag":
		if err := in.button(a.Button, true); err != nil {
			return err
		}
		const steps = 12
		for i := 1; i <= steps && err == nil; i++ {
			pause(ctx, 15*time.Millisecond)
			err = in.moveTo(a.X+(a.ToX-a.X)*i/steps, a.Y+(a.ToY-a.Y)*i/steps)
		}
		pause(ctx, 40*time.Millisecond)
		if e := in.button(a.Button, false); err == nil {
			err = e
		}
		return err
	case "scroll":
		for n := range max(abs(a.DX), abs(a.DY)) {
			if n > 0 {
				pause(ctx, 20*time.Millisecond)
			}
			dx, dy := 0, 0
			if n < abs(a.DX) {
				dx = sign(a.DX)
			}
			if n < abs(a.DY) {
				dy = sign(a.DY)
			}
			if err := in.wheel(dx, dy); err != nil {
				return err
			}
		}
	}
	return nil
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

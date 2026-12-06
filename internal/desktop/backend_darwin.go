//go:build darwin

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// On macOS the desktop is the system's own programs: screencapture takes
// the screenshots, and osascript runs JavaScript for Automation, whose
// bridge to Core Graphics lists the windows and posts mouse and key events.
// Places are points, which a Retina screen draws with two pixels each.
//
// macOS asks the user once for each: Screen Recording for screenshots and
// window titles, Accessibility for the mouse and keys, and Automation of
// System Events for typing text. It grants them to the terminal app.

const (
	screencapture = "/usr/sbin/screencapture"
	osascript     = "/usr/bin/osascript"
)

var untitledNote = "macOS shows window titles only to apps allowed to record the screen: if every title is empty, allow the terminal app in System Settings › Privacy & Security › Screen & System Audio Recording."

func supported() string { return "" }

func openBackend(env []string) (backend, error) { return macDesktop{env}, nil }

type macDesktop struct{ env []string }

func (macDesktop) close() {}

// run runs one of the system's programs and returns what it printed.
func (m macDesktop) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = m.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s: %s", filepath.Base(name), msg)
	}
	return out, nil
}

// jxa runs a JavaScript for Automation script, whose run function gets arg
// as JSON and returns JSON, which goes into out.
func (m macDesktop) jxa(ctx context.Context, script string, arg, out any) error {
	payload, err := json.Marshal(arg)
	if err != nil {
		return err
	}
	res, err := m.run(ctx, osascript, "-l", "JavaScript", "-e", script, string(payload))
	if err != nil {
		if strings.Contains(err.Error(), "accessibility") {
			return errors.New("macOS lets the terminal app move the mouse and type only with Accessibility permission: allow it in System Settings › Privacy & Security › Accessibility, then try again")
		}
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(bytes.TrimSpace(res), out); err != nil {
		return fmt.Errorf("osascript's answer: %w", err)
	}
	return nil
}

// capture runs screencapture with args and reads the PNG it writes.
func (m macDesktop) capture(ctx context.Context, args ...string) (*image.RGBA, error) {
	dir, err := os.MkdirTemp("", "debbie-shot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "shot.png")
	if _, err := m.run(ctx, screencapture, append(append([]string{"-x", "-t", "png"}, args...), file)...); err != nil {
		return nil, err
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, errors.New("screencapture wrote no picture: is the screen locked?")
	}
	defer f.Close()
	src, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("screencapture's picture: %w", err)
	}
	img := image.NewRGBA(src.Bounds().Sub(src.Bounds().Min))
	draw.Draw(img, img.Bounds(), src, src.Bounds().Min, draw.Src)
	opaque(img)
	return img, nil
}

const displayScript = `ObjC.import('CoreGraphics');
function run() {
  const b = $.CGDisplayBounds($.CGMainDisplayID());
  return JSON.stringify({x: b.origin.x, y: b.origin.y, w: b.size.width, h: b.size.height});
}`

func (m macDesktop) screen(ctx context.Context) (shot, error) {
	var b struct{ X, Y, W, H float64 }
	if err := m.jxa(ctx, displayScript, nil, &b); err != nil {
		return shot{}, err
	}
	img, err := m.capture(ctx, "-m") // the main display, which the dock and menu bar are on
	if err != nil {
		return shot{}, err
	}
	return shot{img, rect{int(b.X), int(b.Y), int(b.W), int(b.H)}}, nil
}

const windowsScript = `ObjC.import('CoreGraphics');
ObjC.import('AppKit');
function run() {
  const list = ObjC.deepUnwrap(ObjC.castRefToObject($.CGWindowListCopyWindowInfo(1 | 16, 0))) || [];
  let front = -1;
  try { front = $.NSWorkspace.sharedWorkspace.frontmostApplication.processIdentifier; } catch (e) {}
  let focused = false;
  const out = [];
  for (const w of list) {
    if (w.kCGWindowLayer !== 0) continue;
    const b = w.kCGWindowBounds || {};
    const f = !focused && w.kCGWindowOwnerPID === front;
    if (f) focused = true;
    out.push({id: w.kCGWindowNumber, pid: w.kCGWindowOwnerPID, app: w.kCGWindowOwnerName || '', title: w.kCGWindowName || '',
      x: b.X || 0, y: b.Y || 0, w: b.Width || 0, h: b.Height || 0, focused: f});
  }
  return JSON.stringify(out);
}`

// macWindow is a window as the windows script lists it.
type macWindow struct {
	ID         uint64
	PID        int
	App, Title string
	X, Y, W, H float64
	Focused    bool
}

func (m macDesktop) list(ctx context.Context) ([]macWindow, error) {
	var list []macWindow
	if err := m.jxa(ctx, windowsScript, nil, &list); err != nil {
		return nil, err
	}
	return list, nil
}

func (m macDesktop) windows(ctx context.Context) ([]window, error) {
	list, err := m.list(ctx)
	if err != nil {
		return nil, err
	}
	ws := make([]window, 0, len(list))
	for _, w := range list {
		ws = append(ws, window{ID: w.ID, App: w.App, Title: w.Title, Area: rect{int(w.X), int(w.Y), int(w.W), int(w.H)}, Focused: w.Focused})
	}
	return ws, nil
}

// focusScript makes a window's app the active one and raises the window:
// macOS 14 may refuse an app activating another, so System Events, which
// the user allows for the mouse and keys anyway, sets it frontmost too.
const focusScript = `ObjC.import('AppKit');
function run(argv) {
  const a = JSON.parse(argv[0]);
  const app = $.NSRunningApplication.runningApplicationWithProcessIdentifier(a.pid);
  if (!app || app.isNil()) throw new Error('the app is gone');
  app.unhide;
  app.activateWithOptions(3);
  try {
    const p = Application('System Events').processes.whose({unixId: a.pid})[0];
    p.frontmost = true;
    const ws = p.windows.whose({name: a.title});
    if (ws.length > 0) ws[0].actions.byName('AXRaise').perform();
  } catch (e) {}
  delay(0.2);
  return JSON.stringify({front: $.NSWorkspace.sharedWorkspace.frontmostApplication.processIdentifier});
}`

func (m macDesktop) focus(ctx context.Context, id uint64) error {
	list, err := m.list(ctx)
	if err != nil {
		return err
	}
	for _, w := range list {
		if w.ID != id {
			continue
		}
		var out struct{ Front int }
		if err := m.jxa(ctx, focusScript, map[string]any{"pid": w.PID, "title": w.Title}, &out); err != nil {
			return err
		}
		if out.Front != w.PID {
			return fmt.Errorf("macOS didn't bring %s to the front: allow the terminal app in System Settings › Privacy & Security › Accessibility and Automation", w.App)
		}
		return nil
	}
	return fmt.Errorf("window %d isn't on the screen: desktop_windows lists the open ones", id)
}

func (m macDesktop) windowShot(ctx context.Context, id uint64) (shot, error) {
	ws, err := m.windows(ctx)
	if err != nil {
		return shot{}, err
	}
	for _, w := range ws {
		if w.ID != id {
			continue
		}
		img, err := m.capture(ctx, "-o", "-l", fmt.Sprint(id)) // -o: without the shadow
		if err != nil {
			return shot{}, err
		}
		return shot{img, w.Area}, nil
	}
	return shot{}, fmt.Errorf("window %d isn't on the screen: desktop_windows lists the open ones", id)
}

const cursorScript = `ObjC.import('CoreGraphics');
function run() {
  const p = $.CGEventGetLocation($.CGEventCreate(null));
  return JSON.stringify({x: p.x, y: p.y});
}`

func (m macDesktop) cursor(ctx context.Context) (int, int, bool) {
	var p struct{ X, Y float64 }
	if err := m.jxa(ctx, cursorScript, nil, &p); err != nil {
		return 0, 0, false
	}
	return int(p.X), int(p.Y), true
}

// The events' flags for the modifiers, and the key codes of the modifiers
// themselves.
const eventsScript = `ObjC.import('CoreGraphics');
ObjC.import('ApplicationServices');
const FLAGS = {shift: 0x20000, ctrl: 0x40000, alt: 0x80000, super: 0x100000};
const MODKEYS = {shift: 56, ctrl: 59, alt: 58, super: 55};
function flagsOf(mods) { return (mods || []).reduce((f, m) => f | FLAGS[m], 0); }
function key(code, down, flags) {
  const e = $.CGEventCreateKeyboardEvent(null, code, down);
  $.CGEventSetFlags(e, flags);
  $.CGEventPost(0, e);
}
function mods(list, down) {
  let f = 0;
  const order = down ? list : list.slice().reverse();
  for (const m of order) {
    if (down) f |= FLAGS[m];
    key(MODKEYS[m], down, down ? f : 0);
  }
}
function mouse(a) {
  const btn = {1: 0, 3: 1, 2: 2}[a.button || 1];
  const DOWN = {0: 1, 1: 3, 2: 25}[btn], UP = {0: 2, 1: 4, 2: 26}[btn], DRAG = {0: 6, 1: 7, 2: 27}[btn];
  const flags = flagsOf(a.hold);
  function post(type, x, y, clicks) {
    const e = $.CGEventCreateMouseEvent(null, type, {x: x, y: y}, btn);
    if (clicks) $.CGEventSetIntegerValueField(e, 1, clicks);
    $.CGEventSetFlags(e, flags);
    $.CGEventPost(0, e);
  }
  let x = a.x, y = a.y;
  if (!a.at) { const p = $.CGEventGetLocation($.CGEventCreate(null)); x = p.x; y = p.y; }
  mods(a.hold || [], true);
  if (a.at || a.kind === 'move') { post(5, x, y, 0); delay(0.03); }
  if (a.kind === 'click') {
    for (let i = 1; i <= Math.max(1, a.clicks); i++) {
      post(DOWN, x, y, i); delay(0.015); post(UP, x, y, i); delay(0.04);
    }
  } else if (a.kind === 'drag') {
    post(DOWN, x, y, 1);
    for (let i = 1; i <= 12; i++) { delay(0.015); post(DRAG, x + (a.toX - x) * i / 12, y + (a.toY - y) * i / 12, 0); }
    delay(0.04);
    post(UP, a.toX, a.toY, 1);
  } else if (a.kind === 'scroll') {
    for (let n = 0; n < Math.max(Math.abs(a.dx), Math.abs(a.dy)); n++) {
      const dy = n < Math.abs(a.dy) ? -Math.sign(a.dy) * 3 : 0, dx = n < Math.abs(a.dx) ? -Math.sign(a.dx) * 3 : 0;
      let e;
      try { e = $.CGEventCreateScrollWheelEvent2(null, 1, 2, dy, dx, 0); } catch (err) { e = $.CGEventCreateScrollWheelEvent(null, 1, 2, dy, dx); }
      $.CGEventSetFlags(e, flags);
      $.CGEventPost(0, e);
      delay(0.02);
    }
  }
  mods(a.hold || [], false);
}
function run(argv) {
  if (!$.AXIsProcessTrusted()) throw new Error('accessibility');
  const a = JSON.parse(argv[0]);
  if (a.mouse) mouse(a.mouse);
  for (const c of a.combos || []) {
    mods(c.mods, true);
    const f = flagsOf(c.mods);
    key(c.code, true, f); delay(0.01); key(c.code, false, f);
    mods(c.mods, false);
    delay(0.03);
  }
  return '{}';
}`

func (m macDesktop) mouse(ctx context.Context, a mouseAction) error {
	return m.jxa(ctx, eventsScript, map[string]any{"mouse": a}, nil)
}

// macCodes are the key codes of the keys of a US keyboard, which macOS
// names by their place.
var macCodes = map[string]int{
	"a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9, "b": 11, "q": 12,
	"w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19, "3": 20, "4": 21, "6": 22, "5": 23,
	"=": 24, "9": 25, "7": 26, "-": 27, "8": 28, "0": 29, "]": 30, "o": 31, "u": 32, "[": 33, "i": 34,
	"p": 35, "l": 37, "j": 38, "'": 39, "k": 40, ";": 41, "\\": 42, ",": 43, "/": 44, "n": 45, "m": 46,
	".": 47, "`": 50,
	"enter": 36, "tab": 48, "space": 49, "backspace": 51, "escape": 53, "delete": 117, "insert": 114,
	"home": 115, "end": 119, "pageup": 116, "pagedown": 121,
	"left": 123, "right": 124, "down": 125, "up": 126, "capslock": 57,
	"shift": 56, "ctrl": 59, "alt": 58, "super": 55,
	"f1": 122, "f2": 120, "f3": 99, "f4": 118, "f5": 96, "f6": 97, "f7": 98, "f8": 100, "f9": 101,
	"f10": 109, "f11": 103, "f12": 111, "f13": 105, "f14": 107, "f15": 113, "f16": 106, "f17": 64,
	"f18": 79, "f19": 80, "f20": 90,
}

func (m macDesktop) keys(ctx context.Context, combos []combo) error {
	type pressed struct {
		Mods []string `json:"mods"`
		Code int      `json:"code"`
	}
	var list []pressed
	for _, c := range combos {
		key, mods := c.Key, c.Mods
		if r := []rune(key); len(r) == 1 {
			if base, ok := usShifted[r[0]]; ok {
				key, mods = string(base), append(mods[:len(mods):len(mods)], "shift")
			}
		}
		code, ok := macCodes[key]
		if !ok {
			return fmt.Errorf("macOS has no key %q: type it as text", c.Key)
		}
		list = append(list, pressed{mods, code})
	}
	return m.jxa(ctx, eventsScript, map[string]any{"combos": list}, nil)
}

const typeScript = `function run(argv) {
  const se = Application('System Events');
  const lines = JSON.parse(argv[0]).split('\n');
  lines.forEach((line, i) => {
    if (i > 0) se.keyCode(36);
    if (line) se.keystroke(line);
  });
  return '{}';
}`

func (m macDesktop) typeText(ctx context.Context, text string) error {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if err := m.jxa(ctx, typeScript, text, nil); err != nil {
		if strings.Contains(err.Error(), "-1743") || strings.Contains(err.Error(), "-25211") || strings.Contains(err.Error(), "not allowed") {
			return errors.New("macOS didn't let the terminal app type through System Events: allow it in System Settings › Privacy & Security › Accessibility and Automation, then try again")
		}
		return err
	}
	return nil
}

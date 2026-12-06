//go:build windows

package desktop

import (
	"context"
	"errors"
	"fmt"
	"image"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

// On Windows the desktop is Win32's: GDI captures the screen, PrintWindow
// a window even when others cover it, and SendInput moves the mouse and
// types. Every call runs per-monitor DPI aware, so screenshots, window
// places and the pointer are all physical pixels, on every monitor.

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	dwmapi   = syscall.NewLazyDLL("dwmapi.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procSetThreadDpiAwarenessContext = user32.NewProc("SetThreadDpiAwarenessContext")
	procGetSystemMetrics             = user32.NewProc("GetSystemMetrics")
	procGetDC                        = user32.NewProc("GetDC")
	procReleaseDC                    = user32.NewProc("ReleaseDC")
	procEnumWindows                  = user32.NewProc("EnumWindows")
	procGetWindowTextW               = user32.NewProc("GetWindowTextW")
	procIsWindow                     = user32.NewProc("IsWindow")
	procIsWindowVisible              = user32.NewProc("IsWindowVisible")
	procIsIconic                     = user32.NewProc("IsIconic")
	procGetWindow                    = user32.NewProc("GetWindow")
	procGetWindowLongW               = user32.NewProc("GetWindowLongW")
	procGetWindowRect                = user32.NewProc("GetWindowRect")
	procGetWindowThreadProcessId     = user32.NewProc("GetWindowThreadProcessId")
	procGetForegroundWindow          = user32.NewProc("GetForegroundWindow")
	procPrintWindow                  = user32.NewProc("PrintWindow")
	procGetCursorPos                 = user32.NewProc("GetCursorPos")
	procSetCursorPos                 = user32.NewProc("SetCursorPos")
	procSendInput                    = user32.NewProc("SendInput")
	procVkKeyScanW                   = user32.NewProc("VkKeyScanW")
	procMapVirtualKeyW               = user32.NewProc("MapVirtualKeyW")
	procShowWindow                   = user32.NewProc("ShowWindow")
	procSetForegroundWindow          = user32.NewProc("SetForegroundWindow")
	procBringWindowToTop             = user32.NewProc("BringWindowToTop")
	procAttachThreadInput            = user32.NewProc("AttachThreadInput")
	procSwitchToThisWindow           = user32.NewProc("SwitchToThisWindow")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procGdiFlush           = gdi32.NewProc("GdiFlush")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procBitBlt             = gdi32.NewProc("BitBlt")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procDeleteDC           = gdi32.NewProc("DeleteDC")

	procDwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")

	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	procGetCurrentThreadId         = kernel32.NewProc("GetCurrentThreadId")
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	srcCopy    = 0x00CC0020
	captureBlt = 0x40000000

	pwRenderFullContent = 2 // PrintWindow draws what DirectComposition draws too

	dwmaExtendedFrameBounds = 9
	dwmaCloaked             = 14

	gwOwner          = 4
	wsExToolWindow   = 0x00000080
	wsExAppWindow    = 0x00040000
	wsExNoActivate   = 0x08000000
	processQueryInfo = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	swRestore        = 9

	inputMouse    = 0
	inputKeyboard = 1

	mouseMove       = 0x0001
	mouseLeftDown   = 0x0002
	mouseLeftUp     = 0x0004
	mouseRightDown  = 0x0008
	mouseRightUp    = 0x0010
	mouseMiddleDown = 0x0020
	mouseMiddleUp   = 0x0040
	mouseWheel      = 0x0800
	mouseHWheel     = 0x1000
	mouseVirtual    = 0x4000
	mouseAbsolute   = 0x8000
	wheelDelta      = 120

	keyExtended = 0x0001
	keyUp       = 0x0002
	keyUnicode  = 0x0004
)

// The DPI awareness contexts, which are handles of -4 and -3.
var (
	perMonitorAwareV2 = ^uintptr(3)
	perMonitorAware   = ^uintptr(2)
	gwlExStyle        = ^uintptr(19) // -20
)

var untitledNote = ""

func supported() string { return "" }

func openBackend([]string) (backend, error) { return winDesktop{}, nil }

type winDesktop struct{}

func (winDesktop) close() {}

type winRect struct{ Left, Top, Right, Bottom int32 }

func (r winRect) rect() rect {
	return rect{int(r.Left), int(r.Top), int(r.Right - r.Left), int(r.Bottom - r.Top)}
}

type winPoint struct{ X, Y int32 }

// dpiAware runs f on a thread that is per-monitor DPI aware.
func dpiAware(f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if procSetThreadDpiAwarenessContext.Find() == nil {
		old, _, _ := procSetThreadDpiAwarenessContext.Call(perMonitorAwareV2)
		if old == 0 {
			old, _, _ = procSetThreadDpiAwarenessContext.Call(perMonitorAware)
		}
		if old != 0 {
			defer procSetThreadDpiAwarenessContext.Call(old)
		}
	}
	return f()
}

func metric(i uintptr) int {
	v, _, _ := procGetSystemMetrics.Call(i)
	return int(int32(v))
}

func (winDesktop) screen(context.Context) (s shot, err error) {
	err = dpiAware(func() error {
		area := rect{metric(smXVirtualScreen), metric(smYVirtualScreen), metric(smCXVirtualScreen), metric(smCYVirtualScreen)}
		if area.empty() {
			return errors.New("Windows reports no screen")
		}
		img, err := grab(area.W, area.H, func(mem, screen uintptr) bool {
			r, _, _ := procBitBlt.Call(mem, 0, 0, uintptr(area.W), uintptr(area.H), screen, uintptr(area.X), uintptr(area.Y), srcCopy|captureBlt)
			return r != 0
		})
		s = shot{img, area}
		return err
	})
	return s, err
}

// grab draws into a bitmap of w×h pixels and reads it. The bitmap is a
// DIB section, whose pixels Windows keeps where debbie can read them:
// GetDIBits fails to copy more than a megabyte or so into Go's memory.
func grab(w, h int, draw func(mem, screen uintptr) bool) (*image.RGBA, error) {
	screen, _, _ := procGetDC.Call(0)
	if screen == 0 {
		return nil, errors.New("Windows didn't give the screen to read (is the session locked?)")
	}
	defer procReleaseDC.Call(0, screen)
	mem, _, _ := procCreateCompatibleDC.Call(screen)
	if mem == 0 {
		return nil, errors.New("couldn't make a bitmap to capture into")
	}
	defer procDeleteDC.Call(mem)
	type bitmapInfoHeader struct {
		Size                         uint32
		Width, Height                int32
		Planes, BitCount             uint16
		Compression, SizeImage       uint32
		XPelsPerMeter, YPelsPerMeter int32
		ClrUsed, ClrImportant        uint32
	}
	var info struct {
		hdr    bitmapInfoHeader
		colors [4]uint32
	}
	info.hdr = bitmapInfoHeader{Size: uint32(unsafe.Sizeof(bitmapInfoHeader{})), Width: int32(w), Height: -int32(h), Planes: 1, BitCount: 32}
	var bits *byte
	bmp, _, _ := procCreateDIBSection.Call(mem, uintptr(unsafe.Pointer(&info)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return nil, fmt.Errorf("couldn't make a bitmap of %d×%d pixels", w, h)
	}
	defer procDeleteObject.Call(bmp)
	old, _, _ := procSelectObject.Call(mem, bmp)
	ok := draw(mem, screen)
	procGdiFlush.Call()
	procSelectObject.Call(mem, old)
	if !ok {
		return nil, errors.New("Windows couldn't capture the screen")
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	src, p := unsafe.Slice(bits, w*h*4), img.Pix
	for i := 0; i < len(p); i += 4 {
		p[i], p[i+1], p[i+2], p[i+3] = src[i+2], src[i+1], src[i], 0xff // BGRA to RGBA
	}
	return img, nil
}

var (
	enumMu    sync.Mutex
	enumFound []uintptr
	enumNext  = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		enumFound = append(enumFound, hwnd)
		return 1
	})
)

// topWindows lists the top-level windows, front to back.
func topWindows() []uintptr {
	enumMu.Lock()
	defer enumMu.Unlock()
	enumFound = nil
	procEnumWindows.Call(enumNext, 0)
	return enumFound
}

func windowTitle(h uintptr) string {
	buf := make([]uint16, 512)
	n, _, _ := procGetWindowTextW.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf[:n])
}

func cloaked(h uintptr) bool {
	var v uint32
	r, _, _ := procDwmGetWindowAttribute.Call(h, dwmaCloaked, uintptr(unsafe.Pointer(&v)), 4)
	return r == 0 && v != 0
}

// listed says whether a window is one a person sees and could switch to,
// as Alt+Tab lists them.
func listed(h uintptr) bool {
	if v, _, _ := procIsWindowVisible.Call(h); v == 0 {
		return false
	}
	ex, _, _ := procGetWindowLongW.Call(h, gwlExStyle)
	if ex&wsExToolWindow != 0 || ex&wsExNoActivate != 0 && ex&wsExAppWindow == 0 {
		return false
	}
	if owner, _, _ := procGetWindow.Call(h, gwOwner); owner != 0 && ex&wsExAppWindow == 0 {
		return false
	}
	return !cloaked(h) && windowTitle(h) != ""
}

// frameBounds is the part of a window a person sees: GetWindowRect's
// rectangle has invisible borders for resizing.
func frameBounds(h uintptr) rect {
	var r winRect
	if res, _, _ := procDwmGetWindowAttribute.Call(h, dwmaExtendedFrameBounds, uintptr(unsafe.Pointer(&r)), unsafe.Sizeof(r)); res == 0 {
		return r.rect()
	}
	procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&r)))
	return r.rect()
}

func processName(pid uint32, names map[uint32]string) string {
	if n, ok := names[pid]; ok {
		return n
	}
	name := ""
	if h, err := syscall.OpenProcess(processQueryInfo, false, pid); err == nil {
		buf := make([]uint16, 1024)
		size := uint32(len(buf))
		if r, _, _ := procQueryFullProcessImageNameW.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size))); r != 0 {
			name = filepath.Base(syscall.UTF16ToString(buf[:size]))
		}
		syscall.CloseHandle(h)
	}
	names[pid] = name
	return name
}

func (winDesktop) windows(context.Context) (ws []window, err error) {
	err = dpiAware(func() error {
		fg, _, _ := procGetForegroundWindow.Call()
		names := map[uint32]string{}
		for _, h := range topWindows() {
			if !listed(h) {
				continue
			}
			var pid uint32
			procGetWindowThreadProcessId.Call(h, uintptr(unsafe.Pointer(&pid)))
			icon, _, _ := procIsIconic.Call(h)
			ws = append(ws, window{ID: uint64(h), App: processName(pid, names), Title: windowTitle(h),
				Area: frameBounds(h), Focused: h == fg, Minimized: icon != 0})
		}
		return nil
	})
	return ws, err
}

func (winDesktop) windowShot(_ context.Context, id uint64) (s shot, err error) {
	h := uintptr(id)
	err = dpiAware(func() error {
		if ok, _, _ := procIsWindow.Call(h); ok == 0 {
			return fmt.Errorf("window %d is gone: desktop_windows lists the open ones", id)
		}
		if icon, _, _ := procIsIconic.Call(h); icon != 0 {
			return fmt.Errorf("window %d is minimized: restore it first", id)
		}
		var wr winRect
		procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&wr)))
		whole := wr.rect()
		if whole.empty() {
			return fmt.Errorf("window %d has no size", id)
		}
		img, err := grab(whole.W, whole.H, func(mem, _ uintptr) bool {
			r, _, _ := procPrintWindow.Call(h, mem, pwRenderFullContent)
			return r != 0
		})
		if err != nil || black(img) {
			// Some windows draw nothing for PrintWindow: what the screen
			// shows of them is the next best thing.
			img, err = grab(whole.W, whole.H, func(mem, screen uintptr) bool {
				r, _, _ := procBitBlt.Call(mem, 0, 0, uintptr(whole.W), uintptr(whole.H), screen, uintptr(whole.X), uintptr(whole.Y), srcCopy|captureBlt)
				return r != 0
			})
			if err != nil {
				return err
			}
		}
		s = crop(shot{img, whole}, frameBounds(h).intersect(whole))
		return nil
	})
	return s, err
}

// focus brings a window to the front. Windows lets a program do that only
// when it made the latest input, which the user typing in the terminal is
// not: then debbie joins its thread to the input of the window in front,
// which may (tested 2026-12-06: SetForegroundWindow alone failed, joined it
// worked), and last tries SwitchToThisWindow, as Alt+Tab does.
func (winDesktop) focus(_ context.Context, id uint64) error {
	h := uintptr(id)
	return dpiAware(func() error {
		if ok, _, _ := procIsWindow.Call(h); ok == 0 {
			return fmt.Errorf("window %d is gone: desktop_windows lists the open ones", id)
		}
		if icon, _, _ := procIsIconic.Call(h); icon != 0 {
			procShowWindow.Call(h, swRestore)
		}
		front := func() bool {
			for range 10 {
				if fg, _, _ := procGetForegroundWindow.Call(); fg == h {
					return true
				}
				time.Sleep(30 * time.Millisecond)
			}
			return false
		}
		procSetForegroundWindow.Call(h)
		if front() {
			return nil
		}
		fg, _, _ := procGetForegroundWindow.Call()
		them, _, _ := procGetWindowThreadProcessId.Call(fg, 0)
		me, _, _ := procGetCurrentThreadId.Call()
		if them != 0 && them != me {
			procAttachThreadInput.Call(me, them, 1)
			procBringWindowToTop.Call(h)
			procSetForegroundWindow.Call(h)
			procAttachThreadInput.Call(me, them, 0)
			if front() {
				return nil
			}
		}
		procSwitchToThisWindow.Call(h, 1)
		if front() {
			return nil
		}
		return fmt.Errorf("Windows didn't let debbie bring window %d to the front (its taskbar button may flash instead): clicking its taskbar button does", id)
	})
}

// black says whether an image is all black, as PrintWindow leaves it for
// windows that don't draw for it.
func black(img *image.RGBA) bool {
	for i := 0; i < len(img.Pix); i += 4 {
		if img.Pix[i]|img.Pix[i+1]|img.Pix[i+2] != 0 {
			return false
		}
	}
	return true
}

func (winDesktop) cursor(context.Context) (x, y int, ok bool) {
	dpiAware(func() error {
		var p winPoint
		r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&p)))
		x, y, ok = int(p.X), int(p.Y), r != 0
		return nil
	})
	return x, y, ok
}

// mouseInput and keyInput are SendInput's INPUT, the same size: its union
// is as big as MOUSEINPUT, the largest of its members.
type mouseInput struct {
	typ uint32
	mi  struct {
		dx, dy                 int32
		mouseData, flags, time uint32
		extra                  uintptr
	}
}

type keyInput struct {
	typ uint32
	ki  struct {
		vk, scan    uint16
		flags, time uint32
		extra       uintptr
	}
	_ [8]byte
}

func sendInput[T mouseInput | keyInput](in ...T) error {
	if len(in) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(in[0]))
	if int(n) != len(in) {
		return fmt.Errorf("Windows refused the input (%v); a window that runs as administrator, or the lock screen, takes none from debbie", err)
	}
	return nil
}

func mouseEvent(flags uint32, data int32) mouseInput {
	var m mouseInput
	m.typ = inputMouse
	m.mi.flags, m.mi.mouseData = flags, uint32(data)
	return m
}

type winInjector struct{}

func (winInjector) moveTo(x, y int) error {
	// An absolute move over the virtual screen, which programs see as the
	// mouse moving, then SetCursorPos to land on the exact pixel.
	vx, vy, vw, vh := metric(smXVirtualScreen), metric(smYVirtualScreen), metric(smCXVirtualScreen), metric(smCYVirtualScreen)
	m := mouseEvent(mouseMove|mouseAbsolute|mouseVirtual, 0)
	if vw > 1 && vh > 1 {
		m.mi.dx = int32((x - vx) * 65535 / (vw - 1))
		m.mi.dy = int32((y - vy) * 65535 / (vh - 1))
	}
	if err := sendInput(m); err != nil {
		return err
	}
	if r, _, err := procSetCursorPos.Call(uintptr(x), uintptr(y)); r == 0 {
		return fmt.Errorf("moving the pointer: %v", err)
	}
	return nil
}

func (winInjector) button(b int, down bool) error {
	flags := map[int][2]uint32{
		buttonLeft:   {mouseLeftDown, mouseLeftUp},
		buttonRight:  {mouseRightDown, mouseRightUp},
		buttonMiddle: {mouseMiddleDown, mouseMiddleUp},
	}[b]
	f := flags[1]
	if down {
		f = flags[0]
	}
	return sendInput(mouseEvent(f, 0))
}

func (winInjector) wheel(dx, dy int) error {
	if dy != 0 {
		if err := sendInput(mouseEvent(mouseWheel, int32(-dy*wheelDelta))); err != nil {
			return err
		}
	}
	if dx != 0 {
		return sendInput(mouseEvent(mouseHWheel, int32(dx*wheelDelta)))
	}
	return nil
}

func (winInjector) modifier(name string, down bool) error {
	k, err := vkKey(name)
	if err != nil {
		return err
	}
	return sendInput(k.event(down))
}

func (winDesktop) mouse(ctx context.Context, a mouseAction) error {
	return dpiAware(func() error { return perform(ctx, winInjector{}, a) })
}

// vk is a virtual key, as SendInput presses it.
type vk struct {
	code     uint16
	extended bool
	shift    bool // the character needs shift
}

func (k vk) event(down bool) keyInput {
	var in keyInput
	in.typ = inputKeyboard
	in.ki.vk = k.code
	scan, _, _ := procMapVirtualKeyW.Call(uintptr(k.code), 0)
	in.ki.scan = uint16(scan)
	if k.extended {
		in.ki.flags |= keyExtended
	}
	if !down {
		in.ki.flags |= keyUp
	}
	return in
}

var vkNames = map[string]vk{
	"enter": {code: 0x0d}, "tab": {code: 0x09}, "escape": {code: 0x1b}, "backspace": {code: 0x08},
	"delete": {0x2e, true, false}, "insert": {0x2d, true, false}, "home": {0x24, true, false}, "end": {0x23, true, false},
	"pageup": {0x21, true, false}, "pagedown": {0x22, true, false},
	"left": {0x25, true, false}, "up": {0x26, true, false}, "right": {0x27, true, false}, "down": {0x28, true, false},
	"space": {code: 0x20}, "capslock": {code: 0x14}, "printscreen": {0x2c, true, false}, "menu": {0x5d, true, false},
	"ctrl": {code: 0x11}, "shift": {code: 0x10}, "alt": {code: 0x12}, "super": {0x5b, true, false},
}

// vkKey finds the virtual key of one of our key names.
func vkKey(name string) (vk, error) {
	if k, ok := vkNames[name]; ok {
		return k, nil
	}
	if n, ok := fKey(name); ok {
		return vk{code: uint16(0x70 + n - 1)}, nil
	}
	if r := []rune(name); len(r) == 1 {
		if r[0] >= 'a' && r[0] <= 'z' {
			return vk{code: uint16(r[0] - 'a' + 'A')}, nil
		}
		if r[0] >= '0' && r[0] <= '9' {
			return vk{code: uint16(r[0])}, nil
		}
		if r[0] <= 0xffff {
			res, _, _ := procVkKeyScanW.Call(uintptr(r[0]))
			if v := int16(res); v != -1 {
				return vk{code: uint16(v & 0xff), shift: v>>8&1 != 0}, nil
			}
		}
		return vk{}, fmt.Errorf("no key of this keyboard layout types %q: type it as text", name)
	}
	return vk{}, fmt.Errorf("debbie doesn't know the key %q", name)
}

func (winDesktop) keys(ctx context.Context, combos []combo) error {
	for i, c := range combos {
		if i > 0 {
			if err := pause(ctx, 30*time.Millisecond); err != nil {
				return err
			}
		}
		key, err := vkKey(c.Key)
		if err != nil {
			return err
		}
		mods := c.Mods
		if key.shift && !slices.Contains(mods, "shift") {
			mods = append(mods[:len(mods):len(mods)], "shift")
		}
		var down, up []keyInput
		for _, m := range mods {
			k, _ := vkKey(m)
			down = append(down, k.event(true))
			up = append([]keyInput{k.event(false)}, up...)
		}
		seq := append(append(append(down, key.event(true)), key.event(false)), up...)
		if err := sendInput(seq...); err != nil {
			return err
		}
	}
	return nil
}

func (winDesktop) typeText(ctx context.Context, text string) error {
	var batch []keyInput
	flush := func() error {
		err := sendInput(batch...)
		batch = batch[:0]
		if err == nil {
			err = pause(ctx, 5*time.Millisecond)
		}
		return err
	}
	for i, r := range []rune(text) {
		switch r {
		case '\r':
			continue
		case '\n':
			k := vkNames["enter"]
			batch = append(batch, k.event(true), k.event(false))
		case '\t':
			k := vkNames["tab"]
			batch = append(batch, k.event(true), k.event(false))
		default:
			for _, u := range utf16.Encode([]rune{r}) {
				for _, flags := range []uint32{keyUnicode, keyUnicode | keyUp} {
					var in keyInput
					in.typ = inputKeyboard
					in.ki.scan, in.ki.flags = u, flags
					batch = append(batch, in)
				}
			}
		}
		if i%16 == 15 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

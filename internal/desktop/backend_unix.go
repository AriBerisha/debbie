//go:build !windows && !darwin

package desktop

import (
	"bytes"
	"context"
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

// On Linux and the BSDs the desktop is X11's, through the small client in
// x11.go. A Wayland session runs X11 programs through XWayland, whose
// screen shows only them: there the screenshots of the whole desktop come
// from the compositor's own tool (grim, gnome-screenshot or spectacle)
// when one is installed, and the mouse and keys still go through XWayland,
// which GNOME and KDE let through once the user allows it.

var untitledNote = ""

func supported() string {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return "there is no graphical session: neither DISPLAY nor WAYLAND_DISPLAY is set"
	}
	return ""
}

type unixDesktop struct {
	x       *xConn
	xErr    error
	wayland bool
	env     []string
}

func openBackend(env []string) (backend, error) {
	d := &unixDesktop{wayland: os.Getenv("WAYLAND_DISPLAY") != "", env: env}
	if display := os.Getenv("DISPLAY"); display != "" {
		d.x, d.xErr = dialX11(display)
	} else {
		d.xErr = errors.New("this Wayland session has no XWayland (DISPLAY isn't set), which debbie lists windows and moves the mouse through")
	}
	if d.x == nil && !d.wayland {
		return nil, d.xErr
	}
	return d, nil
}

func (d *unixDesktop) close() {
	if d.x != nil {
		d.x.close()
	}
}

func (d *unixDesktop) needX() (*xConn, error) {
	if d.x == nil {
		return nil, d.xErr
	}
	return d.x, nil
}

func (d *unixDesktop) screen(ctx context.Context) (shot, error) {
	if d.wayland {
		img, err := d.compositorShot(ctx)
		if err != nil && d.x != nil {
			// XWayland's own screen shows no Wayland window, and usually
			// can't be read at all.
			if s, xerr := d.x.screen(); xerr == nil {
				return s, nil
			}
			return shot{}, fmt.Errorf("%w; desktop_screenshot of one X11 app's window works without them", err)
		}
		if err == nil {
			// The compositor's picture covers the outputs XWayland's screen
			// spans, in its own pixels.
			area := rect{0, 0, img.Bounds().Dx(), img.Bounds().Dy()}
			if d.x != nil {
				if root, err := d.x.geometry(d.x.root); err == nil {
					area = root
				}
			}
			return shot{img, area}, nil
		}
		return shot{}, err
	}
	x, err := d.needX()
	if err != nil {
		return shot{}, err
	}
	return x.screen()
}

// compositorShot asks a Wayland compositor's screenshot tool for the whole
// screen.
func (d *unixDesktop) compositorShot(ctx context.Context) (*image.RGBA, error) {
	dir, err := os.MkdirTemp("", "debbie-shot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "shot.png")
	tried := []string{}
	for _, tool := range [][]string{
		{"grim", file},
		{"gnome-screenshot", "-f", file},
		{"spectacle", "-b", "-n", "-f", "-o", file},
	} {
		path, err := exec.LookPath(tool[0])
		if err != nil {
			continue
		}
		tried = append(tried, tool[0])
		cmd := exec.CommandContext(ctx, path, tool[1:]...)
		cmd.Env = d.env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			continue
		}
		f, err := os.Open(file)
		if err != nil {
			continue
		}
		src, err := png.Decode(f)
		f.Close()
		if err != nil {
			continue
		}
		img := image.NewRGBA(src.Bounds().Sub(src.Bounds().Min))
		draw.Draw(img, img.Bounds(), src, src.Bounds().Min, draw.Src)
		opaque(img)
		return img, nil
	}
	if len(tried) == 0 {
		return nil, errors.New("on Wayland, debbie takes screenshots of the whole desktop with grim, gnome-screenshot or spectacle, and none is installed")
	}
	return nil, fmt.Errorf("%s couldn't take a screenshot", strings.Join(tried, " and "))
}

func (d *unixDesktop) windows(context.Context) ([]window, error) {
	x, err := d.needX()
	if err != nil {
		return nil, err
	}
	return x.windows()
}

func (d *unixDesktop) windowShot(_ context.Context, id uint64) (shot, error) {
	x, err := d.needX()
	if err != nil {
		return shot{}, err
	}
	return x.windowShot(id)
}

func (d *unixDesktop) focus(_ context.Context, id uint64) error {
	x, err := d.needX()
	if err != nil {
		return err
	}
	return x.focus(id)
}

func (d *unixDesktop) cursor(context.Context) (int, int, bool) {
	if d.x == nil {
		return 0, 0, false
	}
	return d.x.pointer()
}

func (d *unixDesktop) mouse(ctx context.Context, a mouseAction) error {
	x, err := d.needX()
	if err != nil {
		return err
	}
	return perform(ctx, xInjector{x}, a)
}

func (d *unixDesktop) keys(_ context.Context, combos []combo) error {
	x, err := d.needX()
	if err != nil {
		return err
	}
	return x.keys(combos)
}

func (d *unixDesktop) typeText(_ context.Context, text string) error {
	x, err := d.needX()
	if err != nil {
		return err
	}
	return x.typeText(text)
}

//go:build linux || windows

package capture

import (
	"errors"
	"fmt"
	"image"
	"log"
	"sync"
	"time"

	"github.com/kbinani/screenshot"

	"github.com/Paco5687/autormm/internal/protocol"
)

func captureAvailable() bool { return screenshot.NumActiveDisplays() > 0 }

// errNoFirstFrame is what an accelerated backend returns, once, when it has
// been (re)built and its first wait produced no picture.
//
// Such a backend reports changes, and a screen that is not changing — the lock
// or sign-in screen, or any screen whose display has gone to sleep — gives it
// nothing to report. That is correct for every frame but the first: a viewer
// that has just connected, or just been told the desktop was swapped, has no
// picture at all yet, and "nothing changed" leaves it on a black canvas until
// something repaints. The capturer answers this by grabbing the screen the
// plain way, once.
var errNoFirstFrame = errors.New("capture: backend has no first frame yet")

// grabScreen is the plain (GDI / X11) full grab. A variable so a test can
// stand in for a real display.
var grabScreen = screenshot.CaptureRect

// frameSource is an optional accelerated capture backend. On Windows this is
// DXGI Desktop Duplication; elsewhere there is none and the GDI path is used
// directly. grab returns ErrNoChange when the desktop has not been repainted.
type frameSource interface {
	grab(region image.Rectangle) (*image.RGBA, error)
	// dirty reports what changed in the last successful grab, in image
	// coordinates; nil means "assume everything".
	dirty() []image.Rectangle
	close()
}

type screenCapturer struct {
	mu     sync.Mutex
	region image.Rectangle
	sel    int // -1 = all displays, else display index

	// fast is the accelerated backend, dropped permanently if it ever fails so a
	// host with a quirky driver degrades to the GDI path instead of breaking.
	fast frameSource
	// dirty is what the last Capture reported as changed; nil when the backend
	// cannot say (the GDI/X11 path never can).
	dirty []image.Rectangle
}

// Dirty reports the regions changed by the most recent Capture.
func (c *screenCapturer) Dirty() []image.Rectangle {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dirty
}

func newScreenCapturer() (Capturer, error) {
	if screenshot.NumActiveDisplays() == 0 {
		return nil, fmt.Errorf("capture: no active display (is a graphical session running / DISPLAY set?)")
	}
	c := &screenCapturer{fast: newFastSource()}
	// Default to one display rather than the union of all of them: streaming a
	// multi-monitor desktop as a single frame is enormous (two 4K panels is ~21
	// megapixels) and too slow to be usable. The viewer switches between them.
	c.Select(primaryDisplay())
	return c, nil
}

// primaryDisplay returns the index of the display at the virtual-desktop origin,
// falling back to the first one.
func primaryDisplay() int {
	for i, n := 0, screenshot.NumActiveDisplays(); i < n; i++ {
		if b := screenshot.GetDisplayBounds(i); b.Min.X == 0 && b.Min.Y == 0 {
			return i
		}
	}
	return 0
}

// Displays enumerates the active monitors.
func (c *screenCapturer) Displays() []protocol.Display {
	n := screenshot.NumActiveDisplays()
	out := make([]protocol.Display, 0, n)
	for i := 0; i < n; i++ {
		b := screenshot.GetDisplayBounds(i)
		out = append(out, protocol.Display{
			Index: i, X: b.Min.X, Y: b.Min.Y, W: b.Dx(), H: b.Dy(),
			Primary: b.Min.X == 0 && b.Min.Y == 0, // the (0,0) display is the primary
			Modes:   displayModes(i),
		})
	}
	return out
}

// Select points the capturer at all displays (-1) or a single display.
func (c *screenCapturer) Select(index int) error {
	n := screenshot.NumActiveDisplays()
	var region image.Rectangle
	if index < 0 {
		for i := 0; i < n; i++ {
			region = region.Union(screenshot.GetDisplayBounds(i))
		}
	} else if index < n {
		region = screenshot.GetDisplayBounds(index)
	} else {
		return fmt.Errorf("capture: no display %d (have %d)", index, n)
	}
	c.mu.Lock()
	c.region, c.sel = region, index
	c.mu.Unlock()
	return nil
}

// Selected returns the display index currently being captured (-1 if the whole
// desktop, which the viewer no longer offers but the protocol still allows).
func (c *screenCapturer) Selected() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sel
}

func (c *screenCapturer) Bounds() image.Rectangle {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.region
}

func (c *screenCapturer) Capture() (*image.RGBA, error) {
	// In console-worker mode this runs on the capture thread, which follows the
	// active input desktop — so the lock / sign-in screen captures like any
	// other, and a blocking wait for the next frame never delays input, which
	// has its own thread. The accelerated backend is pinned here because its
	// device and duplication belong to the desktop they were created on.
	var img *image.RGBA
	var err error
	region := c.Bounds()
	// The capture thread has no deadline, so this always completes; checked
	// rather than assumed, because reading img and err after an abandoned job
	// would be reading them while the worker still writes them.
	if !onCaptureDesktop(func() {
		if c.fast != nil {
			img, err = c.fast.grab(region)
			switch err {
			case nil, ErrNoChange:
				c.setDirty(c.fast.dirty())
				return
			case errNoFirstFrame:
				// Quiet, not broken: keep the backend and take this one picture
				// the plain way below.
			default:
				log.Printf("capture: accelerated backend failed (%v) -- using GDI from here on", err)
				c.fast.close()
				c.fast = nil
			}
		}
		// The screenshot path cannot report damage, so the encoder must assume
		// the whole frame changed.
		c.setDirty(nil)
		captureStage("the plain screen grab")
		img, err = grabScreen(region)
	}) {
		return nil, errors.New("capture: the desktop thread did not finish the grab")
	}
	return img, err
}

func (c *screenCapturer) setDirty(d []image.Rectangle) {
	c.mu.Lock()
	c.dirty = d
	c.mu.Unlock()
}

// closeWait bounds how long Close waits for the capture thread to let go of
// the accelerated backend. The work is a handful of releases; it is the wait to
// be handed the thread that this exists for.
const closeWait = 10 * time.Second

// Close releases the accelerated backend. The caller must have stopped
// calling Capture first.
//
// The release runs where the backend was built and used: on the capture
// thread. It used to run on whichever goroutine was ending the session, while
// the frame loop could still be inside a grab — so a duplication was released
// under a call that was waiting on it, and a device context that is not safe
// to share was used from two threads at once. On a host where that went wrong
// the session's shutdown never finished and the capture thread never came
// back, which is every later session black until the process is replaced.
func (c *screenCapturer) Close() error {
	if !onCaptureDesktopWithin(func() {
		if c.fast != nil {
			c.fast.close()
			c.fast = nil
		}
	}, closeWait) {
		return errors.New("capture: the desktop thread did not release the capture backend")
	}
	return nil
}

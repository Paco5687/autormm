//go:build linux || windows

package capture

import (
	"errors"
	"image"
	"testing"
)

// scriptedSource plays back a fixed sequence of grab results, then reports "no
// change" forever — a duplication on a screen that has stopped repainting.
type scriptedSource struct {
	results []error // nil = a real frame
	grabs   int
	closed  bool
}

func (s *scriptedSource) grab(region image.Rectangle) (*image.RGBA, error) {
	s.grabs++
	if len(s.results) == 0 {
		return nil, ErrNoChange
	}
	err := s.results[0]
	s.results = s.results[1:]
	if err != nil {
		return nil, err
	}
	return image.NewRGBA(image.Rect(0, 0, region.Dx(), region.Dy())), nil
}
func (s *scriptedSource) dirty() []image.Rectangle { return []image.Rectangle{image.Rect(0, 0, 1, 1)} }
func (s *scriptedSource) close()                   { s.closed = true }

func withScreenGrab(t *testing.T, fn func(image.Rectangle) (*image.RGBA, error)) {
	t.Helper()
	old := grabScreen
	grabScreen = fn
	t.Cleanup(func() { grabScreen = old })
}

// The accelerated backend only speaks when the screen changes. Opened on a
// screen that is not changing — or whose display is asleep — it has nothing to
// say, and the viewer would sit on a black canvas until something repaints.
// When it reports that it has yet to produce a picture, one is taken the plain
// way instead, and the backend is kept: it is not broken, only quiet.
func TestQuietBackendStillYieldsAFirstPicture(t *testing.T) {
	plain := 0
	withScreenGrab(t, func(r image.Rectangle) (*image.RGBA, error) {
		plain++
		return image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy())), nil
	})
	src := &scriptedSource{results: []error{errNoFirstFrame}}
	c := &screenCapturer{fast: src, region: image.Rect(0, 0, 64, 48)}

	img, err := c.Capture()
	if err != nil || img == nil {
		t.Fatalf("Capture = (%v, %v), want a picture", img, err)
	}
	if plain != 1 {
		t.Fatalf("plain grabs = %d, want exactly 1", plain)
	}
	if c.Dirty() != nil {
		t.Errorf("Dirty = %v, want nil: the whole picture is new to the viewer", c.Dirty())
	}
	if c.fast == nil || src.closed {
		t.Fatal("the accelerated backend was dropped for being quiet")
	}

	// From here it is an ordinary still screen: no repeated plain grabs.
	for i := 0; i < 5; i++ {
		if _, err := c.Capture(); err != ErrNoChange {
			t.Fatalf("Capture on a still screen = %v, want ErrNoChange", err)
		}
	}
	if plain != 1 {
		t.Errorf("plain grabs = %d after the screen went still, want 1", plain)
	}
}

// A backend that is producing frames is never second-guessed.
func TestWorkingBackendIsLeftAlone(t *testing.T) {
	withScreenGrab(t, func(image.Rectangle) (*image.RGBA, error) {
		t.Error("took a plain grab although the accelerated backend delivered a frame")
		return nil, errors.New("unused")
	})
	c := &screenCapturer{fast: &scriptedSource{results: []error{nil, nil}}, region: image.Rect(0, 0, 64, 48)}
	for i := 0; i < 2; i++ {
		if img, err := c.Capture(); err != nil || img == nil {
			t.Fatalf("Capture = (%v, %v), want a frame", img, err)
		}
		if c.Dirty() == nil {
			t.Error("Dirty = nil; the backend's damage was discarded")
		}
	}
}

// A real failure still retires the backend for good, as before.
func TestFailingBackendIsStillRetired(t *testing.T) {
	withScreenGrab(t, func(r image.Rectangle) (*image.RGBA, error) {
		return image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy())), nil
	})
	src := &scriptedSource{results: []error{errors.New("dxgi: device removed")}}
	c := &screenCapturer{fast: src, region: image.Rect(0, 0, 64, 48)}
	if img, err := c.Capture(); err != nil || img == nil {
		t.Fatalf("Capture = (%v, %v), want the plain grab", img, err)
	}
	if c.fast != nil || !src.closed {
		t.Error("a failed backend was kept")
	}
}

// Closing hands the backend back, and forgets it so a later Close is harmless.
func TestCloseReleasesTheBackendOnce(t *testing.T) {
	src := &scriptedSource{}
	c := &screenCapturer{fast: src, region: image.Rect(0, 0, 64, 48)}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !src.closed {
		t.Error("the accelerated backend was not released")
	}
	if c.fast != nil {
		t.Error("the capturer still holds a backend it has closed")
	}
	if err := c.Close(); err != nil {
		t.Errorf("a second Close failed: %v", err)
	}
}

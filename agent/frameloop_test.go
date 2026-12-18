package agent

import (
	"context"
	"image"
	"sync"
	"testing"
	"time"

	"github.com/Paco5687/autormm/internal/capture"
	"github.com/Paco5687/autormm/internal/protocol"
)

// oneFrameCapturer captures a single frame and then reports a still screen.
type oneFrameCapturer struct {
	mu    sync.Mutex
	given bool
}

func (c *oneFrameCapturer) Capture() (*image.RGBA, error) {
	c.mu.Lock()
	first := !c.given
	c.given = true
	c.mu.Unlock()
	if first {
		return image.NewRGBA(image.Rect(0, 0, 16, 16)), nil
	}
	time.Sleep(5 * time.Millisecond) // the backend's wait for a repaint
	return nil, capture.ErrNoChange
}
func (c *oneFrameCapturer) Bounds() image.Rectangle      { return image.Rect(0, 0, 16, 16) }
func (c *oneFrameCapturer) Displays() []protocol.Display { return nil }
func (c *oneFrameCapturer) Select(int) error             { return nil }
func (c *oneFrameCapturer) Selected() int                { return 0 }
func (c *oneFrameCapturer) Dirty() []image.Rectangle     { return nil }
func (c *oneFrameCapturer) Close() error                 { return nil }

// lateEncoder has nothing ready when Encode returns; the frame's output turns
// up afterwards, as it does from an encoder that is still starting.
type lateEncoder struct {
	mu      sync.Mutex
	pending [][]byte
}

func (e *lateEncoder) Encode(*image.RGBA, bool, []image.Rectangle) ([][]byte, error) {
	e.mu.Lock()
	e.pending = append(e.pending, []byte("the first picture"))
	e.mu.Unlock()
	return nil, nil
}
func (e *lateEncoder) Pending() [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.pending
	e.pending = nil
	return out
}
func (e *lateEncoder) SetQuality(int)     {}
func (e *lateEncoder) SetRateCeiling(int) {}
func (e *lateEncoder) Close() error       { return nil }

// The frame loop used to collect an encoder's output only as it handed over the
// next frame. On a screen that has stopped changing there is no next frame, so
// whatever the encoder finished late stayed where it was — and the first frame
// of a session is always late, because the encoder is still starting. The
// operator saw nothing until the screen happened to change.
func TestLateEncoderOutputIsSentOnAStillScreen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sent := make(chan string, 4)
	write := func(_ int, b []byte) error {
		sent <- string(b)
		return nil
	}
	a := &Agent{}
	go a.frameLoop(ctx, write, &oneFrameCapturer{}, &encHolder{enc: &lateEncoder{}}, 30, &frameStats{})

	select {
	case got := <-sent:
		if got != "the first picture" {
			t.Fatalf("sent %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the encoder's output was never sent: the viewer would wait for the screen to change")
	}
}

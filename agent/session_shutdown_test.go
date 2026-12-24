package agent

import (
	"context"
	"image"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Paco5687/autormm/internal/capture"
	"github.com/Paco5687/autormm/internal/protocol"
)

// slowCapturer spends a while inside every grab, the way a real one waits for
// the screen to change, and records whether it was closed during one.
type slowCapturer struct {
	grab      time.Duration
	hang      chan struct{} // if set, grabs block until it is closed
	inGrab    atomic.Bool
	closed    atomic.Bool
	closedMid atomic.Bool // Close arrived while a grab was in flight
}

func (c *slowCapturer) Capture() (*image.RGBA, error) {
	c.inGrab.Store(true)
	defer c.inGrab.Store(false)
	if c.hang != nil {
		<-c.hang
	} else {
		time.Sleep(c.grab)
	}
	return nil, capture.ErrNoChange
}
func (c *slowCapturer) Close() error {
	if c.inGrab.Load() {
		c.closedMid.Store(true)
	}
	c.closed.Store(true)
	return nil
}
func (c *slowCapturer) Bounds() image.Rectangle      { return image.Rect(0, 0, 16, 16) }
func (c *slowCapturer) Displays() []protocol.Display { return nil }
func (c *slowCapturer) Select(int) error             { return nil }
func (c *slowCapturer) Selected() int                { return 0 }
func (c *slowCapturer) Dirty() []image.Rectangle     { return nil }

// shortWaits shrinks the shutdown waits for a test and puts them back after.
func shortWaits(t *testing.T, d time.Duration) {
	t.Helper()
	stop, mode, sup := captureStopWait, modeRestoreWait, supersedeWait
	captureStopWait, modeRestoreWait, supersedeWait = d, d, d
	t.Cleanup(func() { captureStopWait, modeRestoreWait, supersedeWait = stop, mode, sup })
}

// catchExit records a worker giving up instead of ending the test binary.
func catchExit(t *testing.T) *atomic.Int32 {
	t.Helper()
	var exits atomic.Int32
	old := exitProcess
	exitProcess = func(int) { exits.Add(1) }
	t.Cleanup(func() { exitProcess = old })
	return &exits
}

// runFrames starts a frame loop over cptr, waits until it is inside a grab, and
// returns what closeCapture needs.
func runFrames(a *Agent, cptr *slowCapturer) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	frames := make(chan struct{})
	go func() {
		defer close(frames)
		a.frameLoop(ctx, func(int, []byte) error { return nil }, cptr,
			&encHolder{enc: &lateEncoder{}}, 30, &frameStats{})
	}()
	for !cptr.inGrab.Load() { // a session ends mid-grab, not before the first
		time.Sleep(time.Millisecond)
	}
	return cancel, frames
}

// The capturer used to be closed the moment a session ended, on the goroutine
// ending it, while the frame loop was still inside a grab on another thread —
// which it nearly always is, since a grab is mostly waiting. On Windows that
// released a desktop duplication under the call waiting on it. One host ended a
// working session that way and never finished: the shutdown hung, the capture
// thread never came back, and every session after it was black.
func TestCapturerIsNotClosedUnderARunningGrab(t *testing.T) {
	cptr := &slowCapturer{grab: 60 * time.Millisecond}
	a := &Agent{}
	cancel, frames := runFrames(a, cptr)

	a.closeCapture("s", cancel, frames, cptr)

	if !cptr.closed.Load() {
		t.Fatal("the capturer was never closed")
	}
	if cptr.closedMid.Load() {
		t.Error("the capturer was closed while a grab was still in flight")
	}
}

// A grab that never returns cannot be waited out. The capturer is left alone
// rather than closed underneath it, and the console worker — which is cheap to
// replace and useless in this state — exits so the helper starts a fresh one.
func TestAWorkerWhoseCaptureNeverReturnsReplacesItself(t *testing.T) {
	shortWaits(t, 50*time.Millisecond)
	exits := catchExit(t)
	cptr := &slowCapturer{hang: make(chan struct{})}
	defer close(cptr.hang)
	a := &Agent{cfg: Config{Console: true}}
	cancel, frames := runFrames(a, cptr)

	start := time.Now()
	a.closeCapture("s", cancel, frames, cptr)

	if waited := time.Since(start); waited > time.Second {
		t.Errorf("shutdown waited %v on a capture that was never coming back", waited)
	}
	if cptr.closed.Load() {
		t.Error("the capturer was closed underneath a grab still in flight")
	}
	if exits.Load() != 1 {
		t.Errorf("the worker exited %d times, want 1", exits.Load())
	}
}

// Only the console worker has something to restart it. An ordinary agent that
// exited would simply be gone until the next logon.
func TestAnOrdinaryAgentDoesNotExitWhenStuck(t *testing.T) {
	shortWaits(t, 30*time.Millisecond)
	exits := catchExit(t)
	cptr := &slowCapturer{hang: make(chan struct{})}
	defer close(cptr.hang)
	a := &Agent{}
	cancel, frames := runFrames(a, cptr)

	a.closeCapture("s", cancel, frames, cptr)

	if exits.Load() != 0 {
		t.Error("an agent nothing would restart exited")
	}
}

// Putting the resolution back is a call into the display driver, and it ran
// before anything else in the shutdown: if it did not return, the session
// never stopped capturing, never closed its capturer and never gave up the
// screen. It is now bounded, and done after the capture is closed.
func TestADisplayDriverThatDoesNotAnswerCannotHoldTheShutdown(t *testing.T) {
	shortWaits(t, 50*time.Millisecond)
	exits := catchExit(t)
	a := &Agent{cfg: Config{Console: true}}
	modes := newDisplayModeMemory()
	modes.remember(0, 3840, 2160)
	never := make(chan struct{})
	defer close(never)

	start := time.Now()
	a.restoreModes("s", modes, func(int, int, int) error { <-never; return nil })

	if waited := time.Since(start); waited > time.Second {
		t.Errorf("shutdown waited %v on a display mode change", waited)
	}
	if exits.Load() != 1 {
		t.Errorf("the worker exited %d times, want 1", exits.Load())
	}
}

// The ordinary case must be untouched: the mode goes back, nothing gives up.
func TestDisplayModeIsRestoredAtTheEndOfASession(t *testing.T) {
	exits := catchExit(t)
	a := &Agent{cfg: Config{Console: true}}
	modes := newDisplayModeMemory()
	modes.remember(1, 2560, 1440)

	var mu sync.Mutex
	var got [3]int
	a.restoreModes("s", modes, func(index, w, h int) error {
		mu.Lock()
		got = [3]int{index, w, h}
		mu.Unlock()
		return nil
	})

	mu.Lock()
	defer mu.Unlock()
	if got != [3]int{1, 2560, 1440} {
		t.Errorf("restored %v, want display 1 back at 2560x1440", got)
	}
	if exits.Load() != 0 {
		t.Error("a clean restore made the worker give up")
	}
}

// A session with no resolution change has nothing to put back and must not
// start a goroutine, wait, or touch the display at all.
func TestNothingIsRestoredWhenNothingWasChanged(t *testing.T) {
	a := &Agent{}
	called := false
	a.restoreModes("s", newDisplayModeMemory(), func(int, int, int) error { called = true; return nil })
	if called {
		t.Error("a display was set although the session changed none")
	}
}

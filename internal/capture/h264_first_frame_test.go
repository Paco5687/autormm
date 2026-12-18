package capture

import (
	"image"
	"testing"
	"time"
)

// A session that opens on a still screen — the lock or sign-in screen, where
// nothing repaints but the clock — captures exactly one frame and then waits.
// That one frame has to reach the viewer on its own. It did not: ffmpeg was
// started with -fflags nobuffer, under which the frame it reads while working
// out what its input is gets thrown away, so the first frame of every encoder
// produced nothing at all and the operator looked at a black canvas until the
// clock ticked over, up to a minute later.
//
// Runs the real encoder, because this is a property of ffmpeg rather than of
// anything in this package.
func TestLoneFrameIsEncodedWithoutASecondOne(t *testing.T) {
	if ffmpegPath() == "" {
		t.Skip("ffmpeg not installed")
	}
	enc, err := newH264Encoder(60, 30)
	if err != nil {
		t.Skip(err)
	}
	defer enc.Close()

	img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7 / 3)
	}
	msgs, err := enc.Encode(img, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	// The access unit may well land after Encode has given up waiting for it —
	// ffmpeg is still starting — so it is collected the way an idle frame loop
	// collects it, with no further frame fed.
	late, ok := enc.(LateOutput)
	if !ok {
		t.Fatal("the H.264 encoder offers no way to collect output that arrives after Encode returns")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(msgs) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		msgs = late.Pending()
	}
	if len(msgs) == 0 {
		t.Fatal("one frame in, nothing out after 5s: the picture would wait for the screen to change")
	}
	// codec byte, flags byte, then the access unit; flags bit 0 marks a keyframe.
	if m := msgs[0]; len(m) < 2 || m[1]&1 == 0 {
		t.Error("the first access unit out is not a keyframe, so the viewer cannot start decoding from it")
	}
}

// Pending hands over each unit exactly once and is empty when there is nothing.
func TestPendingDrainsOnce(t *testing.T) {
	e := &h264Encoder{fps: 30, outSig: make(chan struct{}, 1)}
	if got := e.Pending(); got != nil {
		t.Fatalf("Pending on an idle encoder = %d messages, want none", len(got))
	}
	e.appendAU(aud(1, 2, 3))
	if got := e.Pending(); len(got) != 1 {
		t.Fatalf("Pending = %d messages, want the one that arrived", len(got))
	}
	if got := e.Pending(); got != nil {
		t.Fatalf("Pending returned the same unit twice")
	}
}

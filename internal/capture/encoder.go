package capture

import (
	"image"

	"github.com/Paco5687/autormm/internal/protocol"
)

// Encoder turns captured frames into codec-tagged media messages for the viewer.
// Implementations: the JPEG-tile Streamer (always available) and, when the host
// has ffmpeg, an H.264 encoder. Encode returns zero or more ready-to-send media
// messages (each already prefixed with its MediaCodec byte); the H.264 pipeline
// is asynchronous, so a call may return messages for earlier frames.
// dirty lists the regions that changed since the previous frame, in image
// coordinates. nil means "unknown — assume everything", which is what the GDI
// and X11 paths report; DXGI supplies real rectangles.
type Encoder interface {
	Encode(img *image.RGBA, force bool, dirty []image.Rectangle) ([][]byte, error)
	SetQuality(q int) // JPEG quality / codec quality hint
	// SetRateCeiling caps the stream at what the viewer's link was measured to
	// carry, in bits per second. Quality says how sharp the operator wants the
	// picture; this says what the connection can actually deliver, and the two
	// are unrelated — a hand-picked cap is wrong on almost every link. Zero
	// leaves the codec's own default in place.
	SetRateCeiling(bps int)
	Close() error
}

// LateOutput is implemented by an encoder whose output can arrive after Encode
// has returned.
//
// Encode waits only a fraction of a frame for the unit it was just fed. An
// encoder that is slower than that — and one that is still starting always is —
// leaves the unit to be collected by the next call, which is fine while frames
// keep coming and wrong the moment they stop: a screen that has gone still has
// no next call, so the last thing that happened on it is never shown. The frame
// loop asks for Pending whenever it has no new frame to offer.
type LateOutput interface {
	// Pending returns whatever has arrived since output was last collected,
	// each message once, or nil.
	Pending() [][]byte
}

// EncoderCaps lists the codecs this host can produce (JPEG-tile always; H.264
// when ffmpeg is available).
func EncoderCaps() []string {
	caps := []string{protocol.CapJPEGTile}
	if ffmpegPath() != "" {
		caps = append(caps, protocol.CapH264)
	}
	return caps
}

// NewEncoder builds the encoder for a codec, falling back to JPEG-tile.
func NewEncoder(codec string, tile, quality, fps int) (Encoder, error) {
	if codec == protocol.CapH264 {
		if enc, err := newH264Encoder(quality, fps); err == nil {
			return enc, nil
		}
		// fall through to JPEG-tile if H.264 can't start
	}
	return NewStreamer(tile, quality), nil
}

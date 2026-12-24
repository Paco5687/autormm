package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"log"
	"net/url"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Paco5687/autormm/internal/capture"
	"github.com/Paco5687/autormm/internal/protocol"
)

const (
	tileSize = 128
	// maxFPS bounds what a viewer may request.
	maxFPS = 60
)

// encHolder holds the active encoder so the frame loop and input loop (which
// can swap the codec mid-session) share it safely.
type encHolder struct {
	mu  sync.Mutex
	enc capture.Encoder
}

func (h *encHolder) get() capture.Encoder {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.enc
}

func (h *encHolder) swap(e capture.Encoder) capture.Encoder {
	h.mu.Lock()
	old := h.enc
	h.enc = e
	h.mu.Unlock()
	return old
}

// safeStartSession runs a session with panic recovery so a bug in any one
// session (screen, terminal, file) can never crash the whole agent -- it logs a
// stack trace and the agent keeps running.
func (a *Agent) safeStartSession(parent context.Context, ss protocol.StartSession) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("session %s panicked (recovered): %v\n%s", ss.Session, r, debug.Stack())
		}
	}()
	a.startSession(parent, ss)
}

// startSession opens the media socket for a remote-desktop session, streams
// frames, and applies incoming input events.
func (a *Agent) startSession(parent context.Context, ss protocol.StartSession) {
	mediaURL, err := a.wsURL("/agent/session", url.Values{"token": {ss.Token}})
	if err != nil {
		log.Printf("session %s: bad url: %v", ss.Session, err)
		return
	}
	ws, _, err := a.dialer.DialContext(parent, mediaURL, nil)
	if err != nil {
		log.Printf("session %s: dial failed: %v", ss.Session, err)
		return
	}
	defer ws.Close()

	if ss.Kind == protocol.SessionTerminal {
		a.runTerminal(parent, ws, ss)
		return
	}
	if ss.Kind == protocol.SessionFile {
		a.runFileSession(parent, ws)
		return
	}

	// Serialise all writes to the media socket (frames + cursor share it), and
	// time each one.
	//
	// The hub relays with a synchronous read-then-write loop, so when the
	// viewer's link is saturated its socket blocks, the hub stops reading, and
	// TCP pushes back to here. Time spent inside WriteMessage is therefore a
	// direct measurement of the far end of the connection — the only place the
	// bottleneck is visible, since the agent-to-hub hop is usually a LAN.
	boundSendBuffer(ws)
	link := newLinkEstimator(float64(startRateBps))
	stats := &frameStats{}
	var wmu sync.Mutex
	writeMsg := func(mt int, b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
		t0 := time.Now()
		err := ws.WriteMessage(mt, b)
		link.observe(len(b), time.Since(t0), time.Now())
		return err
	}

	// One screen session per host. Claim the slot and stop the previous holder
	// *before* building a capturer and encoder, so the two pipelines never run
	// at once — the overlap is what would spike the host's CPU.
	closed := make(chan struct{})
	var closeOnce sync.Once
	// released is closed once this session has let go of the screen, so the
	// session that replaces it can wait for that rather than build a second
	// capture pipeline on top of the first.
	released := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(released) })
	stop := func() {
		if b, err := json.Marshal(protocol.SupersededMsg{
			T:       "superseded",
			Message: "This session was taken over by a newer connection to this host.",
		}); err == nil {
			writeMsg(websocket.TextMessage, b)
		}
		closeOnce.Do(func() { close(closed) })
		waitFor(released, supersedeWait)
	}
	if endPrevious := a.screens.claim(ss.Session, stop); endPrevious != nil {
		endPrevious()
	}
	defer a.screens.release(ss.Session)
	defer letGo()

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// Any resolution this session changes is put back when it ends: a host
	// shrunk to suit the operator's screen should not stay that way for whoever
	// is sitting at it. Registered here so that it runs after the capturer has
	// been closed, not underneath it.
	modes := newDisplayModeMemory()
	defer a.restoreModes(ss.Session, modes, capture.SetDisplayMode)

	cptr, err := capture.NewCapturer()
	if err != nil {
		log.Printf("session %s: capture unavailable: %v", ss.Session, err)
		sendErr(ws, "capture unavailable: "+err.Error())
		return
	}
	// Once the frame loop is running the capturer is its to use, and is closed
	// by closeCapture after the loop has stopped. This covers only the stretch
	// before that.
	framesStarted := false
	defer func() {
		if !framesStarted {
			cptr.Close()
		}
	}()

	injector, err := capture.NewInjector()
	if err != nil {
		log.Printf("session %s: input injection unavailable (view-only): %v", ss.Session, err)
		injector = nil // stream continues without remote control
	} else {
		defer injector.Close()
	}

	// The ceiling used to be 30 and anything above it silently fell back to 10.
	// Clamp instead, and allow more: with damage-driven encoding an idle desktop
	// costs nothing and a busy one only pays for what actually changed.
	fps := ss.FPS
	if fps <= 0 {
		fps = 30
	}
	if fps > maxFPS {
		fps = maxFPS
	}
	enc0, err := capture.NewEncoder(ss.Codec, tileSize, ss.Quality, fps)
	if err != nil {
		log.Printf("session %s: %v -- falling back to JPEG-tile", ss.Session, err)
		enc0 = capture.NewStreamer(tileSize, ss.Quality)
	}
	encoders := &encHolder{enc: enc0}
	defer func() { encoders.get().Close() }()
	cursor, cerr := capture.NewCursor() // best-effort; nil overlay if unsupported
	if cerr != nil {
		cursor = nil
	} else {
		defer cursor.Close()
	}
	log.Printf("session %s: started (%d fps, q%d)", ss.Session, fps, ss.Quality)

	// Close the media socket when the session context ends so inputLoop's
	// blocking ReadMessage unblocks on shutdown.
	go func() {
		select {
		case <-ctx.Done():
		case <-closed: // superseded by a newer session
		}
		ws.Close()
	}()

	// Tell the viewer which codecs this host can produce, and the display layout.
	activeCodec := ss.Codec
	if activeCodec == "" {
		activeCodec = protocol.CapJPEGTile
	}
	if cm, err := json.Marshal(protocol.CapsMsg{
		T: "caps", Codecs: capture.EncoderCaps(), Active: activeCodec,
	}); err == nil {
		writeMsg(websocket.TextMessage, cm)
	}
	// sendDisplays publishes the current layout. It is re-sent whenever the
	// selection or a resolution changes: without that the viewer keeps the
	// figures from session start, so its "current mode" is wrong and Fit
	// compares against a stale size and decides there is nothing to do.
	sendDisplays := func() {
		if dl, err := json.Marshal(protocol.DisplaysMsg{
			T: "displays", List: cptr.Displays(), Current: cptr.Selected(),
		}); err == nil {
			writeMsg(websocket.TextMessage, dl)
		}
	}
	sendDisplays()

	// rememberMode captures a display's current size before we change it. Read
	// from the capturer so it is the mode actually in effect, not what the
	// viewer believes.
	rememberMode := func(index int) {
		for _, d := range cptr.Displays() {
			if d.Index == index {
				modes.remember(index, d.W, d.H)
				return
			}
		}
	}

	// Swap the encoder when the viewer requests a codec change (opt-in H.264 /
	// fall back to JPEG-tile).
	switchCodec := func(codec string) {
		ne, err := capture.NewEncoder(codec, tileSize, ss.Quality, fps)
		if err != nil {
			return
		}
		encoders.swap(ne).Close()
		log.Printf("session %s: codec -> %s", ss.Session, codec)
	}

	go watchLockScreen(ctx, writeMsg)
	go rateLoop(ctx, link, encoders, ss.Session, writeMsg, stats)
	frames := make(chan struct{}) // closed when the frame loop has returned
	framesStarted = true
	go func() {
		defer close(frames)
		a.frameLoop(ctx, writeMsg, cptr, encoders, fps, stats)
	}()
	// Registered after everything the frame loop uses, so it runs before any of
	// it is taken away: the loop is stopped first, then the capturer closed,
	// and only then the encoder and the rest.
	defer func() {
		a.closeCapture(ss.Session, cancel, frames, cptr)
		letGo()
	}()
	go a.cursorLoop(ctx, writeMsg, cursor, cptr)
	go a.clipboardLoop(ctx, writeMsg)
	// A second socket for input, when the hub asked for one.
	//
	// Input and video share a TCP connection otherwise, and TCP will not let a
	// click overtake the frames queued ahead of it — so input lag tracks how
	// busy the screen is rather than how far away the host is. Best effort: if
	// it cannot be opened the viewer never hears that it is ready and goes on
	// sending input over the media socket, which is what it did before.
	if ss.InputChannel {
		if iws, err := a.dialInput(ctx, ss); err != nil {
			log.Printf("session %s: input socket: %v", ss.Session, err)
		} else {
			defer iws.Close()
			// Unblock the reader when the session ends, the same way the media
			// socket is closed for the loop below.
			go func() {
				select {
				case <-ctx.Done():
				case <-closed:
				}
				iws.Close()
			}()
			go a.inputLoop(iws, injector, encoders, cptr, switchCodec, sendDisplays, rememberMode, link)
		}
	}

	a.inputLoop(ws, injector, encoders, cptr, switchCodec, sendDisplays, rememberMode, link) // blocks until socket closes
	log.Printf("session %s: ended", ss.Session)
}

// How long the end of a session waits for each thing it cannot safely skip.
//
// Generous, because the cost of being wrong differs by direction: waiting too
// long delays nothing an operator can see (the session is already over), while
// giving up early on a host that is merely slow — displays waking can hold
// these calls for ten seconds — replaces a healthy worker. Variables so tests
// need not wait them out.
var (
	// captureStopWait is how long to wait for the frame loop to notice the
	// session has ended. It checks between frames, so normally one grab: 150 ms.
	captureStopWait = 15 * time.Second
	// modeRestoreWait bounds putting the host's resolution back.
	modeRestoreWait = 15 * time.Second
	// supersedeWait is how long a new session waits for the one it replaces to
	// let go of the screen before starting regardless.
	supersedeWait = 3 * time.Second
)

// waitFor waits for done to be closed, up to limit, and reports whether it was.
// A nil channel means there was nothing to wait for.
func waitFor(done <-chan struct{}, limit time.Duration) bool {
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(limit):
		return false
	}
}

// closeCapture ends a session's capture: it stops the frame loop, waits for it
// to return, and only then closes the capturer.
//
// The order is the point. Closing the capturer while the frame loop is still
// inside a grab releases the objects that grab is using; on Windows that left a
// session whose shutdown never finished and a capture thread that never came
// back, so every later session was black until the host was rebooted. If the
// frame loop will not stop, the capturer is left alone — a leak in a process
// that is about to be replaced is better than pulling it out from under a call.
func (a *Agent) closeCapture(session string, cancel context.CancelFunc, frames <-chan struct{}, cptr capture.Capturer) {
	cancel()
	if !waitFor(frames, captureStopWait) {
		a.stuck(fmt.Sprintf("session %s: the frame loop has not come back from a capture after %v", session, captureStopWait))
		return
	}
	if err := cptr.Close(); err != nil {
		a.stuck(fmt.Sprintf("session %s: %v", session, err))
	}
}

// restoreModes puts back any resolution the session changed, without letting a
// display driver that does not answer hold the rest of the shutdown hostage.
func (a *Agent) restoreModes(session string, modes *displayModeMemory, apply func(index, w, h int) error) {
	if !modes.changed() {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for index, err := range modes.restore(apply) {
			log.Printf("session %s: could not restore display %d: %v", session, index, err)
		}
		log.Printf("session %s: restored the display mode(s) it changed", session)
	}()
	if !waitFor(done, modeRestoreWait) {
		a.stuck(fmt.Sprintf("session %s: putting the display mode back has not returned after %v", session, modeRestoreWait))
	}
}

// exitProcess is os.Exit, replaceable so tests can observe a worker giving up.
var exitProcess = os.Exit

// stuck is called when part of this process has stopped responding in a way it
// cannot recover from: a call into Windows that has not returned, on a thread
// that cannot be interrupted.
//
// The console worker answers by exiting. It is a child the elevated helper
// relaunches within seconds, its replacement starts with fresh threads, and an
// open viewer reconnects by itself — a few seconds without a picture, against
// a black one until someone reboots the host. Any other agent only records it:
// nothing would start it again.
func (a *Agent) stuck(reason string) {
	if !a.cfg.Console {
		log.Printf("agent: %s", reason)
		return
	}
	log.Printf("console worker: %s -- exiting so the helper starts a fresh worker", reason)
	exitProcess(1)
}

func (a *Agent) frameLoop(ctx context.Context, write func(int, []byte) error, cap capture.Capturer, encoders *encHolder, fps int, stats *frameStats) {
	// Pace at exactly the rate the encoder was built for. These two must agree:
	// ffmpeg is started with -framerate fps and a bitrate budget sized for it, so
	// feeding it faster halves the bits available per frame and doubles the CPU
	// cost for a picture that looks worse. An earlier attempt to shave latency by
	// pacing event-driven capturers at maxFPS did exactly that.
	interval := time.Second / time.Duration(fps)
	const keyframeEvery = 4 * time.Second
	lastKey := time.Time{}
	captureFails := 0
	for {
		if ctx.Err() != nil {
			return
		}
		start := time.Now()
		force := start.Sub(lastKey) >= keyframeEvery
		img, err := cap.Capture()
		capTook := time.Since(start)
		if err == capture.ErrNoChange {
			stats.addIdle()
			// No new frame is not the same as nothing to send: an encoder that
			// finished the previous frame after Encode stopped waiting for it
			// still holds that output, and with the screen still there is no
			// next Encode to carry it out.
			if late, ok := encoders.get().(capture.LateOutput); ok {
				for _, msg := range late.Pending() {
					if err := write(websocket.BinaryMessage, msg); err != nil {
						return
					}
				}
			}
			// Nothing was repainted. The accelerated backend already blocked
			// waiting for a change, so loop straight back rather than encoding an
			// identical picture — an idle desktop then costs almost nothing. The
			// floor is insurance: a backend that reports "no change" instantly
			// (e.g. while its duplication is being rebuilt) must not spin.
			captureFails = 0
			if spent := time.Since(start); spent < 2*time.Millisecond {
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Millisecond):
				}
			}
			continue
		}
		if err != nil {
			// Capture fails transiently — a desktop switch (lock / sign-in / UAC)
			// or a mode change makes BitBlt fail for a moment. Skip the frame and
			// retry instead of ending the session, so the picture resumes on its
			// own. Force a keyframe next success so the viewer refreshes fully.
			captureFails++
			if captureFails%30 == 1 { // ~ every 3s at 10fps, not every frame
				log.Printf("capture error (skipping frame): %v", err)
			}
			lastKey = time.Time{}
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
			continue
		}
		captureFails = 0
		if force {
			lastKey = start
		}
		// Pass the damage the capturer reported: the JPEG-tile encoder then only
		// examines tiles that actually changed instead of hashing the whole frame.
		encStart := time.Now()
		msgs, err := encoders.get().Encode(img, force, cap.Dirty())
		encTook := time.Since(encStart)
		if err != nil {
			log.Printf("encode error: %v", err)
			return
		}
		txStart := time.Now()
		sent := 0
		for _, msg := range msgs { // codec-tagged; may be 0 (nothing changed / pipeline lag)
			if err := write(websocket.BinaryMessage, msg); err != nil {
				return
			}
			sent += len(msg)
		}
		stats.addFrame(capTook, encTook, time.Since(txStart), sent)
		if d := interval - time.Since(start); d > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
		}
	}
}

// cursorLoop sends the host pointer position (frame-relative) to the viewer at
// ~30 Hz, only on change, so the cursor overlay tracks smoothly regardless of
// the video frame rate.
func (a *Agent) cursorLoop(ctx context.Context, write func(int, []byte) error, cur capture.Cursor, cptr capture.Capturer) {
	if cur == nil {
		return
	}
	t := time.NewTicker(33 * time.Millisecond)
	defer t.Stop()
	var lx, ly int
	var lvis bool
	var lshape uint64
	// Which shapes this viewer has already been given. A desktop uses a few
	// dozen distinct cursors, but an application is free to create them at
	// runtime, and each new one costs two GDI draws and a PNG. The cap turns
	// that from a leak into a fallback: past it the viewer keeps drawing the
	// last shape it knows rather than the agent rendering forever.
	const maxShapes = 128
	sentShapes := map[uint64]bool{}
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		x, y, vis, ok := cur.Pos()
		if !ok {
			continue
		}
		// The shape is read every tick but described only when it is one the
		// viewer has not seen: rendering a cursor costs two GDI draws, and the
		// pointer changes appearance far less often than it moves.
		shape, hasShape := cur.Shape()
		if hasShape && !sentShapes[shape] && len(sentShapes) < maxShapes {
			sentShapes[shape] = true
			if b, err := cursorShapePayload(cur, shape); err == nil {
				if write(websocket.TextMessage, b) != nil {
					return
				}
			}
		}
		// Map to the currently-captured region; hide when the pointer is on a
		// display that isn't being shown.
		b := cptr.Bounds()
		if !(image.Point{X: x, Y: y}).In(b) {
			vis = false
		}
		cx, cy := x-b.Min.X, y-b.Min.Y
		if !first && cx == lx && cy == ly && vis == lvis && shape == lshape {
			continue
		}
		first, lx, ly, lvis, lshape = false, cx, cy, vis, shape
		msg, _ := json.Marshal(protocol.CursorMsg{T: "cursor", X: cx, Y: cy, Vis: vis, Shape: shape})
		if write(websocket.TextMessage, msg) != nil {
			return
		}
	}
}

// clipboardLoop watches the host clipboard and pushes text changes to the viewer
// so host->viewer copy/paste works. Viewer->host goes the other way via the
// InputClipboard message. Polling keeps this cross-platform and simple.
func (a *Agent) clipboardLoop(ctx context.Context, write func(int, []byte) error) {
	t := time.NewTicker(700 * time.Millisecond)
	defer t.Stop()
	last, have := "", false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s, ok := capture.GetClipboard()
		if !ok || (have && s == last) {
			continue
		}
		last, have = s, true
		msg, _ := json.Marshal(protocol.ClipMsg{T: "clip", D: s})
		if write(websocket.TextMessage, msg) != nil {
			return
		}
	}
}

func (a *Agent) inputLoop(ws *websocket.Conn, in capture.Injector, encoders *encHolder, cptr capture.Capturer, switchCodec func(string), sendDisplays func(), rememberMode func(int), link *linkEstimator) {
	for {
		ws.SetReadDeadline(time.Now().Add(90 * time.Second))
		mt, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if mt != websocket.TextMessage {
			continue
		}
		var ev protocol.InputEvent
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		switch ev.T {
		case protocol.InputDisplay:
			cptr.Select(ev.Display) // -1 all, 0..N-1 one; encoder re-keyframes on size change
			sendDisplays()          // the selection moved; refresh the viewer's view of it
			continue
		case protocol.InputSetCodec:
			switchCodec(ev.Codec)
			continue
		case protocol.InputClipboard:
			capture.SetClipboard(ev.Clip)
			continue
		case protocol.InputSetRes:
			if ev.Display >= 0 && ev.W > 0 && ev.H > 0 {
				rememberMode(ev.Display) // so it can be put back on disconnect
				if err := capture.SetDisplayMode(ev.Display, ev.W, ev.H); err != nil {
					log.Printf("set resolution %dx%d on display %d: %v", ev.W, ev.H, ev.Display, err)
				} else {
					cptr.Select(ev.Display) // refresh the captured region to the new size
					// Report the new geometry, or the viewer keeps offering the
					// mode it just left and Fit sees nothing to change.
					sendDisplays()
				}
			}
			continue
		case protocol.InputRxRate:
			// The viewer's running total of bytes received — the one figure no
			// buffering between here and there can inflate, and the only way to
			// tell a queue from data merely in flight.
			if ev.Bytes > 0 {
				link.observeReceived(float64(ev.Bytes), time.Now())
			}
			continue
		case protocol.InputSetParams:
			if ev.Quality > 0 {
				encoders.get().SetQuality(ev.Quality)
			}
			continue
		}
		applyInput(ev, in, cptr)
	}
}

// watchLockScreen tells the viewer when the host switches to a desktop this
// agent cannot capture (Windows lock / sign-in screen), so a blank stream is
// explained rather than looking like a broken connection. It keeps streaming:
// the frames resume by themselves once someone signs back in.
func watchLockScreen(ctx context.Context, writeMsg func(int, []byte) error) {
	const lockedNote = "This host is locked. Windows shows the sign-in screen on a separate secure desktop that the agent cannot capture — sign in at the machine (or via RDP) to resume the view."
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	sent := false
	for {
		locked := capture.ScreenLocked()
		if locked != sent {
			msg := ""
			if locked {
				msg = lockedNote
			}
			if b, err := json.Marshal(protocol.NoticeMsg{T: "notice", Message: msg}); err == nil {
				writeMsg(websocket.TextMessage, b)
			}
			sent = locked
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func applyInput(ev protocol.InputEvent, in capture.Injector, cptr capture.Capturer) {
	if in == nil {
		return // view-only session
	}
	// Viewer coordinates are relative to the captured region; add its origin so
	// input lands on the right monitor when viewing one display or the union.
	b := cptr.Bounds()
	ax, ay := b.Min.X+ev.X, b.Min.Y+ev.Y
	switch ev.T {
	case protocol.InputMouseMove:
		in.MouseMove(ax, ay)
	case protocol.InputMouseMoveRel:
		// Deliberately not offset by the capture origin: a delta is not a place.
		in.MouseMoveRel(ev.DX, ev.DY)
	case protocol.InputMouseDown:
		// While the pointer is captured there is no place to move it to, and
		// moving it is what breaks the application's own aim.
		if !ev.Rel {
			in.MouseMove(ax, ay)
		}
		in.MouseButton(ev.Button, true)
	case protocol.InputMouseUp:
		if !ev.Rel {
			in.MouseMove(ax, ay)
		}
		in.MouseButton(ev.Button, false)
	case protocol.InputScroll:
		in.Scroll(ev.DX, ev.DY)
	case protocol.InputKeyDown:
		in.Key(ev.Code, true)
	case protocol.InputKeyUp:
		in.Key(ev.Code, false)
	case protocol.InputType:
		if err := in.TypeText(ev.Text); err != nil {
			log.Printf("TypeText error: %v", err) // don't log the text itself (privacy)
		}
	}
}

func sendErr(ws *websocket.Conn, msg string) {
	b, _ := json.Marshal(map[string]string{"t": "error", "message": msg})
	ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	ws.WriteMessage(websocket.TextMessage, b)
}

// cursorShapePayload renders one pointer shape as a message for the viewer.
//
// PNG rather than raw pixels: a cursor is mostly transparent, which compresses
// to almost nothing, and it arrives as something a browser can draw directly
// rather than something the viewer has to assemble.
func cursorShapePayload(cur capture.Cursor, id uint64) ([]byte, error) {
	img, hx, hy, ok := cur.ShapeImage(id)
	if !ok || img == nil {
		return nil, fmt.Errorf("cursor shape %d unavailable", id)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	b := img.Bounds()
	return json.Marshal(protocol.CursorShapeMsg{
		T: "cursorimg", ID: id,
		W: b.Dx(), H: b.Dy(), HotX: hx, HotY: hy,
		PNG: base64.StdEncoding.EncodeToString(buf.Bytes()),
	})
}

// dialInput opens the session's second socket, the one carrying input.
//
// The same ticket as the media socket: it is the same session, and the channel
// is named in the query rather than in a second credential — one grant, two
// connections.
func (a *Agent) dialInput(ctx context.Context, ss protocol.StartSession) (*websocket.Conn, error) {
	u, err := a.wsURL("/agent/session", url.Values{"token": {ss.Token}, "ch": {"input"}})
	if err != nil {
		return nil, err
	}
	ws, _, err := a.dialer.DialContext(ctx, u, nil)
	if err != nil {
		return nil, err
	}
	return ws, nil
}

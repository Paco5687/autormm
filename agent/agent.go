// Package agent implements the autormm host agent: it maintains an outbound
// control connection to the server, pushes telemetry, and serves remote-desktop
// sessions on demand.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Paco5687/autormm/internal/capture"
	"github.com/Paco5687/autormm/internal/metrics"
	"github.com/Paco5687/autormm/internal/protocol"
	"github.com/Paco5687/autormm/internal/wol"
)

// Version is set at release time via -ldflags -X (see .goreleaser.yaml). It must
// be a var, not a const, for the linker to override it.
var Version = "dev"

// Config configures the agent.
type Config struct {
	Server      string        // e.g. https://rmm.example.com or ws://host:8765
	EnrollToken string        // must match the server's enroll token
	AgentID     string        // stable id; defaults to hostname
	Tags        string        // free-form labels
	Interval    time.Duration // metrics push interval
	Insecure    bool          // skip TLS verify (self-signed homelab certs)
	AllowExec   bool          // permit remote command execution
	Elevated    bool          // this is the privileged (SYSTEM/root) helper channel
	Console     bool          // this is the SYSTEM console worker (follows the input desktop; can capture the lock screen)
}

// Agent is a running host agent.
type Agent struct {
	cfg       Config
	collector *metrics.Collector
	hostname  string
	os        string
	platform  string
	arch      string
	dialer    *websocket.Dialer
	onStatus  func(bool)    // optional: connection-state callback (for the tray)
	onUpdate  func()        // optional: run a self-update check (set by the main)
	reconnect chan struct{} // Refresh() pokes this to force an immediate reconnect
	// rootCtx is the agent's whole lifetime. Media sessions hang off this, not
	// off the per-connection context: a control-socket blip must not tear down a
	// remote-desktop session that is streaming perfectly well on its own socket.
	rootCtx context.Context
	// screens enforces one screen session at a time on this host.
	screens screenSessions
}

// SetUpdateHook registers a function that checks the hub for a newer agent and
// self-updates. Called when the hub pushes an update-now request.
func (a *Agent) SetUpdateHook(fn func()) { a.onUpdate = fn }

// Hostname returns the agent's reported host name.
func (a *Agent) Hostname() string { return a.hostname }

// SetStatusHook registers a callback invoked with true when the control
// connection registers and false when it drops. Used by the tray to reflect
// live status. Must be set before Run.
func (a *Agent) SetStatusHook(fn func(bool)) { a.onStatus = fn }

// Refresh forces the agent to drop any current connection and reconnect now
// (skipping backoff). Safe to call from any goroutine.
func (a *Agent) Refresh() {
	select {
	case a.reconnect <- struct{}{}:
	default:
	}
}

func (a *Agent) emitStatus(connected bool) {
	if a.onStatus != nil {
		a.onStatus(connected)
	}
}

// New builds an agent from cfg, filling defaults.
func New(cfg Config) *Agent {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	host, osName, platform, arch := metrics.HostInfo()
	if cfg.AgentID == "" {
		cfg.AgentID = host
	}
	d := *websocket.DefaultDialer
	d.HandshakeTimeout = 15 * time.Second
	if cfg.Insecure {
		d.TLSClientConfig = insecureTLS()
	}
	return &Agent{
		cfg:       cfg,
		collector: metrics.New(8),
		hostname:  host,
		os:        osName,
		platform:  platform,
		arch:      arch,
		dialer:    &d,
		reconnect: make(chan struct{}, 1),
	}
}

// Run connects and reconnects until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	a.rootCtx = ctx
	if a.cfg.Console {
		// This process serves the screen from the console session; make capture
		// and input follow the active input desktop (lock / sign-in included).
		capture.FollowInputDesktop()
		// A capture, input or cursor thread that stops answering cannot be
		// revived from here; start over instead of serving black pictures.
		capture.OnDesktopStall(func(thread, stage string, stuck time.Duration) {
			a.stuck(fmt.Sprintf("the %s thread has been inside %s for %v", thread, stage, stuck.Round(time.Second)))
		})
	}
	if a.cfg.Elevated {
		// The session-0 helper can't capture a desktop itself, but it can launch
		// and babysit a worker inside the console session that can.
		go a.superviseConsole(ctx)
	}
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		start := time.Now()
		err := a.session(ctx)
		a.emitStatus(false)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A healthy connection just dropped (e.g. the hub restarted for an update)
		// — reconnect quickly instead of carrying a grown backoff.
		if time.Since(start) > 10*time.Second {
			backoff = time.Second
		}
		log.Printf("connection lost: %v -- reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.reconnect: // manual refresh -- reconnect immediately
			backoff = time.Second
			continue
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// displayPoll is how often an agent with no display looks for one. Variables
// rather than constants so a test can drive them; nothing else reassigns them.
var (
	displayPoll      = 15 * time.Second
	captureAvailable = capture.Available
)

// waitForDisplay ends the control connection once screen capture has become
// possible, so the agent reconnects and registers the truth. It runs only while
// the host is un-streamable, and an X connection that fails because there is no
// display to connect to costs nothing.
func (a *Agent) waitForDisplay(ctx context.Context, reconnect func()) {
	t := time.NewTicker(displayPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if captureAvailable() {
				log.Printf("a display appeared -- reconnecting to register as streamable")
				reconnect()
				return
			}
		}
	}
}

// sessionCtx returns the context media sessions should use: the agent's
// lifetime, so they survive control-channel reconnects.
func (a *Agent) sessionCtx() context.Context {
	if a.rootCtx != nil {
		return a.rootCtx
	}
	return context.Background()
}

// session runs one connected lifetime of the control channel.
func (a *Agent) session(ctx context.Context) error {
	ctrlURL, err := a.controlURL()
	if err != nil {
		return err
	}
	header := http.Header{"Authorization": {"Bearer " + a.cfg.EnrollToken}}
	ws, _, err := a.dialer.DialContext(ctx, ctrlURL, header)
	if err != nil {
		return err
	}
	defer ws.Close()

	reg := protocol.Register{
		Type:         protocol.TypeRegister,
		AgentID:      a.cfg.AgentID,
		Hostname:     a.hostname,
		OS:           a.os,
		Platform:     a.platform,
		Arch:         a.arch,
		AgentVersion: Version,
		// The session-0 elevated helper has no desktop; the console worker does
		// (it follows the input desktop) and streams the screen, lock screen
		// included.
		CanStream:   captureAvailable() && (!a.cfg.Elevated || a.cfg.Console),
		CanExec:     a.cfg.AllowExec,
		Elevated:    a.cfg.Elevated,
		Console:     a.cfg.Console,
		EncoderCaps: capture.EncoderCaps(), // jpeg-tile always; webcodecs-h264 if ffmpeg present
		Facts:       metrics.Facts(),
		Tags:        a.cfg.Tags,
	}
	if err := ws.WriteJSON(reg); err != nil {
		return err
	}
	log.Printf("registered with %s as %q (stream=%v)", a.cfg.Server, a.cfg.AgentID, reg.CanStream)
	a.emitStatus(true)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// CanStream was settled just above and is sent once per connection, so an
	// agent that came up before its display did would stay un-streamable for the
	// life of this socket, with the dashboard greying out Remote long after the
	// session arrived. That is the ordinary case on a Linux desktop: the install
	// enables lingering, so systemd starts the agent at boot and the graphical
	// session follows some seconds later.
	if !reg.CanStream && !a.cfg.Elevated {
		go a.waitForDisplay(ctx, cancel)
	}

	// ReadMessage below does not observe ctx; close the socket on shutdown so
	// the read unblocks promptly (otherwise the agent lingers until the read
	// deadline and the server keeps seeing it online).
	go func() {
		<-ctx.Done()
		ws.Close()
	}()

	// writes are serialised through this channel
	out := make(chan any, 8)
	go a.writer(ctx, ws, out)
	go a.metricsLoop(ctx, out)

	// read loop
	ws.SetReadLimit(1 << 20)
	for {
		ws.SetReadDeadline(time.Now().Add(45 * time.Second))
		_, data, err := ws.ReadMessage()
		if err != nil {
			return err
		}
		var env protocol.Envelope
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		switch env.Type {
		case protocol.TypePing:
			select {
			case out <- protocol.Pong{Type: protocol.TypePong}:
			default:
			}
		case protocol.TypeStartSession:
			var ss protocol.StartSession
			if json.Unmarshal(data, &ss) == nil {
				// Deliberately the root context, not this connection's.
				go a.safeStartSession(a.sessionCtx(), ss)
			}
		case protocol.TypeStopSession:
			// media sockets close on their own when the relay ends; nothing to do
		case protocol.TypeExec:
			var req protocol.ExecRequest
			if json.Unmarshal(data, &req) == nil {
				go a.runExec(ctx, out, req)
			}
		case protocol.TypeInventory:
			var req protocol.InventoryRequest
			if json.Unmarshal(data, &req) == nil {
				go a.runInventory(ctx, out, req)
			}
		case protocol.TypeProcRestart:
			var req protocol.ProcRestartRequest
			if json.Unmarshal(data, &req) == nil {
				go a.restartProc(ctx, out, req)
			}
		case protocol.TypeUninstall:
			var req protocol.UninstallRequest
			if json.Unmarshal(data, &req) == nil {
				go a.runUninstall(out, req)
			}
		case protocol.TypeWOL:
			var req protocol.WOLRequest
			if json.Unmarshal(data, &req) == nil && len(req.MACs) > 0 {
				go func() {
					if err := wol.Send(req.MACs); err != nil {
						log.Printf("wake-on-lan: %v", err)
					} else {
						log.Printf("wake-on-lan: broadcast for %v", req.MACs)
					}
				}()
			}
		case protocol.TypeUpdateNow:
			if a.onUpdate != nil {
				go a.onUpdate()
			}
		}
	}
}

func (a *Agent) writer(ctx context.Context, ws *websocket.Conn, out <-chan any) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-out:
			ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := ws.WriteJSON(msg); err != nil {
				return
			}
		}
	}
}

func (a *Agent) metricsLoop(ctx context.Context, out chan<- any) {
	// Prime CPU/net counters immediately, then send on the interval.
	a.collector.Collect()
	t := time.NewTicker(a.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m := a.collector.Collect()
			m.Type = protocol.TypeMetrics
			select {
			case out <- m:
			case <-ctx.Done():
				return
			default:
			}
		}
	}
}

func (a *Agent) controlURL() (string, error) {
	return a.wsURL("/agent/ws", nil)
}

// wsURL converts the configured server base into a ws/wss URL for path.
func (a *Agent) wsURL(path string, q url.Values) (string, error) {
	base := strings.TrimRight(a.cfg.Server, "/")
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	case "":
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	if q != nil {
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

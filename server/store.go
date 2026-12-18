package server

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/Paco5687/autormm/internal/protocol"
)

// host is the server-side record for one monitored machine.
type host struct {
	reg      protocol.Register
	lastSeen time.Time
	online   bool
	metrics  *protocol.Metrics
	cpuHist  []float64
	memHist  []float64
	conn     *agentConn // interactive control connection (tray/user session); nil when offline
	elevConn *agentConn // optional privileged (SYSTEM/root) helper connection
	// consConn is a SYSTEM worker running in the console session, attached to
	// whichever desktop currently has input. It is preferred for screen sessions
	// because it can also capture the lock / sign-in screen, which the
	// user-session agent is denied access to.
	consConn *agentConn
	// What the two channels that can serve a screen said about themselves when
	// they registered. reg above is the host's identity and is adopted from
	// whichever channel is to hand, the elevated helper included — so it cannot
	// answer "can this host stream", which is a question about one process.
	connReg protocol.Register
	consReg protocol.Register
}

// Store keeps the live registry of hosts.
type Store struct {
	mu           sync.RWMutex
	hosts        map[string]*host
	historyLen   int
	offlineAfter time.Duration
	history      *History // persisted samples; may be nil
}

// NewStore creates an empty store. history may be nil to disable persistence.
func NewStore(historyLen int, offlineAfter time.Duration, history *History) *Store {
	return &Store{
		hosts:        map[string]*host{},
		historyLen:   historyLen,
		offlineAfter: offlineAfter,
		history:      history,
	}
}

// register records (or refreshes) a host and attaches its control connection.
// Any previous connection for the same agent id is returned so the caller can
// close it.
func (s *Store) register(reg protocol.Register, conn *agentConn) (old *agentConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[reg.AgentID]
	if h == nil {
		h = &host{}
		s.hosts[reg.AgentID] = h
	}
	h.lastSeen = time.Now()
	switch {
	case reg.Console:
		old = h.consConn
		h.consConn = conn
		h.consReg = reg
		if h.conn == nil {
			h.reg = reg // no user-session agent yet — adopt this identity
		}
	case reg.Elevated:
		old = h.elevConn
		h.elevConn = conn
		if h.conn == nil {
			h.reg = reg
		}
	default:
		old = h.conn
		h.conn = conn
		h.connReg = reg
		h.reg = reg
	}
	h.online = h.anyConn()
	return old
}

// anyConn reports whether any of the host's channels are connected.
func (h *host) anyConn() bool {
	return h.conn != nil || h.elevConn != nil || h.consConn != nil
}

// screen returns the connection that should serve a screen session, and what
// that connection registered as. The console worker wins when it can stream: it
// follows the active input desktop, so it keeps working across lock / sign-in /
// UAC, which the user-session agent cannot.
//
// A worker that has said it cannot stream — it came up before the display did,
// and will register again when that changes — is passed over for a user-session
// agent, and returned only when there is nothing else.
func (h *host) screen() (*agentConn, *protocol.Register) {
	switch {
	case h.consConn != nil && (h.consReg.CanStream || h.conn == nil):
		return h.consConn, &h.consReg
	case h.conn != nil:
		return h.conn, &h.connReg
	}
	return nil, nil
}

func (h *host) screenConn() *agentConn {
	c, _ := h.screen()
	return c
}

// canStream reports whether a screen session on this host would have something
// to show. It is read from the registration of the connection that would serve
// it, never from the host's adopted identity: after a reboot nobody is signed
// in, the identity is the elevated helper's or the console worker's depending
// on which registered last, and the helper never streams — so whenever the
// helper got through last, Remote was refused with the sign-in screen ready
// and waiting, until someone logged in at the machine.
func (h *host) canStream() bool {
	c, reg := h.screen()
	return c != nil && reg.CanStream
}

// disconnect marks a host offline if the given connection is still the current one.
func (s *Store) disconnect(agentID string, conn *agentConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[agentID]
	if h == nil {
		return
	}
	if h.conn == conn {
		h.conn = nil
	}
	if h.elevConn == conn {
		h.elevConn = nil
	}
	if h.consConn == conn {
		h.consConn = nil
	}
	h.online = h.anyConn()
}

// updateMetrics stores the latest snapshot and appends to history ring buffers.
func (s *Store) updateMetrics(agentID string, m *protocol.Metrics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[agentID]
	if h == nil {
		return
	}
	h.metrics = m
	h.lastSeen = time.Now()
	h.cpuHist = ring(h.cpuHist, m.CPUPercent, s.historyLen)
	h.memHist = ring(h.memHist, m.MemPercent, s.historyLen)
	s.history.Insert(agentID, m) // no-op when history is nil
}

// connFor returns the connection that serves screen sessions for a host (the
// console worker when one is attached, else the user-session agent), or nil.
func (s *Store) connFor(agentID string) *agentConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if h := s.hosts[agentID]; h != nil {
		return h.screenConn()
	}
	return nil
}

// onlineConns returns the control connections of all currently-online hosts.
func (s *Store) onlineConns() []*agentConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var conns []*agentConn
	for _, h := range s.hosts {
		if h.conn != nil {
			conns = append(conns, h.conn)
		}
		if h.elevConn != nil {
			conns = append(conns, h.elevConn)
		}
		if h.consConn != nil {
			conns = append(conns, h.consConn)
		}
	}
	return conns
}

// controlConns returns the connections an instruction to the host itself must
// reach: the interactive agent and the elevated helper.
//
// The console worker is deliberately left out. It is a transient child the
// elevated helper launches into the console session and takes with it, it runs
// from the helper's own binary, and asking it to uninstall would have it tear
// down its parent's install from underneath it.
func (s *Store) controlConns(agentID string) []*agentConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.hosts[agentID]
	if h == nil {
		return nil
	}
	var conns []*agentConn
	if h.conn != nil {
		conns = append(conns, h.conn)
	}
	if h.elevConn != nil {
		conns = append(conns, h.elevConn)
	}
	return conns
}

// stillConnected reports whether anything of this host is still attached.
func (s *Store) stillConnected(agentID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.hosts[agentID]
	return h != nil && h.anyConn()
}

// canStream reports whether a host can serve a screen session right now. It
// needs a connection with a desktop in front of it: the elevated helper keeps a
// host online but runs in session 0, with no user desktop to capture.
func (s *Store) canStream(agentID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.hosts[agentID]
	return h != nil && h.canStream()
}

// canExec reports whether a host can run commands (via its elevated helper if
// present, else the interactive agent).
func (s *Store) canExec(agentID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.hosts[agentID]
	if h == nil {
		return false
	}
	return h.elevConn != nil || (h.online && h.reg.CanExec)
}

// execConn returns the connection to run commands on — the privileged helper
// when attached (so exec/service/patch run as SYSTEM/root), else the interactive
// agent.
func (s *Store) execConn(agentID string) *agentConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.hosts[agentID]
	if h == nil {
		return nil
	}
	if h.elevConn != nil {
		return h.elevConn
	}
	return h.conn
}

// hasElevated reports whether a privileged helper is attached to the host.
func (s *Store) hasElevated(agentID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.hosts[agentID]
	return h != nil && h.elevConn != nil
}

// osFor returns a host's reported OS ("linux", "windows", …), or "" if unknown.
func (s *Store) osFor(agentID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if h := s.hosts[agentID]; h != nil {
		return h.reg.OS
	}
	return ""
}

// encoderCaps returns the video codecs the process that would serve a screen
// session can produce.
func (s *Store) encoderCaps(agentID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := s.hosts[agentID]
	if h == nil {
		return nil
	}
	if _, reg := h.screen(); reg != nil {
		return reg.EncoderCaps
	}
	return h.reg.EncoderCaps
}

// views returns a stable, sorted snapshot for the API.
func (s *Store) views() []protocol.HostView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]protocol.HostView, 0, len(s.hosts))
	for _, h := range s.hosts {
		out = append(out, s.viewLocked(h))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Online != out[j].Online {
			return out[i].Online // online first
		}
		return out[i].Hostname < out[j].Hostname
	})
	return out
}

func (s *Store) viewLocked(h *host) protocol.HostView {
	v := protocol.HostView{
		AgentID:      h.reg.AgentID,
		Hostname:     h.reg.Hostname,
		OS:           h.reg.OS,
		Platform:     h.reg.Platform,
		Arch:         h.reg.Arch,
		AgentVersion: h.reg.AgentVersion,
		// Screen sessions bind to a connection with a desktop, so streaming is
		// only possible while one is live. Without this the elevated helper
		// alone keeps the host "online" with a stale registration, and Remote
		// stays clickable after the user logs out — opening onto a black canvas.
		CanStream:  h.canStream(),
		CanExec:    h.reg.CanExec || h.elevConn != nil,
		Elevated:   h.elevConn != nil,
		Console:    h.consConn != nil,
		Facts:      h.reg.Facts,
		Tags:       h.reg.Tags,
		Online:     h.online,
		LastSeen:   h.lastSeen,
		Metrics:    h.metrics,
		CPUHistory: append([]float64(nil), h.cpuHist...),
		MemHistory: append([]float64(nil), h.memHist...),
	}
	v.Alerts = computeAlerts(h, s.offlineAfter)
	return v
}

// computeAlerts derives simple threshold warnings for the dashboard.
func computeAlerts(h *host, offlineAfter time.Duration) []string {
	var a []string
	if !h.online {
		a = append(a, "offline")
		return a
	}
	if time.Since(h.lastSeen) > offlineAfter {
		a = append(a, "stale (no recent telemetry)")
	}
	m := h.metrics
	if m == nil {
		return a
	}
	if m.CPUPercent >= 90 {
		a = append(a, "high CPU")
	}
	if m.MemPercent >= 90 {
		a = append(a, "high memory")
	}
	for _, d := range m.Disks {
		if d.Percent >= 90 {
			a = append(a, "disk "+d.Mount+" almost full")
		}
	}
	if m.RebootPending {
		// The reason rides along in the chip text so a host that keeps claiming
		// a restart says what is asking, rather than needing regedit to find out.
		if m.RebootReason != "" {
			a = append(a, "reboot pending ("+m.RebootReason+")")
		} else {
			a = append(a, "reboot pending")
		}
	}
	for _, d := range m.Smart {
		if !d.Healthy() {
			// The chip that matters most on a storage box: this drive is losing
			// surface, whatever its firmware claims.
			a = append(a, d.Device+" failing")
		}
	}
	return a
}

// reaper periodically wakes so time-based alerts refresh even without new data.
func (s *Store) reaper(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// Nothing to mutate here; online flips happen on disconnect. This
			// ticker exists so future periodic maintenance has a home.
		}
	}
}

func ring(buf []float64, v float64, max int) []float64 {
	buf = append(buf, v)
	if len(buf) > max {
		buf = buf[len(buf)-max:]
	}
	return buf
}

// remove drops a host from the registry.
//
// It refuses while the agent is still connected, and says so, because removing
// one that is running is a no-op with a delay on it: the agent re-registers
// within seconds and the card comes back, which reads as the button being
// broken. Decommissioning a machine means its agent is gone, so this is the
// case that matters; anything else wants the agent stopped first.
func (s *Store) remove(agentID string) (removed, online bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[agentID]
	if h == nil {
		return false, false
	}
	if h.anyConn() {
		return false, true
	}
	delete(s.hosts, agentID)
	return true, false
}

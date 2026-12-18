package server

import (
	"testing"
	"time"

	"github.com/Paco5687/autormm/internal/protocol"
)

// The Windows elevated helper (#49) is a second connection for the SAME host.
// Screen/input sessions must always bind to the interactive (user-session)
// connection — a SYSTEM service in session 0 cannot see the user's desktop or
// inject input into it — while exec/service work prefers the elevated one.
func TestElevatedHelperDoesNotStealInteractiveConn(t *testing.T) {
	interactive := protocol.Register{AgentID: "win11", Elevated: false, CanStream: true}
	elevated := protocol.Register{AgentID: "win11", Elevated: true, CanStream: false}

	// The service starts at boot, so it often registers BEFORE the user logs in
	// and the tray connects. Both orders must end up routing the same way.
	for _, tc := range []struct {
		name  string
		first protocol.Register
		last  protocol.Register
	}{
		{"elevated first (boot before logon)", elevated, interactive},
		{"interactive first", interactive, elevated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore(10, time.Minute, nil)
			cFirst, cLast := &agentConn{}, &agentConn{}
			s.register(tc.first, cFirst)
			s.register(tc.last, cLast)

			wantInteractive, wantElevated := cFirst, cLast
			if tc.first.Elevated {
				wantInteractive, wantElevated = cLast, cFirst
			}

			if got := s.connFor("win11"); got != wantInteractive {
				t.Errorf("connFor returned the wrong connection: sessions would bind to the SYSTEM helper")
			}
			if got := s.execConn("win11"); got != wantElevated {
				t.Errorf("execConn should prefer the elevated helper")
			}
			if !s.hasElevated("win11") {
				t.Errorf("hasElevated = false, want true")
			}
			// The host's advertised identity must come from the interactive
			// agent, or the dashboard shows the host as non-streamable.
			if v := s.viewLocked(s.hosts["win11"]); !v.CanStream {
				t.Errorf("CanStream = false; the elevated helper overwrote the interactive registration")
			}
		})
	}
}

// With only the elevated helper attached the host is still online (exec and
// service control work), but there is no user desktop to stream. If CanStream
// stayed true off the stale registration, Remote would still be clickable and
// open onto a black canvas — the session has nothing to bind to.
func TestCanStreamFalseWithoutInteractiveConn(t *testing.T) {
	s := NewStore(10, time.Minute, nil)
	tray, elev := &agentConn{}, &agentConn{}
	s.register(protocol.Register{AgentID: "win11", CanStream: true}, tray)
	s.register(protocol.Register{AgentID: "win11", Elevated: true, CanExec: true}, elev)

	// The user logs out (or reboots): the tray drops, the SYSTEM service stays.
	s.disconnect("win11", tray)

	v := s.viewLocked(s.hosts["win11"])
	if !v.Online {
		t.Errorf("Online = false; the elevated helper is still connected")
	}
	if v.CanStream {
		t.Errorf("CanStream = true with no interactive connection — Remote would open a black screen")
	}
	if !v.CanExec {
		t.Errorf("CanExec = false; the elevated helper can still run commands")
	}

	// Logging back in restores streaming.
	s.register(protocol.Register{AgentID: "win11", CanStream: true}, &agentConn{})
	if v := s.viewLocked(s.hosts["win11"]); !v.CanStream {
		t.Errorf("CanStream = false after the interactive agent reconnected")
	}
}

// The SYSTEM console worker follows the input desktop, so it must serve screen
// sessions in preference to the user-session agent — that is what lets Remote
// see the lock / sign-in screen. Exec still goes to the elevated helper.
func TestConsoleWorkerPreferredForScreen(t *testing.T) {
	s := NewStore(10, time.Minute, nil)
	tray := &agentConn{}
	elev := &agentConn{}
	cons := &agentConn{}
	s.register(protocol.Register{AgentID: "win11", CanStream: true}, tray)
	s.register(protocol.Register{AgentID: "win11", Elevated: true, CanExec: true}, elev)
	s.register(protocol.Register{AgentID: "win11", Console: true, CanStream: true}, cons)

	if got := s.connFor("win11"); got != cons {
		t.Errorf("screen session bound to the wrong connection; want the console worker")
	}
	if got := s.execConn("win11"); got != elev {
		t.Errorf("exec should still prefer the elevated helper, not the console worker")
	}
	if !s.canStream("win11") {
		t.Errorf("canStream = false with a console worker attached")
	}

	// The console worker can capture the lock screen, so streaming survives the
	// user logging out — unlike a plain tray-only host.
	s.disconnect("win11", tray)
	if got := s.connFor("win11"); got != cons {
		t.Errorf("console worker dropped when the user session ended")
	}
	if !s.canStream("win11") {
		t.Errorf("canStream = false after logout despite the console worker")
	}

	// Losing the console worker falls back to the user-session agent.
	s.register(protocol.Register{AgentID: "win11", CanStream: true}, tray)
	s.disconnect("win11", cons)
	if got := s.connFor("win11"); got != tray {
		t.Errorf("did not fall back to the user-session agent after the console worker dropped")
	}
}

// Losing the elevated helper must not take the interactive connection down.
func TestElevatedDisconnectKeepsInteractive(t *testing.T) {
	s := NewStore(10, time.Minute, nil)
	tray, elev := &agentConn{}, &agentConn{}
	s.register(protocol.Register{AgentID: "win11", CanStream: true}, tray)
	s.register(protocol.Register{AgentID: "win11", Elevated: true}, elev)

	s.disconnect("win11", elev)
	if got := s.connFor("win11"); got != tray {
		t.Fatalf("interactive connection lost when the elevated helper dropped")
	}
	if s.hasElevated("win11") {
		t.Errorf("hasElevated = true after the helper disconnected")
	}
}

// After a reboot nobody is signed in, so the only connections are the SYSTEM
// helper and the console worker it launches. They register independently, each
// on its own backoff, and the helper — started earlier in the boot, before the
// network was up — is commonly the one that gets through last. The helper never
// streams, so if the host's streamability is read off whichever registered last,
// Remote is refused on a host whose sign-in screen is ready to be shown, and
// stays refused until someone signs in at the machine.
func TestRemoteAvailableAfterRebootInEitherOrder(t *testing.T) {
	elevated := protocol.Register{AgentID: "win11", Hostname: "WIN11", OS: "windows", Elevated: true, CanExec: true}
	console := protocol.Register{AgentID: "win11", Hostname: "WIN11", OS: "windows", Console: true, CanStream: true,
		EncoderCaps: []string{"jpeg-tile", "webcodecs-h264"}}

	for _, tc := range []struct {
		name        string
		first, last protocol.Register
	}{
		{"helper first, worker last", elevated, console},
		{"worker first, helper last", console, elevated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore(10, time.Minute, nil)
			conns := map[bool]*agentConn{true: {}, false: {}}
			s.register(tc.first, conns[tc.first.Console])
			s.register(tc.last, conns[tc.last.Console])

			if !s.canStream("win11") {
				t.Errorf("canStream = false: a screen session would be refused with the console worker attached")
			}
			if v := s.viewLocked(s.hosts["win11"]); !v.CanStream {
				t.Errorf("view.CanStream = false: the dashboard would grey out Remote")
			}
			if got := s.connFor("win11"); got != conns[true] {
				t.Errorf("screen session bound to the wrong connection; want the console worker")
			}
			if got := s.execConn("win11"); got != conns[false] {
				t.Errorf("exec should go to the elevated helper")
			}
			// The codec is negotiated against what the serving process can
			// encode, not against the helper's registration.
			if caps := s.encoderCaps("win11"); len(caps) != 2 {
				t.Errorf("encoderCaps = %v, want the console worker's", caps)
			}
		})
	}
}

// The helper reconnecting on its own — a network blip, a hub restart — must not
// take Remote away from a host whose console worker never went anywhere.
func TestHelperReconnectKeepsRemote(t *testing.T) {
	s := NewStore(10, time.Minute, nil)
	elev, cons := &agentConn{}, &agentConn{}
	s.register(protocol.Register{AgentID: "win11", Elevated: true, CanExec: true}, elev)
	s.register(protocol.Register{AgentID: "win11", Console: true, CanStream: true}, cons)

	s.disconnect("win11", elev)
	s.register(protocol.Register{AgentID: "win11", Elevated: true, CanExec: true}, &agentConn{})

	if !s.canStream("win11") {
		t.Errorf("canStream = false after the helper reconnected; the console worker is still attached")
	}
}

// A console worker that came up before the display did registers as unable to
// stream, and says so again once it can. Until then the signed-in user's agent
// is the one that can serve the screen, so it must not be passed over for a
// worker that has just said it cannot.
func TestScreenFallsBackWhileConsoleWorkerHasNoDisplay(t *testing.T) {
	s := NewStore(10, time.Minute, nil)
	tray, cons := &agentConn{}, &agentConn{}
	s.register(protocol.Register{AgentID: "win11", CanStream: true}, tray)
	s.register(protocol.Register{AgentID: "win11", Console: true, CanStream: false}, cons)

	if got := s.connFor("win11"); got != tray {
		t.Errorf("screen session bound to a console worker that cannot stream; want the user-session agent")
	}
	if !s.canStream("win11") {
		t.Errorf("canStream = false though the user-session agent can stream")
	}

	// The worker finds its display and re-registers: it takes over again.
	cons2 := &agentConn{}
	s.register(protocol.Register{AgentID: "win11", Console: true, CanStream: true}, cons2)
	if got := s.connFor("win11"); got != cons2 {
		t.Errorf("console worker not preferred once it could stream")
	}

	// With nobody signed in there is nothing to fall back to, and a worker that
	// cannot stream must not be advertised as if it could.
	s2 := NewStore(10, time.Minute, nil)
	s2.register(protocol.Register{AgentID: "win11", Elevated: true}, &agentConn{})
	s2.register(protocol.Register{AgentID: "win11", Console: true, CanStream: false}, &agentConn{})
	if s2.canStream("win11") {
		t.Errorf("canStream = true with only a console worker that has no display")
	}
}

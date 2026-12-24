package capture

import (
	"sync"
	"testing"
	"time"
)

// worker runs a dispatcher's jobs until stopped, optionally stalling forever on
// the first one — which is what a Windows syscall that never returns does to
// the real thing.
func worker(d *dispatcher, wedgeOn int) (stop func()) {
	done := make(chan struct{})
	go func() {
		n := 0
		for job := range d.jobs {
			n++
			if n == wedgeOn {
				d.runJob(func() {
					d.at("a call that never returns")
					<-done // never comes back, exactly like the fault this guards
				})
				return
			}
			d.runJob(job)
		}
	}()
	return func() { close(done) }
}

// A thread with no deadline waits as long as the work takes. Capture depends on
// this: blocking is how it waits for the screen to change, and a still screen
// blocks for the whole DXGI timeout on every frame.
func TestNoDeadlineWaitsForSlowWork(t *testing.T) {
	d := &dispatcher{name: "capture", jobs: make(chan func())}
	defer worker(d, 0)()

	var got string
	start := time.Now()
	ok := d.send(func() {
		time.Sleep(120 * time.Millisecond)
		got = "finished"
	})
	if !ok {
		t.Fatal("a job that finished was reported as incomplete")
	}
	if got != "finished" {
		t.Errorf("the caller was released before the job wrote its result: %q", got)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Error("did not actually wait")
	}
}

// A wedged worker must cost one event, not every event after it. This is the
// fault that took a session's input away entirely while video kept running,
// because capture has a thread of its own and never noticed.
func TestAWedgedWorkerDoesNotBlockLaterCallers(t *testing.T) {
	d := &dispatcher{name: "input", jobs: make(chan func()), timeout: 40 * time.Millisecond}
	defer worker(d, 1)() // the very first job never returns

	if ok := d.send(func() {}); ok {
		t.Error("the wedged job was reported as completed")
	}
	// The point: everything after it still returns rather than queueing behind
	// a worker that is never coming back.
	for i := 0; i < 3; i++ {
		start := time.Now()
		if ok := d.send(func() {}); ok {
			t.Errorf("call %d claimed to complete against a wedged worker", i)
		}
		if waited := time.Since(start); waited > 300*time.Millisecond {
			t.Errorf("call %d waited %v — it is queueing behind the wedge", i, waited)
		}
	}
}

// The completion flag is the contract that makes a timeout safe: a caller that
// reads a result must be able to tell a finished job from one still writing.
func TestIncompleteJobsAreReportedSoResultsAreNotRead(t *testing.T) {
	d := &dispatcher{name: "cursor", jobs: make(chan func()), timeout: 30 * time.Millisecond}
	release := make(chan struct{})
	stop := worker(d, 0)
	defer stop()

	var mu sync.Mutex
	var result string
	ok := d.send(func() {
		<-release
		mu.Lock()
		result = "late"
		mu.Unlock()
	})
	if ok {
		t.Fatal("a job still running was reported as complete")
	}
	// A caller honouring the flag never reads result, which is the whole point:
	// the job is still going to write it.
	close(release)
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if result != "late" {
		t.Errorf("the abandoned job did not finish on its own: %q", result)
	}
}

// Stalls must be visible without drowning the log they would be diagnosed from.
func TestStallsAreLoggedAtMostOncePerSecond(t *testing.T) {
	d := &dispatcher{name: "input"}
	first := d.lastWarn
	d.report("busy")
	if d.lastWarn.Equal(first) {
		t.Fatal("the first stall was not reported")
	}
	at := d.lastWarn
	for i := 0; i < 50; i++ {
		d.report("busy")
	}
	if !d.lastWarn.Equal(at) {
		t.Error("repeated stalls logged more than once a second")
	}
}

// A deadline releases the callers; it does nothing for the thread. Capture has
// no deadline at all, so a grab that never returns took every later session
// with it — each one handed its first frame to a thread that would never take
// it, and the operator got a black picture until the host was rebooted. The
// watch is what notices, and names the call.
func TestAStuckWorkerIsNoticedAndNamed(t *testing.T) {
	d := &dispatcher{name: "capture", jobs: make(chan func())}
	defer worker(d, 1)()
	go d.send(func() {}) // the job that never comes back

	type stall struct{ thread, stage string }
	got := make(chan stall, 4)
	stop := make(chan struct{})
	defer close(stop)
	go watchStalls([]*dispatcher{d}, 50*time.Millisecond, 10*time.Millisecond, stop,
		func(thread, stage string, _ time.Duration) { got <- stall{thread, stage} })

	select {
	case s := <-got:
		if s.thread != "capture" || s.stage != "a call that never returns" {
			t.Errorf("reported %+v, want the capture thread and the call it is in", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a worker stuck in one job was never reported")
	}
	// Once per stall: a handler that only logs must not be called every tick.
	select {
	case s := <-got:
		t.Errorf("the same stall was reported again: %+v", s)
	case <-time.After(150 * time.Millisecond):
	}
}

// Busy is not stuck. A thread that keeps finishing jobs — however many, and
// however close to the limit each one runs — is working.
func TestAWorkingWorkerIsNotReported(t *testing.T) {
	d := &dispatcher{name: "capture", jobs: make(chan func())}
	defer worker(d, 0)()

	stalled := make(chan string, 1)
	stop := make(chan struct{})
	defer close(stop)
	go watchStalls([]*dispatcher{d}, 80*time.Millisecond, 10*time.Millisecond, stop,
		func(thread, _ string, _ time.Duration) { stalled <- thread })

	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		d.send(func() { time.Sleep(20 * time.Millisecond) })
	}
	select {
	case thread := <-stalled:
		t.Errorf("%s was reported stuck while completing every job", thread)
	default:
	}
	if stuck, _ := d.stuck(time.Now()); stuck != 0 {
		t.Errorf("an idle worker reports being busy for %v", stuck)
	}
}

// Letting go of a finished session's capture must not wait forever on a thread
// that has no deadline of its own, or one stuck grab also strands the shutdown
// of the session that owned it.
func TestABoundedHandOffToAnUnboundedThreadGivesUp(t *testing.T) {
	d := &dispatcher{name: "capture", jobs: make(chan func())} // no timeout
	defer worker(d, 1)()
	go d.send(func() {}) // occupies the worker for good
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	if d.sendWithin(func() {}, 40*time.Millisecond) {
		t.Error("a job handed to a wedged worker was reported as completed")
	}
	if waited := time.Since(start); waited > 500*time.Millisecond {
		t.Errorf("waited %v on a thread that was never going to answer", waited)
	}
}

package capture

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// Handing work to a thread that must not move.
//
// Some Windows state is per-thread — which desktop a thread can see, and
// therefore what it can capture, inject into, or read the cursor from — so that
// work has to run on one pinned OS thread rather than wherever the scheduler
// puts a goroutine. This is the half of that arrangement with no Windows in it:
// the handing over, the waiting, and the deciding when to stop waiting. It
// lives here so it can be tested on any machine, because the semantics below
// are easy to get wrong and were, twice.

// dispatcher sends work to a worker goroutine and waits for it.
type dispatcher struct {
	name string
	jobs chan func()
	// timeout bounds how long a caller waits. Zero waits indefinitely, which is
	// right for work whose whole job is to block until something happens.
	timeout time.Duration

	warnMu   sync.Mutex
	lastWarn time.Time

	// busy is when the worker began the job it is on, in Unix nanoseconds, and
	// zero while it has none. stage names the step that job has reached. Both
	// exist for the stall watch below: a pinned thread that never comes back
	// cannot be seen from inside the call it is stuck in.
	busy  atomic.Int64
	stage atomic.Value // string
}

// runJob executes one job on the worker's own thread, recording that it is busy
// for as long as the job takes.
func (d *dispatcher) runJob(job func()) {
	d.busy.Store(time.Now().UnixNano())
	defer func() {
		d.busy.Store(0)
		d.at("")
	}()
	job()
}

// at records which step the running job has reached, so that a stall can name
// the call that did not return rather than only the thread it happened on.
func (d *dispatcher) at(stage string) { d.stage.Store(stage) }

// stuck reports how long the worker has been inside its current job, and where.
func (d *dispatcher) stuck(now time.Time) (time.Duration, string) {
	since := d.busy.Load()
	if since == 0 {
		return 0, ""
	}
	stage, _ := d.stage.Load().(string)
	return now.Sub(time.Unix(0, since)), stage
}

// send hands fn to the worker and reports whether it ran to completion.
//
// The return value is not decoration. On a timeout the job may still be
// running and still writing whatever it was going to write, so a caller that
// reads a result out of fn must check this first — otherwise it reads a value
// while another thread is writing it. Callers that only fire and forget can
// ignore it.
func (d *dispatcher) send(fn func()) bool { return d.sendWithin(fn, d.timeout) }

// sendWithin is send with the wait chosen by the caller, for the one job on an
// otherwise unbounded thread that must not wait forever: letting go of what a
// finished session held.
func (d *dispatcher) sendWithin(fn func(), timeout time.Duration) bool {
	done := make(chan struct{})
	job := func() {
		defer close(done)
		fn()
	}
	if timeout == 0 {
		d.jobs <- job
		<-done
		return true
	}
	select {
	case d.jobs <- job:
	case <-time.After(timeout):
		// The worker is inside something that has not come back. Do not join
		// the queue behind it: an unbounded wait here is how one stalled
		// syscall becomes a session that never accepts input again.
		d.report("busy: gave up handing off a job")
		return false
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		// Accepted but still running. The caller is released; the job will
		// finish in its own time, into memory the caller must not read.
		d.report("slow: a job has not returned")
		return false
	}
}

// report logs a stall at most once a second, so a wedged thread leaves a trail
// without burying the log it would be diagnosed from.
func (d *dispatcher) report(what string) {
	d.warnMu.Lock()
	defer d.warnMu.Unlock()
	if time.Since(d.lastWarn) < time.Second {
		return
	}
	d.lastWarn = time.Now()
	log.Printf("desktop-follow(%s): %s", d.name, what)
}

// stallLimit is how long one job may hold a pinned thread before the thread is
// given up for lost.
//
// The deadlines above keep callers from queueing behind a stalled thread; they
// do nothing for the thread, which is still inside a call that has not
// returned and cannot be interrupted from Go. For input that costs events. For
// capture, which has no deadline, it costs everything: every later session
// hands its first grab to a thread that will never take it, and the operator
// gets a black picture until the process is replaced.
//
// Thirty seconds because these threads do stall and recover: the cursor thread
// has been seen held for about ten while two displays woke up. A grab is 150 ms
// of waiting and a few milliseconds of work, so this is two orders of magnitude
// past busy.
const stallLimit = 30 * time.Second

var (
	stallMu      sync.Mutex
	stallHandler func(thread, stage string, stuck time.Duration)
)

// OnDesktopStall registers what to do when a desktop thread has been inside
// one job for longer than stallLimit. There is no in-process remedy — the
// thread is pinned and blocked in the kernel — so the caller's only real
// option is to arrange for the process to be replaced.
func OnDesktopStall(fn func(thread, stage string, stuck time.Duration)) {
	stallMu.Lock()
	stallHandler = fn
	stallMu.Unlock()
}

func reportStall(thread, stage string, stuck time.Duration) {
	if stage == "" {
		stage = "an unnamed step"
	}
	log.Printf("desktop-follow(%s): stuck in %s for %v", thread, stage, stuck.Round(time.Second))
	stallMu.Lock()
	fn := stallHandler
	stallMu.Unlock()
	if fn != nil {
		fn(thread, stage, stuck)
	}
}

// watchStalls checks the given workers every interval and calls onStall for
// one that has been inside a single job for limit or longer — once per job, so
// a handler that only logs is not called again every tick for the same stall.
func watchStalls(workers []*dispatcher, limit, interval time.Duration, stop <-chan struct{},
	onStall func(thread, stage string, stuck time.Duration)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	reported := map[*dispatcher]int64{} // the job (by start time) already reported
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			for _, d := range workers {
				since := d.busy.Load()
				if since == 0 || reported[d] == since {
					continue
				}
				if stuck, stage := d.stuck(now); stuck >= limit {
					reported[d] = since
					onStall(d.name, stage, stuck)
				}
			}
		}
	}
}

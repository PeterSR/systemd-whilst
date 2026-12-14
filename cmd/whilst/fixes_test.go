package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/PeterSR/systemd-whilst/systemd/eventsvc"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/eventlog"
)

func noEvent(eventlog.Event) (bool, error) { return false, nil }

// H1: after a gap, a level event at or below the new levels cursor is still
// seen, so a match that came and went across a restart is caught (as plain
// wait catches it).
func TestWaitLevelCatchesTransientMatchAcrossRestart(t *testing.T) {
	for _, level := range []bool{false, true} {
		r := newRig(t, 100)
		w := r.startWait(waitOpts{sels: sel(t, "rule.match:r=matched"), level: level, timeout: time.Hour})
		r.clk.blockUntil(t, 2)
		r.d.restart()
		r.d.add("rule.match", "r", "", "matched")
		r.d.add("rule.match", "r", "matched", "unmatched")
		r.d.levels = []eventlog.Level{{Kind: "rule.match", Name: "r", State: "unmatched"}}
		r.notes <- true
		c, err := w.result()
		if c != 0 || err != nil || !strings.Contains(w.out.String(), "(new) -> matched") {
			t.Errorf("level=%v: exit %d, err %v, out %q", level, c, err, w.out.String())
		}
	}
}

// flipAPI answers every Events with a gap in run a and every Levels with run b.
type flipAPI struct{ n atomic.Int64 }

func (f *flipAPI) Events(context.Context, string, string, uint32) (eventlog.Reply, error) {
	f.n.Add(1)
	return eventlog.Reply{Run: "a", Events: []eventlog.Event{}, Next: "a:0", Gap: true}, nil
}

func (f *flipAPI) Levels(context.Context) (eventsvc.LevelsReply, error) {
	return eventsvc.LevelsReply{Run: "b", Cursor: "b:0"}, nil
}

// H3: a run mismatch between Events and Levels waits the retry interval before
// reading again.
func TestFollowRunMismatchWaitsBeforeReadingAgain(t *testing.T) {
	api := &flipAPI{}
	clk := newFakeClock()
	f := &feed{api: api, clk: clk, notice: func(string) {}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- f.run(ctx, readSpec{onEvent: noEvent, onLevels: func(eventsvc.LevelsReply) (bool, error) { return false, nil }})
	}()
	clk.blockUntil(t, 1)
	if n := api.n.Load(); n != 1 {
		t.Fatalf("%d Events calls before the retry interval, want 1", n)
	}
	clk.advance(retryAfter)
	clk.blockUntil(t, 1)
	if n := api.n.Load(); n != 2 {
		t.Fatalf("%d Events calls after one interval, want 2", n)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// scriptAPI answers Events from a list, then repeats the last answer.
type scriptAPI struct {
	replies []eventlog.Reply
	errs    []error
	n       int
}

func (s *scriptAPI) Events(context.Context, string, string, uint32) (eventlog.Reply, error) {
	i := s.n
	s.n++
	if i >= len(s.replies) {
		i = len(s.replies) - 1
	}
	var err error
	if i < len(s.errs) {
		err = s.errs[i]
	}
	return s.replies[i], err
}

func (s *scriptAPI) Levels(context.Context) (eventsvc.LevelsReply, error) {
	return eventsvc.LevelsReply{}, nil
}

// H3: more with a next that does not move on, or a next that goes backwards
// within a run, is a protocol error and not an endless re-read.
func TestFollowNextNotAdvancingIsProtocolError(t *testing.T) {
	ev := eventlog.Event{Run: "a", Seq: 1, Kind: "rule.fired", Name: "x"}
	for name, replies := range map[string][]eventlog.Reply{
		"more without progress": {{Run: "a", Events: []eventlog.Event{ev}, Next: "a:1", More: true}},
		"backwards": {
			{Run: "a", Events: []eventlog.Event{ev}, Next: "a:5", More: true},
			{Run: "a", Events: []eventlog.Event{}, Next: "a:3"},
		},
	} {
		api := &scriptAPI{replies: replies}
		f := &feed{api: api, clk: newFakeClock(), notice: func(string) {}, poll: time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		printed := 0
		err := f.run(ctx, readSpec{once: name == "more without progress", onEvent: func(eventlog.Event) (bool, error) { printed++; return false, nil }})
		cancel()
		if !errors.Is(err, errProtocol) {
			t.Errorf("%s: %v", name, err)
		}
		if api.n > 3 || printed > 2 {
			t.Errorf("%s: %d calls, %d events printed", name, api.n, printed)
		}
	}
}

// M1: without --follow a read error ends the run with that error.
func TestFollowOnceReturnsALaterReadError(t *testing.T) {
	api := &scriptAPI{
		replies: []eventlog.Reply{{Run: "a", Events: []eventlog.Event{}, Next: "a:1", More: true}, {}},
		errs:    []error{nil, errors.New("gone")},
	}
	f := &feed{api: api, clk: realClock{}, retry: time.Millisecond, notice: func(string) {}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := f.run(ctx, readSpec{once: true, onEvent: noEvent})
	if err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("got %v", err)
	}
}

// failFirstEvents fails the first Events call after Levels worked, as a
// restart between the two would.
type failFirstEvents struct {
	*fakeDaemon
	failed atomic.Bool
}

func (f *failFirstEvents) Events(ctx context.Context, since, filter string, limit uint32) (eventlog.Reply, error) {
	if f.failed.CompareAndSwap(false, true) {
		return eventlog.Reply{}, errors.New("whilst went away")
	}
	return f.fakeDaemon.Events(ctx, since, filter, limit)
}

// L1: the initial Levels call is the first contact: a failure after it is
// retried and does not end wait with an error.
func TestWaitRetriesFailureAfterInitialLevels(t *testing.T) {
	r := newRig(t, 100)
	r.f.api = &failFirstEvents{fakeDaemon: r.d}
	w := r.startWait(waitOpts{sels: sel(t, "rule.fired"), timeout: time.Hour})
	waitFor(t, func() bool { return strings.Contains(r.noticeText(), "cannot read events") })
	r.clk.blockUntil(t, 2)
	r.d.add("rule.fired", "go", "", "")
	r.clk.advance(retryAfter)
	if c, err := w.result(); c != 0 || err != nil {
		t.Fatal(c, err)
	}
}

// M3 and L2: ErrStopping from a read is the down notice, once; while the
// restart watcher says down, nothing reads every retry interval; the up note
// reads again.
func TestFollowStoppingIsDownNoticeAndWaitsForUp(t *testing.T) {
	r := newRig(t, 100)
	c := r.follow(readSpec{})
	r.settle()
	r.d.mu.Lock()
	r.d.fail = ipc.ErrStopping
	r.d.mu.Unlock()
	r.clk.advance(safetyPoll)
	waitFor(t, func() bool { return strings.Contains(r.noticeText(), "stopped") })
	r.settle()
	before, _ := r.d.calls()
	for i := 0; i < 5; i++ {
		r.clk.advance(retryAfter)
		r.settle()
	}
	if n, _ := r.d.calls(); n != before {
		t.Fatalf("%d reads while down, want none", n-before)
	}
	r.notes <- false // the watcher agrees: still one notice
	r.d.mu.Lock()
	r.d.fail = nil
	r.d.mu.Unlock()
	r.d.add("rule.fired", "back", "", "")
	r.notes <- true
	waitFor(t, func() bool { return len(c.names()) == 1 })
	n := r.noticeText()
	if strings.Count(n, "stopped") != 1 || strings.Contains(n, "cannot read") || !strings.Contains(n, "(re)started") {
		t.Fatalf("notices %q", n)
	}
}

// L3: cancelling stops the output within a page.
func TestFollowStopsPrintingWhenCanceled(t *testing.T) {
	r := newRig(t, 100)
	for i := 0; i < 5; i++ {
		r.d.add("rule.fired", "e", "", "")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := 0
	err := r.f.run(ctx, readSpec{once: true, onEvent: func(eventlog.Event) (bool, error) {
		got++
		cancel()
		return false, nil
	}})
	if !errors.Is(err, context.Canceled) || got != 1 {
		t.Fatalf("err %v, %d events printed", err, got)
	}
}

// hangAPI never answers: its calls return when their context ends.
type hangAPI struct{}

func (hangAPI) Events(ctx context.Context, _, _ string, _ uint32) (eventlog.Reply, error) {
	<-ctx.Done()
	return eventlog.Reply{}, ctx.Err()
}

func (hangAPI) Levels(ctx context.Context) (eventsvc.LevelsReply, error) {
	<-ctx.Done()
	return eventsvc.LevelsReply{}, ctx.Err()
}

// H2: a daemon call that hangs does not stop --timeout from firing, nor a
// cancel from ending the command, whether the hang is in Levels or Events.
func TestWaitTimeoutAndCancelWorkWhileTheDaemonHangs(t *testing.T) {
	for _, since := range []string{"", "a:0"} {
		clk := newFakeClock()
		f := &feed{api: hangAPI{}, clk: clk, notice: func(string) {}}
		done := make(chan int, 1)
		go func() {
			c, _ := runWait(context.Background(), f, waitOpts{sels: sel(t, "rule.fired"), since: since, timeout: time.Minute}, &bytes.Buffer{})
			done <- c
		}()
		clk.blockUntil(t, 1)
		clk.advance(time.Minute)
		select {
		case c := <-done:
			if c != 1 {
				t.Errorf("since %q: timeout exit %d, want 1", since, c)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("since %q: wait did not time out", since)
		}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			c, _ := runWait(ctx, f, waitOpts{sels: sel(t, "rule.fired"), since: since, timeout: time.Hour, sigCode: func() int { return 143 }}, &bytes.Buffer{})
			done <- c
		}()
		clk.blockUntil(t, 1)
		cancel()
		select {
		case c := <-done:
			if c != 143 {
				t.Errorf("since %q: cancel exit %d, want 143", since, c)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("since %q: wait did not stop on cancel", since)
		}
	}
}

// H2: events --follow stops on cancel while a call hangs.
func TestEventsFollowCancelWhileTheDaemonHangs(t *testing.T) {
	f := &feed{api: hangAPI{}, clk: newFakeClock(), notice: func(string) {}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.run(ctx, readSpec{onEvent: noEvent}) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop on cancel")
	}
}

// stoppingAPI answers every call with ErrStopping.
type stoppingAPI struct{ hangAPI }

func (stoppingAPI) Levels(context.Context) (eventsvc.LevelsReply, error) {
	return eventsvc.LevelsReply{}, ipc.ErrStopping
}

// M3: wait at start against a stopping whilst says so and exits 2.
func TestWaitAtStartWhileStoppingSaysSo(t *testing.T) {
	f := &feed{api: stoppingAPI{}, clk: newFakeClock(), notice: func(string) {}}
	c, err := runWait(context.Background(), f, waitOpts{sels: sel(t, "rule.fired"), timeout: time.Hour}, &bytes.Buffer{})
	if c != 2 || err == nil || !strings.Contains(err.Error(), "stopping") || !strings.Contains(err.Error(), "try again") || !errors.Is(err, ipc.ErrStopping) {
		t.Fatal(c, err)
	}
}

// M2: a removal event does not match "=removed"; a value that reads
// "removed" does.
func TestWaitStateRemovedIgnoresRemovalEvents(t *testing.T) {
	r := newRig(t, 100)
	w := r.startWait(waitOpts{sels: sel(t, "fact.value:mode=removed"), timeout: time.Hour})
	r.clk.blockUntil(t, 2)
	r.d.mu.Lock()
	r.d.log.Append(eventlog.Event{Kind: "fact.value", Name: "mode", Prev: "a", State: "removed", Detail: map[string]any{"removed": true}})
	r.d.mu.Unlock()
	before, _ := r.d.calls()
	r.ring()
	waitFor(t, func() bool { n, _ := r.d.calls(); return n > before })
	r.clk.blockUntil(t, 2) // the read is processed and wait sleeps again
	select {
	case c := <-w.code:
		t.Fatalf("a removal matched =removed: exit %d, out %q", c, w.out.String())
	default:
	}
	r.d.add("fact.value", "mode", "a", "removed") // the value is "removed"
	r.ring()
	if c, err := w.result(); c != 0 || err != nil {
		t.Fatal(c, err)
	}
}

func TestSignalCodes(t *testing.T) {
	for sig, want := range map[os.Signal]int{syscall.SIGTERM: 143, syscall.SIGHUP: 129, syscall.SIGINT: 130} {
		if got := signalCode(sig); got != want {
			t.Errorf("%v: %d, want %d", sig, got, want)
		}
	}
	if (&signalState{}).code() != 130 {
		t.Error("default is not 130")
	}
}

// H2: the first signal cancels and the process exits after the grace (or on a
// second signal) even if the command is stuck, with the signal's code.
func TestWatchSignalsExitsAfterGraceOrSecondSignal(t *testing.T) {
	run := func(grace time.Duration, send ...os.Signal) (canceled bool, exitCode int, exited bool) {
		sigs := make(chan os.Signal, 2)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		finished := make(chan struct{})
		var mu sync.Mutex
		exitCh := make(chan int, 1)
		var st signalState
		go watchSignals(sigs, cancel, finished, &st, grace, func(c int) { mu.Lock(); exitCh <- c; mu.Unlock() })
		for _, s := range send {
			sigs <- s
		}
		select {
		case c := <-exitCh:
			return ctx.Err() != nil, c, true
		case <-time.After(2 * time.Second):
			return ctx.Err() != nil, 0, false
		}
	}
	if c, code, ok := run(20*time.Millisecond, syscall.SIGTERM); !c || !ok || code != 143 {
		t.Errorf("grace: canceled %v, exit %d (%v)", c, code, ok)
	}
	if c, code, ok := run(time.Hour, syscall.SIGHUP, syscall.SIGINT); !c || !ok || code != 129 {
		t.Errorf("second signal: canceled %v, exit %d (%v)", c, code, ok)
	}
	// A command that finishes within the grace is not cut off.
	sigs := make(chan os.Signal, 1)
	finished := make(chan struct{})
	exited := make(chan int, 1)
	ctx, cancel := context.WithCancel(context.Background())
	var st signalState
	go watchSignals(sigs, cancel, finished, &st, 100*time.Millisecond, func(c int) { exited <- c })
	sigs <- syscall.SIGINT
	<-ctx.Done()
	close(finished)
	select {
	case c := <-exited:
		t.Errorf("exited %d although the command finished", c)
	case <-time.After(300 * time.Millisecond):
	}
}

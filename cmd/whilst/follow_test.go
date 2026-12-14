package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PeterSR/systemd-whilst/systemd/eventsvc"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/eventlog"
)

// fakeClock is a clock whose timers fire only when Advance says so.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[*fakeTimer]struct{}
}

type fakeTimer struct {
	c    chan time.Time
	at   time.Time
	clk  *fakeClock
	done bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), timers: map[*fakeTimer]struct{}{}}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) clockTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: make(chan time.Time, 1), at: c.now.Add(d), clk: c}
	c.timers[t] = struct{}{}
	return t
}

func (t *fakeTimer) C() <-chan time.Time { return t.c }
func (t *fakeTimer) Stop() {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	delete(t.clk.timers, t)
}

func (c *fakeClock) active() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// blockUntil waits until n timers are pending, that is until the code under
// test is idle in a wait.
func (c *fakeClock) blockUntil(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.active() != n {
		if time.Now().After(deadline) {
			t.Fatalf("timers pending: %d, want %d", c.active(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for t := range c.timers {
		if !t.at.After(c.now) {
			select {
			case t.c <- c.now:
			default:
			}
			delete(c.timers, t)
		}
	}
}

// fakeDaemon is an event log behind the eventsAPI, with the engine's levels
// set by hand. restart swaps in a new log, a new run.
type fakeDaemon struct {
	mu          sync.Mutex
	log         *eventlog.Log
	levels      []eventlog.Level
	eventsCalls int
	levelsCalls int
	fail        error
	size        int
}

func newDaemon(size int) *fakeDaemon { return &fakeDaemon{log: eventlog.New(size), size: size} }

func (d *fakeDaemon) Events(since, filter string, limit uint32) (eventlog.Reply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.eventsCalls++
	if d.fail != nil {
		return eventlog.Reply{}, d.fail
	}
	sels, err := eventlog.ParseSelectorsJSON(filter)
	if err != nil {
		return eventlog.Reply{}, err
	}
	return d.log.Events(since, sels, int(limit))
}

func (d *fakeDaemon) Levels() (eventsvc.LevelsReply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.levelsCalls++
	if d.fail != nil {
		return eventsvc.LevelsReply{}, d.fail
	}
	return eventsvc.LevelsReply{Run: d.log.Run(), Cursor: d.log.Cursor().String(), Levels: append([]eventlog.Level(nil), d.levels...)}, nil
}

func (d *fakeDaemon) add(kind, name, prev, state string) eventlog.Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.log.Append(eventlog.Event{Kind: kind, Name: name, Prev: prev, State: state})
}

func (d *fakeDaemon) restart() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.log = eventlog.New(d.size)
	d.levels = nil
}

func (d *fakeDaemon) calls() (int, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.eventsCalls, d.levelsCalls
}

func (d *fakeDaemon) bell() ipc.Doorbell {
	c := d.log.Cursor()
	return ipc.Doorbell{Run: c.Run, Seq: c.Seq}
}

// rig is a feed over a fake daemon and clock.
type rig struct {
	t       *testing.T
	d       *fakeDaemon
	clk     *fakeClock
	f       *feed
	bells   chan ipc.Doorbell
	notes   chan bool
	mu      sync.Mutex
	notices []string
}

func newRig(t *testing.T, ring int) *rig {
	r := &rig{t: t, d: newDaemon(ring), clk: newFakeClock(), bells: make(chan ipc.Doorbell, 1), notes: make(chan bool, 16)}
	r.f = &feed{api: r.d, clk: r.clk, bells: r.bells, notes: r.notes, notice: func(s string) {
		r.mu.Lock()
		r.notices = append(r.notices, s)
		r.mu.Unlock()
	}}
	return r
}

func (r *rig) noticeText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.notices, "\n")
}

// ring rings the doorbell like the daemon: one pending, the newest replaces.
func (r *rig) ring() {
	b := r.d.bell()
	for {
		select {
		case r.bells <- b:
			return
		default:
			select {
			case <-r.bells:
			default:
			}
		}
	}
}

// collector runs feed.run in a goroutine and collects event names.
type collector struct {
	mu     sync.Mutex
	got    []string
	levels int
	done   chan error
	cancel context.CancelFunc
}

func (c *collector) names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.got...)
}

func (r *rig) follow(sp readSpec) *collector {
	ctx, cancel := context.WithCancel(context.Background())
	c := &collector{done: make(chan error, 1), cancel: cancel}
	r.t.Cleanup(cancel)
	sp.onEvent = func(ev eventlog.Event) (bool, error) {
		c.mu.Lock()
		c.got = append(c.got, ev.Name)
		c.mu.Unlock()
		return false, nil
	}
	if sp.onLevels != nil {
		inner := sp.onLevels
		sp.onLevels = func(lv eventsvc.LevelsReply) (bool, error) {
			c.mu.Lock()
			c.levels++
			c.mu.Unlock()
			return inner(lv)
		}
	}
	go func() { c.done <- r.f.run(ctx, sp) }()
	return c
}

func (r *rig) settle() { r.clk.blockUntil(r.t, 2) } // the poll timer and a timeout timer

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFollowDoorbellsAndNoDuplicates(t *testing.T) {
	r := newRig(t, 100)
	r.d.add("rule.match", "a", "", "matched")
	r.ring() // a doorbell before the first read, for an event the first read sees
	to := r.clk.NewTimer(time.Hour)
	c := r.follow(readSpec{timeout: to.C()})
	r.settle()
	eq(t, c.names(), []string{"a"})
	if n, _ := r.d.calls(); n != 1 {
		t.Fatalf("the doorbell that is already covered caused a read: %d calls", n)
	}
	r.d.add("rule.match", "b", "", "matched")
	r.d.add("rule.match", "c", "", "matched") // two events, one collapsed doorbell
	r.ring()
	waitFor(t, func() bool { return len(c.names()) == 3 })
	r.settle()
	eq(t, c.names(), []string{"a", "b", "c"})
	r.ring() // a repeated doorbell for what was read
	r.settle()
	if n, _ := r.d.calls(); n != 2 {
		t.Fatalf("calls %d, want 2", n)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFollowLostDoorbellSafetyPoll(t *testing.T) {
	r := newRig(t, 100)
	to := r.clk.NewTimer(time.Hour)
	c := r.follow(readSpec{timeout: to.C()})
	r.settle()
	r.d.add("rule.match", "a", "", "matched") // no doorbell
	r.clk.advance(29 * time.Second)
	r.settle()
	eq(t, c.names(), nil)
	r.clk.advance(time.Second)
	waitFor(t, func() bool { return len(c.names()) == 1 })
	r.settle()
}

func TestFollowPaging(t *testing.T) {
	r := newRig(t, 100)
	r.f.limit = 2
	for i := 0; i < 5; i++ {
		r.d.add("event.occurred", fmt.Sprint("e", i), "", "")
	}
	to := r.clk.NewTimer(time.Hour)
	c := r.follow(readSpec{timeout: to.C()})
	r.settle()
	eq(t, c.names(), []string{"e0", "e1", "e2", "e3", "e4"})
}

func TestFollowGapDoesNotSkipOrRepeat(t *testing.T) {
	r := newRig(t, 3)
	r.d.add("rule.fired", "e1", "", "")
	cur := r.d.log.Cursor().String()
	for _, n := range []string{"e2", "e3", "e4", "e5", "e6"} {
		r.d.add("rule.fired", n, "", "")
	}
	to := r.clk.NewTimer(time.Hour)
	c := r.follow(readSpec{since: cur, timeout: to.C()})
	r.settle()
	eq(t, c.names(), []string{"e4", "e5", "e6"}) // the ring kept the last three
	if !strings.Contains(r.noticeText(), "missing") {
		t.Fatalf("no gap notice: %q", r.noticeText())
	}
	r.d.add("rule.fired", "e7", "", "")
	r.ring()
	waitFor(t, func() bool { return len(c.names()) == 4 })
	r.settle()
	eq(t, c.names(), []string{"e4", "e5", "e6", "e7"})
}

func TestFollowGapWithLevelsIgnoresCoveredLevelEvents(t *testing.T) {
	r := newRig(t, 3)
	// The follower is behind: events 1..4 happened, the ring keeps 2..4.
	r.d.add("rule.match", "x", "", "matched")          // 1
	r.d.add("rule.match", "x", "matched", "unmatched") // 2
	r.d.add("rule.fired", "fire1", "", "")             // 3, an edge below the levels cursor
	r.d.add("rule.match", "x", "unmatched", "matched") // 4, covered by the levels
	r.d.levels = []eventlog.Level{{Kind: "rule.match", Name: "x", State: "matched"}}
	to := r.clk.NewTimer(time.Hour)
	var applied []string
	c := r.follow(readSpec{
		since:   r.d.log.Run() + ":0",
		timeout: to.C(),
		onLevels: func(lv eventsvc.LevelsReply) (bool, error) {
			applied = append(applied, lv.Cursor)
			return false, nil
		},
		floor: eventlog.Cursor{},
	})
	r.settle()
	// Level events 3.. at or below the cursor are dropped; the edge stays.
	eq(t, c.names(), []string{"fire1"})
	if len(applied) != 1 {
		t.Fatalf("levels applied %d times", len(applied))
	}
	r.d.add("rule.match", "x", "matched", "unmatched") // 5, after the levels cursor
	r.ring()
	waitFor(t, func() bool { return len(c.names()) == 2 })
	r.settle()
	eq(t, c.names(), []string{"fire1", "x"})
}

func TestFollowRunChangeMidWait(t *testing.T) {
	r := newRig(t, 100)
	r.d.add("rule.match", "old", "", "matched")
	to := r.clk.NewTimer(time.Hour)
	levelsSeen := 0
	c := r.follow(readSpec{
		timeout: to.C(),
		onLevels: func(lv eventsvc.LevelsReply) (bool, error) {
			levelsSeen++
			return false, nil
		},
	})
	r.settle()
	eq(t, c.names(), []string{"old"})
	r.d.restart() // whilst restarted: a new run
	r.d.add("engine.started", "", "", "")
	r.d.add("rule.fired", "new", "", "")
	r.notes <- false
	r.notes <- true
	r.ring()
	waitFor(t, func() bool { return len(c.names()) == 3 })
	r.settle()
	// engine.started is an edge, so it is passed; the new run is read from its first event.
	eq(t, c.names(), []string{"old", "", "new"})
	n := r.noticeText()
	for _, want := range []string{"stopped", "(re)started", "missing"} {
		if !strings.Contains(n, want) {
			t.Errorf("notices %q lack %q", n, want)
		}
	}
	if levelsSeen != 1 {
		t.Errorf("levels applied %d times after the restart, want 1", levelsSeen)
	}
}

func TestFollowOutageIsRetriedAndNoticedOnce(t *testing.T) {
	r := newRig(t, 100)
	to := r.clk.NewTimer(time.Hour)
	c := r.follow(readSpec{timeout: to.C()})
	r.settle()
	r.d.mu.Lock()
	r.d.fail = errors.New("whilst is stopping")
	r.d.mu.Unlock()
	r.clk.advance(30 * time.Second) // safety poll: the read fails
	waitFor(t, func() bool { return strings.Contains(r.noticeText(), "cannot read events") })
	r.settle()
	r.clk.advance(2 * time.Second) // retry fails too
	r.settle()
	if n := strings.Count(r.noticeText(), "cannot read"); n != 1 {
		t.Fatalf("notice repeated %d times", n)
	}
	r.d.mu.Lock()
	r.d.fail = nil
	r.d.mu.Unlock()
	r.d.add("rule.fired", "back", "", "")
	r.clk.advance(2 * time.Second)
	waitFor(t, func() bool { return len(c.names()) == 1 })
	c.cancel()
	if err := <-c.done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFollowFirstReadErrorIsReturned(t *testing.T) {
	r := newRig(t, 100)
	r.d.fail = errors.New("whilst is not running")
	err := r.f.run(context.Background(), readSpec{onEvent: func(eventlog.Event) (bool, error) { return false, nil }})
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatal(err)
	}
}

func TestFollowOnceReadsToTheEnd(t *testing.T) {
	r := newRig(t, 100)
	r.f.limit = 2
	for i := 0; i < 5; i++ {
		r.d.add("rule.fired", fmt.Sprint("e", i), "", "")
	}
	var got []string
	err := r.f.run(context.Background(), readSpec{once: true, onEvent: func(ev eventlog.Event) (bool, error) {
		got = append(got, ev.Name)
		return false, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, got, []string{"e0", "e1", "e2", "e3", "e4"})
}

func TestFollowClosedChannelsDoNotSpin(t *testing.T) {
	r := newRig(t, 100)
	close(r.bells)
	close(r.notes)
	to := r.clk.NewTimer(time.Hour)
	c := r.follow(readSpec{timeout: to.C()})
	r.settle()
	r.d.add("rule.fired", "a", "", "")
	r.clk.advance(30 * time.Second) // the safety poll still works
	waitFor(t, func() bool { return len(c.names()) == 1 })
	c.cancel()
	<-c.done
	if n, _ := r.d.calls(); n > 3 {
		t.Fatalf("spun: %d calls", n)
	}
}

// --- wait ---

type waitRig struct {
	*rig
	out  bytes.Buffer
	code chan int
	err  chan error
}

func (r *rig) startWait(o waitOpts) *waitRig {
	w := &waitRig{rig: r, code: make(chan int, 1), err: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	r.t.Cleanup(cancel)
	go func() {
		c, err := runWait(ctx, r.f, o, &w.out)
		w.code <- c
		w.err <- err
	}()
	return w
}

func (w *waitRig) result() (int, error) {
	select {
	case c := <-w.code:
		return c, <-w.err
	case <-time.After(5 * time.Second):
		w.t.Fatal("wait did not finish")
	}
	return 0, nil
}

func sel(t *testing.T, s string) []eventlog.Selector {
	t.Helper()
	x, err := eventlog.ParseSelector(s)
	if err != nil {
		t.Fatal(err)
	}
	return []eventlog.Selector{x}
}

func TestWaitMatchesEventAfterNow(t *testing.T) {
	r := newRig(t, 100)
	r.d.add("rule.match", "r", "", "matched") // before the wait: not a match
	w := r.startWait(waitOpts{sels: sel(t, "rule.match:r=unmatched"), timeout: time.Hour})
	r.clk.blockUntil(t, 2)
	r.d.add("rule.match", "r", "matched", "unmatched")
	r.ring()
	c, err := w.result()
	if c != 0 || err != nil {
		t.Fatal(c, err)
	}
	if !strings.Contains(w.out.String(), "matched -> unmatched") {
		t.Fatalf("output %q", w.out.String())
	}
}

func TestWaitSinceCursorCatchesRaceEvent(t *testing.T) {
	r := newRig(t, 100)
	cur := r.d.log.Cursor().String()
	r.d.add("rule.fired", "go", "", "") // between the cursor and the wait
	w := r.startWait(waitOpts{sels: sel(t, "rule.fired"), since: cur, timeout: time.Hour})
	if c, err := w.result(); c != 0 || err != nil {
		t.Fatal(c, err)
	}
}

func TestWaitLevelAlreadySatisfied(t *testing.T) {
	r := newRig(t, 100)
	r.d.levels = []eventlog.Level{{Kind: "rule.match", Name: "r", State: "matched", Since: r.clk.Now()}}
	w := r.startWait(waitOpts{sels: sel(t, "rule.match:r=matched"), level: true, timeout: time.Hour, json: true})
	if c, err := w.result(); c != 0 || err != nil {
		t.Fatal(c, err)
	}
	if !strings.Contains(w.out.String(), `"state":"matched"`) {
		t.Fatalf("output %q", w.out.String())
	}
	if n, _ := r.d.calls(); n != 0 {
		t.Fatalf("read events although the level matched: %d", n)
	}
}

func TestWaitLevelWithoutStateOnlyWaits(t *testing.T) {
	r := newRig(t, 100)
	r.d.levels = []eventlog.Level{{Kind: "rule.match", Name: "r", State: "matched"}}
	w := r.startWait(waitOpts{sels: sel(t, "rule.match:r"), level: true, timeout: time.Hour})
	r.clk.blockUntil(t, 2)
	select {
	case <-w.code:
		t.Fatal("a selector without a state matched a level")
	default:
	}
	r.d.add("rule.match", "r", "matched", "unmatched")
	r.ring()
	if c, err := w.result(); c != 0 || err != nil {
		t.Fatal(c, err)
	}
}

func TestWaitLevelSkipsEventAtOrBelowLevelsCursor(t *testing.T) {
	r := newRig(t, 100)
	// Levels at the first call: not matched; the cursor is 0 then.
	w := r.startWait(waitOpts{sels: sel(t, "rule.match:r=matched"), level: true, timeout: time.Hour})
	r.clk.blockUntil(t, 2)
	// whilst restarts and the rule is already matched in the new run.
	r.d.restart()
	r.d.add("rule.match", "r", "", "matched")
	r.d.levels = []eventlog.Level{{Kind: "rule.match", Name: "r", State: "matched"}}
	r.notes <- true
	if c, err := w.result(); c != 0 || err != nil {
		t.Fatal(c, err)
	}
	// One match: the level; the event is covered by the levels and not shown twice.
	if got := strings.Count(w.out.String(), "\n"); got != 1 {
		t.Fatalf("printed %d lines: %q", got, w.out.String())
	}
	if !strings.Contains(w.out.String(), "since") {
		t.Fatalf("expected the level line: %q", w.out.String())
	}
}

func TestWaitPlainReadsNewRunFromItsFirstEvent(t *testing.T) {
	r := newRig(t, 100)
	w := r.startWait(waitOpts{sels: sel(t, "rule.fired:go"), timeout: time.Hour})
	r.clk.blockUntil(t, 2)
	r.d.restart()
	r.d.add("engine.started", "", "", "")
	r.d.add("rule.fired", "go", "", "") // logged before whilst could be asked
	r.notes <- true
	if c, err := w.result(); c != 0 || err != nil {
		t.Fatal(c, err)
	}
}

func TestWaitTimeout(t *testing.T) {
	r := newRig(t, 100)
	w := r.startWait(waitOpts{sels: sel(t, "rule.fired"), timeout: time.Minute})
	r.clk.blockUntil(t, 2)
	r.clk.advance(time.Minute)
	c, err := w.result()
	if c != 1 || err != nil {
		t.Fatal(c, err)
	}
	if !strings.Contains(r.noticeText(), "timed out") {
		t.Fatalf("no notice: %q", r.noticeText())
	}
}

func TestWaitForeverHasNoTimer(t *testing.T) {
	r := newRig(t, 100)
	r.startWait(waitOpts{sels: sel(t, "rule.fired")})
	r.clk.blockUntil(t, 1) // only the poll timer
}

func TestWaitKeepsWaitingWhileWhilstIsDown(t *testing.T) {
	r := newRig(t, 100)
	w := r.startWait(waitOpts{sels: sel(t, "rule.fired"), timeout: time.Hour})
	r.clk.blockUntil(t, 2)
	r.d.mu.Lock()
	r.d.fail = errors.New("whilst is not running")
	r.d.mu.Unlock()
	r.notes <- false
	waitFor(t, func() bool { return strings.Contains(r.noticeText(), "stopped") })
	r.clk.advance(31 * time.Second)
	r.clk.blockUntil(t, 2)
	r.clk.advance(time.Hour)
	c, err := w.result()
	if c != 1 || err != nil {
		t.Fatal(c, err)
	}
}

func TestWaitAbsurdTimeoutDoesNotFire(t *testing.T) {
	r := newRig(t, 100)
	r.startWait(waitOpts{sels: sel(t, "rule.fired"), timeout: time.Duration(1<<63 - 1)})
	r.clk.blockUntil(t, 2)
	r.clk.advance(100 * 365 * 24 * time.Hour)
	r.clk.blockUntil(t, 2) // the poll fired and was re-armed; the timeout is 292 years off
}

func TestWaitCancelIs130(t *testing.T) {
	r := newRig(t, 100)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		c, _ := runWait(ctx, r.f, waitOpts{sels: sel(t, "rule.fired"), timeout: time.Hour}, &bytes.Buffer{})
		done <- c
	}()
	r.clk.blockUntil(t, 2)
	cancel()
	if c := <-done; c != 130 {
		t.Fatal(c)
	}
}

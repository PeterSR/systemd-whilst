package eventsvc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/systemd-whilst/systemd/eventsvc"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/eventlog"
	"github.com/PeterSR/whilst/plugin"
)

type rig struct {
	t      *testing.T
	addr   string
	daemon *exec.Cmd
	hub    *bus.Hub
	e      *engine.Engine
	svc    *eventsvc.Service
	cancel context.CancelFunc
	done   chan struct{}
}

func privateBus(t *testing.T) string {
	t.Helper()
	addr, _ := privateBusCmd(t)
	return addr
}

func privateBusCmd(t *testing.T) (string, *exec.Cmd) {
	t.Helper()
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is not available")
	}
	sock := filepath.Join(t.TempDir(), "bus")
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1", "--address=unix:path="+sock)
	// A killed or timed-out test binary must not leave the daemon behind.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Skip(err)
	}
	return strings.TrimSpace(addr), cmd
}

const cfgText = "[fact.x]\nstate = true\ninitial = 0\n[fact.y]\nstate = true\ninitial = 0\n"

func newRig(t *testing.T, ring int) *rig { return newRigCfg(t, ring, cfgText) }

func newRigCfg(t *testing.T, ring int, cfgText string) *rig {
	return newRigOut(t, ring, cfgText, nil)
}

// fakeOutput is an output that holds nothing: a temporary rule needs one.
type fakeOutput struct{}

func (fakeOutput) Name() string                  { return "fake" }
func (fakeOutput) Parse(raw any) (any, error)    { return raw, nil }
func (fakeOutput) Reconcile([]plugin.Want) error { return nil }
func (fakeOutput) Status() []plugin.Item         { return nil }
func (fakeOutput) Save() json.RawMessage         { return nil }
func (fakeOutput) Load(json.RawMessage) error    { return nil }
func (fakeOutput) Close()                        {}

func newRigOut(t *testing.T, ring int, cfgText string, outputs []plugin.Output) *rig {
	t.Helper()
	addr, daemon := privateBusCmd(t)
	hub := bus.NewHubAt(addr)
	t.Cleanup(hub.Close)
	conn, err := hub.Conn(bus.Session)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, config.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	comp, err := engine.Compile(cfg, outputs)
	if err != nil {
		t.Fatal(err)
	}
	svc := eventsvc.New(conn, ipc.Path, ipc.Iface, ring)
	e := engine.New(comp, engine.Deps{OnEvent: svc.OnEvent, Outputs: outputs})
	svc.Bind(e)
	ctx, cancel := context.WithCancel(context.Background())
	r := &rig{t: t, addr: addr, daemon: daemon, hub: hub, e: e, svc: svc, cancel: cancel, done: make(chan struct{})}
	go func() { defer close(r.done); _ = e.Run(ctx) }()
	if err := ipc.Serve(hub, e, nil, svc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.stop(); svc.Close() })
	return r
}

func (r *rig) stop() {
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		r.t.Error("Run did not return")
	}
}

func (r *rig) client() *ipc.Client {
	cl, err := ipc.DialAt(r.addr)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(cl.Close)
	return cl
}

// set changes fact name to v on the engine goroutine.
func (r *rig) set(name string, v int64) {
	r.t.Helper()
	if !r.e.Do(func() { r.e.Apply(plugin.Update{Fact: name, Value: v}, time.Now()) }) {
		r.t.Fatal("engine stopped")
	}
}

func valueEvents(evs []eventlog.Event, name string) []string {
	var out []string
	for _, e := range evs {
		if e.Kind == engine.KindFactValue && e.Name == name {
			out = append(out, e.State)
		}
	}
	return out
}

// waitSeq reads doorbells until one names a seq of at least want.
func waitSeq(t *testing.T, ch <-chan ipc.Doorbell, want uint64) ipc.Doorbell {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case d, ok := <-ch:
			if !ok {
				t.Fatal("doorbell channel closed")
			}
			if d.Seq >= want {
				return d
			}
		case <-timeout:
			t.Fatalf("no doorbell for seq %d", want)
		}
	}
}

func TestIntrospection(t *testing.T) {
	r := newRig(t, 0)
	conn := dialRaw(t, r.addr)
	var xml string
	if err := conn.Object(ipc.Name, ipc.Path).Call("org.freedesktop.DBus.Introspectable.Introspect", 0).Store(&xml); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"Events", "Levels", "Logged", "Status"} {
		if !strings.Contains(xml, `"`+m+`"`) {
			t.Errorf("introspection lacks %s", m)
		}
	}
}

// Levels and Events agree: the levels equal the level events replayed from
// the start, and the cursor is where the replay ends.
func TestLevelsAgreeWithEvents(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	for i := int64(1); i <= 5; i++ {
		r.set("x", i)
	}
	lv, err := cl.Levels()
	if err != nil {
		t.Fatal(err)
	}
	if lv.Run != r.svc.Log().Run() || len(lv.Levels) == 0 {
		t.Fatalf("levels: %+v", lv)
	}
	rep, err := cl.Events("", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Events up to the cursor include the value of x as the levels say.
	cur, err := eventlog.ParseCursor(lv.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	var last string
	for _, e := range rep.Events {
		if e.Kind == engine.KindFactValue && e.Name == "x" && e.Seq <= cur.Seq {
			last = e.State
		}
	}
	var got string
	for _, l := range lv.Levels {
		if l.Kind == engine.KindFactValue && l.Name == "x" {
			got = l.State
		}
	}
	if got != "5" || last != "5" {
		t.Errorf("levels say x=%q, events say %q", got, last)
	}
	if rep.Next != lv.Cursor {
		t.Errorf("next %s, cursor %s", rep.Next, lv.Cursor)
	}
	// Nothing after the cursor, as nothing happened since.
	more, err := cl.Events(lv.Cursor, "", 0)
	if err != nil || len(more.Events) != 0 || more.Gap {
		t.Errorf("after the cursor: %+v, %v", more, err)
	}
	// Levels is JSON the CLI can read: a stable shape.
	var raw map[string]json.RawMessage
	b, _ := json.Marshal(lv)
	if err := json.Unmarshal(b, &raw); err != nil || raw["levels"] == nil || raw["cursor"] == nil || raw["run"] == nil {
		t.Errorf("shape: %s", b)
	}
}

// A client that subscribed first and then reads misses nothing, however the
// events and doorbells interleave. Level events come from diffing one
// projection per engine iteration, and several Do calls can be drained in one
// iteration, so an intermediate value may be skipped by design. The test
// therefore checks that the values come in strictly increasing order, that
// the latest value (40) is reached, and that there is no gap.
func TestSubscribeThenReadMissesNothing(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	bells, err := cl.WatchLogged()
	if err != nil {
		t.Fatal(err)
	}
	lv, err := cl.Levels()
	if err != nil {
		t.Fatal(err)
	}
	next := lv.Cursor
	var seen []string
	const n = 40
	go func() {
		for i := int64(1); i <= n; i++ {
			r.set("x", i)
			if i%7 == 0 {
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()
	deadline := time.After(10 * time.Second)
	last := func() string {
		if len(seen) == 0 {
			return ""
		}
		return seen[len(seen)-1]
	}
	for last() != fmt.Sprint(n) {
		select {
		case <-bells:
		case <-deadline:
			t.Fatalf("saw %v", seen)
		case <-time.After(300 * time.Millisecond): // the safety net
		}
		rep, err := cl.Events(next, `[{"kind":"fact.value","name":"x"}]`, 0)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Gap {
			t.Fatal("unexpected gap")
		}
		seen = append(seen, valueEvents(rep.Events, "x")...)
		next = rep.Next
	}
	prev := 0
	for _, s := range seen {
		v, err := strconv.Atoi(s)
		if err != nil || v <= prev || v > n {
			t.Fatalf("values are not strictly increasing: %v", seen)
		}
		prev = v
	}
}

// A burst collapses into few doorbells; Events still returns every event.
// The burst is one projection: many facts change in one Do with Apply only,
// and the engine reports one event each in a row on its goroutine.
func TestBurstCollapses(t *testing.T) {
	const n = 200
	var cfg strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&cfg, "[fact.f%03d]\nstate = true\ninitial = 0\n", i)
	}
	r := newRigCfg(t, 0, cfg.String())
	cl := r.client()
	bells, err := cl.WatchLogged()
	if err != nil {
		t.Fatal(err)
	}
	lv, _ := cl.Levels()
	if !r.e.Do(func() {
		for i := 0; i < n; i++ {
			r.e.Apply(plugin.Update{Fact: fmt.Sprintf("f%03d", i), Value: int64(1)}, time.Now())
		}
	}) {
		t.Fatal("stopped")
	}
	// The engine projects after the Do, on its own goroutine: wait for the
	// last of the events.
	deadline := time.Now().Add(5 * time.Second)
	for r.svc.Log().Cursor().Seq < uint64(n) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cur := r.svc.Log().Cursor()
	rings := 0
	last := uint64(0)
	timeout := time.After(5 * time.Second)
	for last < cur.Seq {
		select {
		case d := <-bells:
			rings++
			last = d.Seq
		case <-timeout:
			t.Fatalf("doorbells reached seq %d, want %d", last, cur.Seq)
		}
	}
	rep, err := cl.Events(lv.Cursor, `[{"kind":"fact.value"}]`, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range rep.Events {
		if e.Kind == engine.KindFactValue && e.State == "1" {
			seen[e.Name] = true
		}
	}
	if len(seen) != n {
		t.Errorf("got %d events, want %d", len(seen), n)
	}
	// The sender rings once per few dozen events at most (slowed by -race);
	// a doorbell per event would be 200.
	for {
		select {
		case <-bells:
			rings++
			continue
		case <-time.After(200 * time.Millisecond):
		}
		break
	}
	if rings > 25 {
		t.Errorf("%d doorbells for a burst of %d events", rings, n)
	}
}

func TestFilterLimitMore(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	for i := int64(1); i <= 6; i++ {
		r.set("x", i)
		r.set("y", i*10)
	}
	xs := `[{"kind":"fact.value","name":"x"}]`
	rep, err := cl.Events("", xs, 4)
	if err != nil {
		t.Fatal(err)
	}
	if got := valueEvents(rep.Events, "x"); len(rep.Events) != 4 || len(got) != 4 || !rep.More {
		t.Fatalf("page 1: %+v", rep)
	}
	for _, e := range rep.Events {
		if e.Name != "x" {
			t.Errorf("filter leaked %s", e.Name)
		}
	}
	rep2, err := cl.Events(rep.Next, xs, 4)
	if err != nil {
		t.Fatal(err)
	}
	all := append(valueEvents(rep.Events, "x"), valueEvents(rep2.Events, "x")...)
	if rep2.More || !reflect.DeepEqual(all, []string{"1", "2", "3", "4", "5", "6"}) {
		t.Fatalf("pages: %v more=%v", all, rep2.More)
	}
	// A filter that matches nothing still advances next.
	none, err := cl.Events("", `[{"kind":"nope.*"}]`, 0)
	if err != nil || len(none.Events) != 0 || none.Next != r.svc.Log().Cursor().String() {
		t.Errorf("none: %+v %v", none, err)
	}
	// Selectors are ORed; state narrows.
	both, err := cl.Events("", `[{"kind":"fact.value","name":"x","state":"6"},{"kind":"fact.value","name":"y","state":"60"}]`, 0)
	if err != nil || len(both.Events) != 2 {
		t.Errorf("or: %+v %v", both, err)
	}
}

func TestGapAfterRingOverflow(t *testing.T) {
	r := newRig(t, 8)
	cl := r.client()
	first, err := cl.Events("", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 30; i++ {
		r.set("x", i)
	}
	rep, err := cl.Events(first.Next, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Gap || len(rep.Events) != 8 {
		t.Fatalf("gap=%v events=%d", rep.Gap, len(rep.Events))
	}
	if got := valueEvents(rep.Events, "x"); got[len(got)-1] != "30" {
		t.Errorf("newest %v", got)
	}
	// Following from next has no gap, and Levels recovers the state.
	again, err := cl.Events(rep.Next, "", 0)
	if err != nil || again.Gap || len(again.Events) != 0 {
		t.Errorf("again: %+v %v", again, err)
	}
	// Another run is a gap that still carries events.
	other, err := cl.Events("0123456789abcdef:3", "", 0)
	if err != nil || !other.Gap || len(other.Events) != 8 {
		t.Errorf("other run: gap=%v n=%d %v", other.Gap, len(other.Events), err)
	}
}

func TestBadRequests(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	newest := r.svc.Log().Cursor()
	for _, c := range []struct{ since, filter, want string }{
		{"nonsense", "", "RUN:SEQ"},
		{"abc:xyz", "", "not a number"},
		{fmt.Sprintf("%s:%d", newest.Run, newest.Seq+5), "", "past the newest"},
		{"@abc", "", "since"},
		{"", "{", ""},
		{"", `[{"bogus":"x"}]`, ""},
		{"", `[{"kind":"a"` + strings.Repeat(`,{"kind":"a"}`, 100) + `]`, ""},
		{"", "[" + strings.Repeat(" ", 1<<20) + "]", "too long"},
	} {
		_, err := cl.Events(c.since, c.filter, 0)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Events(%q, %.30q): %v, want %q", c.since, c.filter, err, c.want)
		}
	}
}

// Many callers at once, with events arriving: run with -race.
func TestConcurrentCallers(t *testing.T) {
	r := newRig(t, 50)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(1); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			r.set("x", i)
		}
	}()
	var cw sync.WaitGroup
	for g := 0; g < 8; g++ {
		cw.Add(1)
		cl := r.client()
		go func() {
			defer cw.Done()
			next := ""
			for i := 0; i < 40; i++ {
				rep, err := cl.Events(next, "", 7)
				if err != nil {
					t.Error(err)
					return
				}
				next = rep.Next
				if _, err := cl.Levels(); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	cw.Wait()
	close(stop)
	wg.Wait()
}

// A client that subscribes and never reads does not hold up the daemon or
// other clients.
func TestUnreadSignals(t *testing.T) {
	r := newRig(t, 0)
	lazy := r.client()
	if _, err := lazy.WatchLogged(); err != nil {
		t.Fatal(err)
	}
	cl := r.client()
	bells, _ := cl.WatchLogged()
	for i := int64(1); i <= 300; i++ {
		r.set("x", i)
	}
	waitSeq(t, bells, r.svc.Log().Cursor().Seq)
	if _, err := lazy.Levels(); err != nil {
		t.Fatal(err)
	}
}

// Calls during and after shutdown answer at once. Levels needs the engine
// and says "stopping"; Events reads the log and keeps answering.
func TestCallsWhileStopping(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	r.stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := cl.Levels(); !errors.Is(err, ipc.ErrStopping) || !strings.Contains(err.Error(), "whilst is stopping") {
			t.Errorf("Levels: %v", err)
		}
		r.svc.Close()
		if _, err := cl.Levels(); !errors.Is(err, ipc.ErrStopping) {
			t.Errorf("Levels after Close: %v", err)
		}
		rep, err := cl.Events("", `[{"kind":"engine.stopping"}]`, 0)
		if err != nil || len(rep.Events) != 1 {
			t.Errorf("Events after Close: %+v, %v", rep, err)
		}
		// The other methods say the same, and a bad request is still an
		// ordinary error.
		if _, err := cl.Release(""); !errors.Is(err, ipc.ErrStopping) {
			t.Errorf("Release: %v", err)
		}
		if _, err := cl.Events("nonsense", "", 0); err == nil || errors.Is(err, ipc.ErrStopping) {
			t.Errorf("bad since: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a call hung while stopping")
	}
}

// The doorbell for the last events (the final projection and engine.stopping)
// is sent even though Run returned and Close came right after, and Events
// can read them.
func TestFinalDoorbell(t *testing.T) {
	for i := 0; i < 5; i++ {
		r := newRig(t, 0)
		cl := r.client()
		bells, err := cl.WatchLogged()
		if err != nil {
			t.Fatal(err)
		}
		lv, err := cl.Levels()
		if err != nil {
			t.Fatal(err)
		}
		for v := int64(1); v <= 20; v++ {
			r.set("x", v)
		}
		r.stop()
		r.svc.Close()
		want := r.svc.Log().Cursor()
		d := waitSeq(t, bells, want.Seq)
		if d.Run != want.Run {
			t.Fatalf("run %s, want %s", d.Run, want.Run)
		}
		rep, err := cl.Events(lv.Cursor, `[{"kind":"engine.stopping"}]`, 0)
		if err != nil || len(rep.Events) != 1 || rep.Events[0].Seq > d.Seq {
			t.Fatalf("stopping: %+v, %v (doorbell %d)", rep, err, d.Seq)
		}
	}
}

// Directly: the final doorbell is sent when Close comes right after the last
// event. A marker signal from the same connection fences the check: signals
// from one connection arrive in order, so the doorbell must precede it.
func TestFinalDoorbellDirect(t *testing.T) {
	addr := privateBus(t)
	pub := dialRaw(t, addr)
	sub := dialRaw(t, addr)
	if err := sub.AddMatchSignal(dbus.WithMatchInterface(ipc.Iface)); err != nil {
		t.Fatal(err)
	}
	in := make(chan *dbus.Signal, 1000)
	sub.Signal(in)
	miss := 0
	for i := 0; i < 200; i++ {
		s := eventsvc.New(pub, ipc.Path, ipc.Iface, 0)
		s.OnEvent(engine.Event{Kind: "engine.stopping"})
		s.Close()
		want := s.Log().Cursor().Run
		if err := pub.Emit(ipc.Path, ipc.Iface+".Marker", want); err != nil {
			t.Fatal(err)
		}
		got := false
		timeout := time.After(5 * time.Second)
	wait:
		for {
			select {
			case sig := <-in:
				if sig.Name == ipc.Iface+".Logged" && len(sig.Body) > 0 && sig.Body[0] == want {
					got = true
				}
				if sig.Name == ipc.Iface+".Marker" {
					break wait
				}
			case <-timeout:
				t.Fatal("no marker")
			}
		}
		if !got {
			miss++
		}
	}
	if miss > 0 {
		t.Errorf("%d of 200 lost the final doorbell", miss)
	}
}

// Close does not hang when the bus does not take the doorbell: it gives up
// after a while.
func TestCloseBoundedOnWedgedBus(t *testing.T) {
	defer eventsvc.SetCloseWait(200 * time.Millisecond)()
	r := newRig(t, 0)
	if err := r.daemon.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = r.daemon.Process.Signal(syscall.SIGCONT) })
	// Ring until the sender is stuck writing to the stopped daemon.
	for i := 0; i < 200000; i++ {
		r.svc.OnEvent(engine.Event{Kind: engine.KindFactValue, Name: "x", State: strings.Repeat("v", 300)})
		if i%1000 == 999 {
			time.Sleep(time.Millisecond)
		}
	}
	done := make(chan struct{})
	go func() { r.svc.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung on a wedged bus")
	}
}

// Removal events carry the removed flag; the engine reloads keep the log.
func TestReloadKeepsLog(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	run := r.svc.Log().Run()
	before, _ := cl.Events("", "", 0)
	comp, err := engine.Compile(config.Empty("(test)"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.e.Do(func() { r.e.Reload(comp) }) {
		t.Fatal("stopped")
	}
	after, err := cl.Events(before.Next, `[{"kind":"fact.value"},{"kind":"engine.reloaded"}]`, 0)
	if err != nil || after.Run != run || after.Gap {
		t.Fatalf("%+v %v", after, err)
	}
	var removed, reloaded bool
	for _, e := range after.Events {
		if e.State == engine.StateRemoved && e.Detail["removed"] == true {
			removed = true
		}
		if e.Kind == engine.KindEngineReloaded {
			reloaded = true
		}
	}
	if !removed || !reloaded {
		t.Errorf("removed=%v reloaded=%v: %+v", removed, reloaded, after.Events)
	}
}

func dialRaw(t *testing.T, addr string) *dbus.Conn {
	t.Helper()
	c, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// levelKey identifies a track.
type levelKey struct{ kind, name, id string }

// rebuild is the rebuild rule: start from the baseline levels, apply each
// level event up to the cursor (a removal is Detail removed=true).
func rebuild(t *testing.T, cl *ipc.Client, base eventsvc.LevelsReply, upTo string) map[levelKey]eventlog.Level {
	t.Helper()
	cur, err := eventlog.ParseCursor(upTo)
	if err != nil {
		t.Fatal(err)
	}
	from, err := eventlog.ParseCursor(base.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Run != from.Run {
		t.Fatalf("runs differ: %s, %s", cur.Run, from.Run)
	}
	out := map[levelKey]eventlog.Level{}
	for _, l := range base.Levels {
		out[levelKey{l.Kind, l.Name, l.ID}] = l
	}
	var sels []string
	for _, k := range eventlog.LevelKinds {
		sels = append(sels, fmt.Sprintf(`{"kind":%q}`, k))
	}
	next := base.Cursor
	for {
		rep, err := cl.Events(next, "["+strings.Join(sels, ",")+"]", 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range rep.Events {
			if e.Seq > cur.Seq {
				return out
			}
			k := levelKey{e.Kind, e.Name, e.ID}
			if e.Detail["removed"] == true {
				delete(out, k)
				continue
			}
			out[k] = eventlog.Level{Kind: e.Kind, Name: e.Name, ID: e.ID, State: e.State, Detail: e.Detail}
		}
		next = rep.Next
		if !rep.More {
			return out
		}
	}
}

// sameLevels compares levels with the rebuilt ones, ignoring Since (a
// change of Detail alone keeps it, so events cannot rebuild it).
func sameLevels(t *testing.T, what string, got []eventlog.Level, want map[levelKey]eventlog.Level) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d levels, rebuilt %d", what, len(got), len(want))
	}
	for _, l := range got {
		w, ok := want[levelKey{l.Kind, l.Name, l.ID}]
		if !ok {
			t.Errorf("%s: level %s %s %s missing from the rebuild", what, l.Kind, l.Name, l.ID)
			continue
		}
		if l.State != w.State || !reflect.DeepEqual(l.Detail, w.Detail) {
			t.Errorf("%s: %s %s differs:\nlevel   %q %v\nrebuilt %q %v", what, l.Kind, l.Name, l.State, l.Detail, w.State, w.Detail)
		}
	}
}

// Levels are capped as events are, so the levels equal what the events
// rebuild: a long fact value and a machine with many failing transitions.
func TestLevelsCappedLikeEvents(t *testing.T) {
	var cfg strings.Builder
	cfg.WriteString("[fact.s]\nstate = true\ninitial = \"\"\n[fact.code]\nstate = true\ninitial = \"abc\"\n[fact.m]\nstate_machine = [\"a\"")
	const n = 20
	for i := 0; i < n; i++ {
		fmt.Fprintf(&cfg, ", \"t%02d\"", i)
	}
	cfg.WriteString("]\ntransitions = [\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&cfg, "  { from = \"a\", to = \"t%02d\", when = \"int(code) > %d\" },\n", i, i)
	}
	cfg.WriteString("]\n")
	r := newRigCfg(t, 0, cfg.String())
	cl := r.client()
	base, err := cl.Levels()
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("é", 300) // 600 bytes
	if !r.e.Do(func() {
		r.e.Apply(plugin.Update{Fact: "s", Value: long}, time.Now())
		r.e.Apply(plugin.Update{Fact: "code", Value: long}, time.Now())
	}) {
		t.Fatal("stopped")
	}
	var lv eventsvc.LevelsReply
	deadline := time.Now().Add(5 * time.Second)
	for {
		if lv, err = cl.Levels(); err != nil {
			t.Fatal(err)
		}
		var haveS, haveErr bool
		for _, l := range lv.Levels {
			haveS = haveS || (l.Kind == engine.KindFactValue && l.Name == "s" && l.State != "")
			haveErr = haveErr || (l.Kind == "machine.health" && l.State == "error")
		}
		if haveS && haveErr {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("levels did not change: %+v", lv.Levels)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, l := range lv.Levels {
		if len(l.State) > eventlog.MaxString {
			t.Errorf("%s %s: state is %d bytes", l.Kind, l.Name, len(l.State))
		}
		if s, ok := l.Detail["error"].(string); ok && len(s) > eventlog.MaxString {
			t.Errorf("%s %s: error is %d bytes", l.Kind, l.Name, len(s))
		}
		if tr, ok := l.Detail["transitions"].([]any); ok && len(tr) > eventlog.MaxEntries {
			t.Errorf("%s %s: %d transitions", l.Kind, l.Name, len(tr))
		}
	}
	sameLevels(t, "capped", lv.Levels, rebuild(t, cl, base, lv.Cursor))
}

// Levels agree with the events while a batch is open and after it ends, with
// edges (a temporary rule, a reload) reported in between: the cursor may be
// ahead of the levels by edges, never by a level event.
func TestLevelsAgreeAcrossBatch(t *testing.T) {
	r := newRigOut(t, 0, cfgText, []plugin.Output{fakeOutput{}})
	cl := r.client()
	base, err := cl.Levels()
	if err != nil {
		t.Fatal(err)
	}
	end := r.e.Batch()
	ended := false
	defer func() {
		if !ended {
			end()
		}
	}()
	r.set("x", 7)
	r.set("y", 8)
	if !r.e.Do(func() {
		if _, _, _, err := r.e.EnsureNow(engine.TempSpec{While: "x > 0", Outputs: map[string]any{"fake": "on"}}, ""); err != nil {
			t.Error(err)
		}
		comp, err := engine.Compile(config.Empty("(test)"), []plugin.Output{fakeOutput{}})
		if err != nil {
			t.Error(err)
			return
		}
		r.e.Reload(comp)
	}) {
		t.Fatal("stopped")
	}
	during, err := cl.Levels()
	if err != nil {
		t.Fatal(err)
	}
	sameLevels(t, "batch open", during.Levels, rebuild(t, cl, base, during.Cursor))

	end()
	ended = true
	// After the batch the engine projects: wait for the levels to move.
	deadline := time.Now().Add(5 * time.Second)
	var after eventsvc.LevelsReply
	for {
		if after, err = cl.Levels(); err != nil {
			t.Fatal(err)
		}
		if after.Cursor != during.Cursor || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if after.Cursor == during.Cursor {
		t.Fatal("the batch end changed nothing")
	}
	sameLevels(t, "batch ended", after.Levels, rebuild(t, cl, base, after.Cursor))
}

// Another process cannot ring the doorbell, and the watch follows whilst to
// a new owner of the name. Cancel ends the watch.
func TestWatchLoggedSenderAndCancel(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	bells, cancel, err := cl.WatchLoggedCancel()
	if err != nil {
		t.Fatal(err)
	}
	// The match rule's sender= makes dbus-daemon drop the rogue signal before
	// it reaches the client. A broad second match lets it through, so the
	// sender check in doorbellFrom is what is tested.
	if err := cl.Conn().AddMatchSignal(dbus.WithMatchInterface(ipc.Iface)); err != nil {
		t.Fatal(err)
	}
	rogueSeen := make(chan *dbus.Signal, 16)
	cl.Conn().Signal(rogueSeen)
	rogue := dialRaw(t, r.addr)
	if err := rogue.Emit(ipc.Path, ipc.Iface+".Logged", "rogue", uint64(999999)); err != nil {
		t.Fatal(err)
	}
	r.set("x", 1)
	d := waitSeq(t, bells, r.svc.Log().Cursor().Seq)
	// The rogue signal did reach the client (it came before whilst's own).
	sawRogue := false
drain:
	for {
		select {
		case sig := <-rogueSeen:
			if len(sig.Body) == 2 && sig.Body[0] == "rogue" {
				sawRogue = true
			}
		default:
			break drain
		}
	}
	if !sawRogue {
		t.Fatal("the rogue signal never reached the client, so the test checks nothing")
	}
	if d.Seq >= 999999 || d.Run == "rogue" {
		t.Fatalf("a rogue doorbell got through: %+v", d)
	}
	// whilst restarts: another connection takes over the name.
	conn, err := r.hub.Conn(bus.Session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ReleaseName(ipc.Name); err != nil {
		t.Fatal(err)
	}
	next := dialRaw(t, r.addr)
	if reply, err := next.RequestName(ipc.Name, 0); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("request name: %v, %v", reply, err)
	}
	var got ipc.Doorbell
	timeout := time.After(5 * time.Second)
	for got.Seq != 77 {
		// The new owner's doorbell; the rogue stays out.
		_ = next.Emit(ipc.Path, ipc.Iface+".Logged", "new", uint64(77))
		select {
		case got = <-bells:
		case <-time.After(50 * time.Millisecond):
		case <-timeout:
			t.Fatal("no doorbell from the new owner")
		}
	}
	cancel()
	cancel()
	select {
	case _, ok := <-bells:
		for ok {
			_, ok = <-bells
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the channel stayed open after cancel")
	}
}

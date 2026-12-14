package eventsvc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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
	e      *engine.Engine
	svc    *eventsvc.Service
	cancel context.CancelFunc
	done   chan struct{}
}

func privateBus(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is not available")
	}
	sock := filepath.Join(t.TempDir(), "bus")
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1", "--address=unix:path="+sock)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Skip(err)
	}
	return strings.TrimSpace(addr)
}

const cfgText = "[fact.x]\nstate = true\ninitial = 0\n[fact.y]\nstate = true\ninitial = 0\n"

func newRig(t *testing.T, ring int) *rig {
	t.Helper()
	addr := privateBus(t)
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
	comp, err := engine.Compile(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := eventsvc.New(conn, ipc.Path, ipc.Iface, ring)
	e := engine.New(comp, engine.Deps{OnEvent: svc.OnEvent})
	svc.Bind(e)
	ctx, cancel := context.WithCancel(context.Background())
	r := &rig{t: t, addr: addr, e: e, svc: svc, cancel: cancel, done: make(chan struct{})}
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
	cl := r.client()
	_ = cl
	conn, _ := dialRaw(t, r.addr)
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
// events and doorbells interleave.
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
	for len(seen) < n {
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
	for i, s := range seen {
		if s != fmt.Sprint(i+1) {
			t.Fatalf("event %d is %q: %v", i, s, seen)
		}
	}
}

// A burst collapses into few doorbells; Events still returns every event.
func TestBurstCollapses(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	bells, err := cl.WatchLogged()
	if err != nil {
		t.Fatal(err)
	}
	lv, _ := cl.Levels()
	const n = 300
	if !r.e.Do(func() {
		for i := int64(1); i <= n; i++ {
			r.e.Apply(plugin.Update{Fact: "x", Value: i}, time.Now())
			r.e.Evaluate(time.Now())
			r.e.Project(time.Now())
		}
	}) {
		t.Fatal("stopped")
	}
	cur := r.svc.Log().Cursor()
	waitSeq(t, bells, cur.Seq)
	rep, err := cl.Events(lv.Cursor, `[{"kind":"fact.value","name":"x"}]`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(valueEvents(rep.Events, "x")); got != n {
		t.Errorf("got %d events, want %d", got, n)
	}
	// The whole burst ran on the engine goroutine without yielding, so the
	// sender can have rung only a handful of times.
	extra := 0
	for {
		select {
		case <-bells:
			extra++
			continue
		case <-time.After(200 * time.Millisecond):
		}
		break
	}
	if extra > 10 {
		t.Errorf("%d doorbells after a burst of %d events", extra, n)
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
		// x starts at 0 with a baseline event? Only changes are events.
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

// Calls during and after shutdown answer at once.
func TestCallsWhileStopping(t *testing.T) {
	r := newRig(t, 0)
	cl := r.client()
	r.stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := cl.Levels(); err == nil || !strings.Contains(err.Error(), "whilst is stopping") {
			t.Errorf("Levels: %v", err)
		}
		r.svc.Close()
		if _, err := cl.Events("", "", 0); err == nil || !strings.Contains(err.Error(), "whilst is stopping") {
			t.Errorf("Events: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a call hung while stopping")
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

func dialRaw(t *testing.T, addr string) (*dbus.Conn, error) {
	t.Helper()
	c, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, nil
}

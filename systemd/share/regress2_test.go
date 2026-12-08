package share

import (
	"context"
	"github.com/godbus/dbus/v5"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
	wshare "github.com/PeterSR/whilst/share"
)

func countingImporter(t *testing.T, ihub *bus.Hub, toml string) (*engine.Engine, *countRunner) {
	reg := config.NewRegistry()
	reg.AddActionKind(config.ActionKind{Name: "count", Parse: func(v any, _ map[string]any) (any, error) { return v, nil }})
	comp := compileTOML(t, reg, toml)
	im := NewImporter(ihub, map[string]Address{"node": testAddr})
	runner := &countRunner{}
	e := engine.New(comp, engine.Deps{NewSource: im.New, Actions: runner})
	ihub.SetBatch(e.Batch)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return e, runner
}

const countOnA = `
settle = "100ms"
[fact.a]
import = "node"
event = true
type = "bool"
[[rule]]
name = "count"
on = "a"
enter = [{ count = true }]
`

// A1: the exporter restarts with the same value; the importer's on rule
// should not fire (nothing happened at the exporter).
func TestRegressRestartIsNotAnOccurrence(t *testing.T) {
	addr := startBus(t)
	ehub := bus.NewHubAt(addr)
	exp := startNode(t, ehub, exporterConfig, nil)
	exp.claim(t)
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	exp.feed.send(t, plugin.Update{Fact: "a", Value: true, Changed: ts})
	time.Sleep(1500 * time.Millisecond) // exporter settles
	_, runner := countingImporter(t, newHub(t, addr), countOnA)
	time.Sleep(800 * time.Millisecond)
	before := runner.n.Load()
	ehub.Close() // exporter goes away
	time.Sleep(300 * time.Millisecond)
	exp2 := startNode(t, newHub(t, addr), exporterConfig, nil)
	exp2.claim(t)
	time.Sleep(300 * time.Millisecond) // importer reads Exports() before exporter settles
	exp2.feed.send(t, plugin.Update{Fact: "a", Value: true, Changed: ts})
	time.Sleep(2 * time.Second)
	if after := runner.n.Load(); after != before {
		t.Fatalf("on rule ran %d times before the restart and %d after (same value, same change time)", before, after)
	}
}

// A2: a guess confirmed (same value, provisional -> not) is not a change.
func TestRegressConfirmationIsNotAnOccurrence(t *testing.T) {
	addr := startBus(t)
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	guess := func(p bool) string {
		b, _ := wshare.Encode(wshare.Exported{Name: "a", Has: true, Value: true, Changed: ts, Provisional: p, Type: "bool"})
		return string(b)
	}
	f := newFake(t, addr, testName, map[string]string{"a": guess(true)})
	_, runner := countingImporter(t, newHub(t, addr), countOnA)
	time.Sleep(800 * time.Millisecond)
	before := runner.n.Load()
	f.set("a", guess(false))
	f.changed(t, map[string]string{"a": guess(false)})
	time.Sleep(500 * time.Millisecond)
	if after := runner.n.Load(); after != before {
		t.Fatalf("confirming a guess ran the on rule: %d -> %d", before, after)
	}
}

// A4: goroutines do not grow over many reloads and link expiry.
func TestRegressGoroutinesDoNotGrow(t *testing.T) {
	addr := startBus(t)
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", true, time.Time{})})
	ihub := newHub(t, addr)
	reg := config.NewRegistry()
	comp := compileTOML(t, reg, "settle = \"100ms\"\n[fact.a]\nimport = \"node\"\ntype = \"bool\"\n[fact.b]\nimport = { from = \"node\", fact = \"a\" }\n")
	im := NewImporter(ihub, map[string]Address{"node": testAddr})
	im.grace = 200 * time.Millisecond
	e := engine.New(comp, engine.Deps{NewSource: im.New})
	ihub.SetBatch(e.Batch)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	time.Sleep(500 * time.Millisecond)
	base := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		e.Do(func() { e.Reload(comp) })
		if i%10 == 0 {
			time.Sleep(400 * time.Millisecond) // let the link expire sometimes
		}
	}
	time.Sleep(1 * time.Second)
	got := runtime.NumGoroutine()
	t.Logf("goroutines %d -> %d", base, got)
	cancel()
	<-done
	time.Sleep(1 * time.Second)
	im.mu.Lock()
	t.Logf("links after engine stop: %d", len(im.links))
	im.mu.Unlock()
	t.Logf("goroutines after stop+grace: %d", runtime.NumGoroutine())
	if got > base+3 {
		t.Fatalf("goroutines grew %d -> %d", base, got)
	}
}

func eventEntry(t *testing.T, has bool, v any, ts time.Time, provisional bool) string {
	t.Helper()
	b, err := wshare.Encode(wshare.Exported{Name: "a", Has: has, Value: v, Changed: ts, Provisional: provisional, Type: "int"})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Only a change from a known value to a different one is an occurrence of
// an event import of a plain export.
func TestRegressOnlyRealChangesCount(t *testing.T) {
	addr := startBus(t)
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := newFake(t, addr, testName, map[string]string{})
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	ch, _ := startWith(t, im, "node", "a", true)
	if u := next(t, ch); u.Gone == "" {
		t.Fatalf("got %+v", u)
	}
	change := func(raw string) plugin.Update {
		f.changed(t, map[string]string{"a": raw})
		return next(t, ch)
	}
	// Absent to a value: a snapshot.
	if u := change(eventEntry(t, true, int64(1), ts, false)); !u.Snapshot {
		t.Fatalf("absent to value counted: %+v", u)
	}
	// Only the change time, or only the guess mark, changed.
	if u := change(eventEntry(t, true, int64(1), ts.Add(time.Hour), false)); !u.Snapshot {
		t.Fatalf("a new change time counted: %+v", u)
	}
	if u := change(eventEntry(t, true, int64(1), ts.Add(time.Hour), true)); !u.Snapshot {
		t.Fatalf("a guess mark counted: %+v", u)
	}
	// The guess is confirmed, and then a real change counts.
	if u := change(eventEntry(t, true, int64(1), ts.Add(time.Hour), false)); !u.Snapshot {
		t.Fatalf("a confirmed guess counted: %+v", u)
	}
	if u := change(eventEntry(t, true, int64(2), ts, false)); u.Snapshot || u.Value != int64(2) {
		t.Fatalf("a real change did not count: %+v", u)
	}
	// Through no value and back: a snapshot.
	if u := change(eventEntry(t, false, nil, ts, false)); u.Gone == "" {
		t.Fatalf("got %+v", u)
	}
	if u := change(eventEntry(t, true, int64(3), ts, false)); !u.Snapshot {
		t.Fatalf("no value to value counted: %+v", u)
	}
	// Removed and back: a snapshot.
	if u := change(""); u.Gone == "" {
		t.Fatalf("got %+v", u)
	}
	if u := change(eventEntry(t, true, int64(4), ts, false)); !u.Snapshot {
		t.Fatalf("removed to value counted: %+v", u)
	}
}

// An event export that has not occurred is not an error.
func TestRegressEventNotOccurredYet(t *testing.T) {
	addr := startBus(t)
	b, _ := wshare.Encode(wshare.Exported{Name: "ev", Type: "int", Event: true})
	newFake(t, addr, testName, map[string]string{"ev": string(b), "plain": eventEntry(t, false, nil, time.Time{}, false)})
	hub := newHub(t, addr)
	im := NewImporter(hub, map[string]Address{"node": testAddr})
	ch, _ := startWith(t, im, "node", "ev", true)
	if u := next(t, ch); u.Gone != "ev has not occurred yet" {
		t.Fatalf("got %+v", u)
	}
	plain, _ := startWith(t, im, "node", "plain", false)
	if u := next(t, plain); u.Gone != "node has no value for plain" {
		t.Fatalf("got %+v", u)
	}
}

// Exports() answers with the restored value before anything has settled.
func TestRegressExportsAnswerRestoredValues(t *testing.T) {
	addr := startBus(t)
	state := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(state, []byte(`{"version":1,"boot_id":"boot","facts":{"s":{"value":"on"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	exp := startNodeWithState(t, newHub(t, addr), "export = [\"s\"]\n[fact.s]\nstate = true\ntype = \"string\"\ninitial = \"off\"\n", nil, state)
	exp.claim(t)
	e, err := wshare.Decode([]byte(exp.x.Snapshot()["s"]))
	if err != nil || !e.Has || e.Value != "on" {
		t.Fatalf("got %+v %v", e, err)
	}
}

// Reset runs on the engine goroutine and must not wait for a bus write.
func TestRegressResetDoesNotWaitForTheBus(t *testing.T) {
	addr := startBus(t)
	hub := newHub(t, addr)
	conn, _ := hub.Conn(bus.Session)
	x := NewExporter(conn, testPath, testIface)
	defer x.Close()
	x.Reset([]engine.Exported{{Name: "a", Type: "int"}})
	x.emu.Lock() // as if a write were stuck
	done := make(chan struct{})
	go func() {
		x.Reset([]engine.Exported{{Name: "b", Type: "int"}})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Reset waited for a send")
	}
	x.emu.Unlock()
}

// The count of waiting occurrences goes back to zero.
func TestRegressOccurrenceCountIsKept(t *testing.T) {
	addr := startBus(t)
	hub := newHub(t, addr)
	conn, _ := hub.Conn(bus.Session)
	x := NewExporter(conn, testPath, testIface)
	defer x.Close()
	for i := 0; i < 200; i++ {
		x.OnOccurrence(engine.Exported{Name: "ev", Has: true, Value: int64(i), Event: true})
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		x.qmu.Lock()
		n, q := x.nocc, len(x.queue)
		x.qmu.Unlock()
		if n == 0 && q == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nocc %d, queue %d", n, q)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// "", "session" and "user" are the session bus; an unknown bus is reported
// once, not retried.
func TestRegressBusNames(t *testing.T) {
	addr := startBus(t)
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(1), time.Time{})})
	user, sess := testAddr, testAddr
	user.Bus, sess.Bus = "user", "session"
	bad := testAddr
	bad.Bus = "bogus"
	im := NewImporter(newHub(t, addr), map[string]Address{"u": user, "s": sess, "d": testAddr, "bad": bad})
	for _, from := range []string{"u", "s", "d"} {
		ch, _ := startWith(t, im, from, "a", false)
		if u := next(t, ch); u.Value != int64(1) {
			t.Fatalf("%s: %+v", from, u)
		}
	}
	im.mu.Lock()
	n := len(im.links)
	im.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d links", n)
	}
	ch, _ := startWith(t, im, "bad", "a", false)
	if u := next(t, ch); !strings.Contains(u.Gone, "unknown bus") {
		t.Fatalf("got %+v", u)
	}
	none(t, ch)
}

// With several names for one exporter, messages use the first in order.
func TestRegressFromNameIsDeterministic(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{})
	f.mu.Lock()
	f.failure = dbus.NewError("org.example.Error", []any{"busy"})
	f.gate = make(chan struct{})
	gate := f.gate
	f.mu.Unlock()
	im := NewImporter(newHub(t, addr), map[string]Address{"zeta": testAddr, "alpha": testAddr})
	for i := 0; i < 1; i++ {
		ch, _ := startWith(t, im, "zeta", "a", false)
		startWith(t, im, "alpha", "a", false)
		time.Sleep(200 * time.Millisecond) // both sources are registered
		close(gate)
		for {
			u := next(t, ch)
			if u.Gone == "" {
				continue
			}
			if !strings.Contains(u.Gone, "what alpha exports") {
				t.Fatalf("got %q", u.Gone)
			}
			break
		}
	}
}

// Owner loss is reported to every source inside one batch.
func TestRegressOwnerLossIsBatched(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{
		"a": entryJSON(t, "a", int64(1), time.Time{}),
		"b": entryJSON(t, "b", int64(1), time.Time{}),
	})
	hub := newHub(t, addr)
	var open, outside, gone atomic.Int32
	hub.SetBatch(func() func() {
		open.Add(1)
		return func() { open.Add(-1) }
	})
	im := NewImporter(hub, map[string]Address{"node": testAddr})
	got := make(chan plugin.Update, 100)
	for _, name := range []string{"a", "b"} {
		src, _ := im.New(&config.Fact{Name: name, Kind: config.SrcImport, Spec: config.ImportSpec{From: "node", Fact: name}})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		if err := src.Start(ctx, func(u plugin.Update) {
			if u.Gone != "" {
				gone.Add(1)
				if open.Load() == 0 {
					outside.Add(1)
				}
			}
			got <- u
		}); err != nil {
			t.Fatal(err)
		}
	}
	next(t, got)
	next(t, got)
	f.conn.Close()
	next(t, got)
	next(t, got)
	if outside.Load() != 0 || gone.Load() != 2 {
		t.Fatalf("%d of %d gone updates outside a batch", outside.Load(), gone.Load())
	}
}

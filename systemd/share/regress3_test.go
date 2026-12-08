package share

import (
	"context"
	"errors"
	"github.com/godbus/dbus/v5"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
)

const pctExporter = `
export = ["p"]
settle = "200ms"
[fact.p]
feed = true
`

const countOnP = `
settle = "100ms"
[fact.p]
import = "node"
event = true
[[rule]]
name = "count"
on = "p"
enter = [{ count = true }]
`

// A dyn double 80.0 is restored as int 80 after an exporter restart; the
// next equal reading flips the kind back and the importer counts it.
func TestRegressKindFlipAfterRestartIsNotAnOccurrence(t *testing.T) {
	addr := startBus(t)
	state := filepath.Join(t.TempDir(), "state.json")
	ehub := bus.NewHubAt(addr)
	exp := startNodeWithState(t, ehub, pctExporter, nil, state)
	exp.claim(t)
	exp.feed.send(t, plugin.Update{Fact: "p", Value: 80.0})
	exp.waitFact(t, "p", func(f engine.FactStatus) bool { return f.Value == 80.0 })
	time.Sleep(500 * time.Millisecond)
	ehub.Close()
	time.Sleep(300 * time.Millisecond)

	exp2 := startNodeWithState(t, newHub(t, addr), pctExporter, nil, state)
	t.Logf("restored: %#v", exp2.fact("p").Value)
	exp2.claim(t)
	_, runner := countingImporter(t, newHub(t, addr), countOnP)
	time.Sleep(800 * time.Millisecond)
	before := runner.n.Load()
	exp2.feed.send(t, plugin.Update{Fact: "p", Value: 80.0}) // same reading as before the restart
	time.Sleep(800 * time.Millisecond)
	t.Logf("exporter now: %#v", exp2.fact("p").Value)
	if after := runner.n.Load(); after != before {
		t.Fatalf("on rule ran for an unchanged value: %d -> %d", before, after)
	}
}

// Stress: exporter changes quickly, importer reloads and starts meanwhile;
// at the end the importer must hold the exporter's value and change time.
func TestRegressStressConverges(t *testing.T) {
	for round := 0; round < 5; round++ {
		addr := startBus(t)
		exp := startNode(t, newHub(t, addr), exporterConfig, nil)
		exp.claim(t)
		ihub := newHub(t, addr)
		cfg := "settle = \"100ms\"\n[fact.a]\nimport = \"node\"\ntype = \"bool\"\n[fact.b]\nimport = { from = \"node\", fact = \"a\" }\n"
		im := NewImporter(ihub, map[string]Address{"node": testAddr})
		im.grace = 5 * time.Millisecond
		imp := startNode(t, ihub, cfg, im)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := 0; i < 300; i++ {
				exp.feed.send(t, plugin.Update{Fact: "a", Value: i%2 == 0, Changed: time.Unix(int64(1000+i), 0)})
				if i%7 == 0 {
					time.Sleep(time.Millisecond)
				}
			}
		}()
		comp := compileTOML(t, nil2reg(), cfg)
		for i := 0; i < 40; i++ {
			imp.e.Do(func() { imp.e.Reload(comp) })
			time.Sleep(time.Duration(i%4) * time.Millisecond)
		}
		<-done
		want := exp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.HasValue && f.Value == false })
		for _, n := range []string{"a", "b"} {
			got := imp.waitFact(t, n, func(f engine.FactStatus) bool { return f.HasValue && f.Value == want.Value })
			time.Sleep(50 * time.Millisecond)
			got = imp.fact(n)
			if got.Value != want.Value || !got.Changed.Equal(want.Changed) || got.Changed.IsZero() {
				t.Fatalf("round %d %s: got %v %v want %v %v", round, n, got.Value, got.Changed, want.Value, want.Changed)
			}
		}
	}
}

func nil2reg() *config.Registry { return config.NewRegistry() }

// A guess replaced by a different first real reading counts as an occurrence.
func TestRegressGuessReplacedIsNotAnOccurrence(t *testing.T) {
	addr := startBus(t)
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := newFake(t, addr, testName, map[string]string{"a": eventEntry(t, true, int64(1), ts, true)})
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	ch, _ := startWith(t, im, "node", "a", true)
	if u := next(t, ch); !u.Snapshot || !u.Provisional {
		t.Fatalf("got %+v", u)
	}
	f.changed(t, map[string]string{"a": eventEntry(t, true, int64(2), ts.Add(time.Hour), false)})
	if u := next(t, ch); !u.Snapshot {
		t.Fatalf("a guess replaced by its first real reading counted as an occurrence: %+v", u)
	}
}

// A failed owner lookup is not "not running": it is asked again.
func TestRegressOwnerLookupFailureIsRetried(t *testing.T) {
	addr := startBus(t)
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(1), time.Time{})})
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	im.retryBase = 10 * time.Millisecond
	var calls atomic.Int32
	im.lookup = func(ctx context.Context, a Address) (string, error) {
		if calls.Add(1) <= 2 {
			return "", errors.New("the bus is busy")
		}
		c, err := im.hub.Conn(a.busName())
		if err != nil {
			return "", err
		}
		var owner string
		err = c.BusObject().Call("org.freedesktop.DBus.GetNameOwner", 0, a.Name).Store(&owner)
		return owner, err
	}
	ch, _ := startWith(t, im, "node", "a", false)
	u := next(t, ch)
	if u.Gone != "" || u.Value != int64(1) {
		t.Fatalf("got %+v", u)
	}
	if calls.Load() < 3 {
		t.Fatalf("%d lookups", calls.Load())
	}
}

// Only NameHasNoOwner means not running.
func TestRegressNoOwnerMeansNotRunning(t *testing.T) {
	addr := startBus(t)
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	im.lookup = func(ctx context.Context, a Address) (string, error) {
		return "", dbus.Error{Name: "org.freedesktop.DBus.Error.NameHasNoOwner"}
	}
	ch, _ := startWith(t, im, "node", "a", false)
	if u := next(t, ch); u.Gone != "node is not running" {
		t.Fatalf("got %+v", u)
	}
}

// A name that was being sent when a second reload removed it is announced
// as removed, though it was not published yet.
func TestRegressRemovalOfNameBeingSent(t *testing.T) {
	addr := startBus(t)
	hub := newHub(t, addr)
	conn, _ := hub.Conn(bus.Session)
	listener, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := listener.AddMatchSignal(dbus.WithMatchInterface(testIface)); err != nil {
		t.Fatal(err)
	}
	sigs := make(chan *dbus.Signal, 10)
	listener.Signal(sigs)
	x := NewExporter(conn, testPath, testIface)
	defer x.Close()
	x.Reset([]engine.Exported{{Name: "a", Type: "int"}})
	// b is added by a reload and its change is on the wire, but not in
	// published yet; a second reload removes it.
	x.smu.Lock()
	x.names["b"] = true
	x.inflight = map[string]bool{"b": true}
	x.smu.Unlock()
	x.Reset([]engine.Exported{{Name: "a", Type: "int"}})
	select {
	case sig := <-sigs:
		m, _ := sig.Body[0].(map[string]string)
		if v, ok := m["b"]; !ok || v != "" {
			t.Fatalf("got %v", sig.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the removal was not announced")
	}
}

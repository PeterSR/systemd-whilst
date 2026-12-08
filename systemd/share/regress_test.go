package share

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
)

func compileTOML(t *testing.T, reg *config.Registry, toml string) *engine.Compiled {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, reg)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := engine.Compile(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return comp
}

// reload applies a new config the way whilst does.
func (n *node) reload(t *testing.T, toml string) {
	t.Helper()
	reg := config.NewRegistry()
	reg.AddFactKind(config.FactKind{Name: "feed", Parse: func(any, map[string]any) (config.FactSpec, error) { return feedSpec{}, nil }})
	comp := compileTOML(t, reg, toml)
	if !n.e.Do(func() { n.e.Reload(comp); n.x.Reset(n.e.Exports()) }) {
		t.Fatal("engine stopped")
	}
}

// M1: the exporter flips a and b together (a = ab, b = !ab). The importer
// must never see both true.
func TestRegressNoGlitchAcrossNames(t *testing.T) {
	addr := startBus(t)
	exp := startNode(t, newHub(t, addr), `
export = ["a", "b"]
settle = "100ms"
[fact.ab]
feed = true
type = "bool"
[fact.a]
expr = "ab"
[fact.b]
expr = "!ab"
`, nil)
	exp.claim(t)
	exp.feed.send(t, plugin.Update{Fact: "ab", Value: true})
	ihub := newHub(t, addr)
	imp := startNode(t, ihub, `
settle = "100ms"
[import.node]
facts = { a = "bool", b = "bool" }
[fact.seen]
state = true
type = "bool"
initial = false
[[rule]]
name = "glitch"
while = "a && b"
enter = [{ set = { seen = true } }]
`, NewImporter(ihub, map[string]Address{"node": testAddr}))
	imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.Value == true })
	for i := 0; i < 400; i++ {
		exp.feed.send(t, plugin.Update{Fact: "ab", Value: i%2 == 1})
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if f := imp.fact("seen"); f.Value == true {
		t.Fatalf("importer saw a && b although the exporter never had both: %+v", f)
	}
}

// M2: a signal about a name no source holds yet is remembered, so a source
// that joins while an older Exports() call is out gets the newer value.
func TestRegressSignalForNameNotYetHeld(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{
		"x": entryJSON(t, "x", "x0", time.Time{}),
		"y": entryJSON(t, "y", "old", time.Time{}),
	})
	f.mu.Lock()
	f.gate = make(chan struct{})
	gate := f.gate
	f.mu.Unlock()
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	_, _ = startWith(t, im, "node", "x", false)
	for f.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	f.set("y", entryJSON(t, "y", "new", time.Time{}))
	f.changed(t, map[string]string{"y": entryJSON(t, "y", "new", time.Time{})})
	time.Sleep(200 * time.Millisecond)
	chy, _ := startWith(t, im, "node", "y", false)
	time.Sleep(200 * time.Millisecond)
	close(gate)
	var last any
	for {
		select {
		case u := <-chy:
			last = u.Value
			continue
		case <-time.After(700 * time.Millisecond):
		}
		break
	}
	if last != "new" {
		t.Fatalf("y ended at %v; the exporter has had \"new\" since before y's source started", last)
	}
}

// M3: only Occurred signals and real changes of a plain export count as
// occurrences of an event import. What Exports() says, and what a source
// that joins later is handed, never does.
func TestRegressResyncIsNotAnOccurrence(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(1), time.Time{})})
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	first, _ := startWith(t, im, "node", "a", true)
	if u := next(t, first); !u.Snapshot || u.Value != int64(1) {
		t.Fatalf("the connect reply counted as an occurrence: %+v", u)
	}
	second, _ := startWith(t, im, "node", "a", true)
	if u := next(t, second); !u.Snapshot {
		t.Fatalf("handing known state to a new source counted as an occurrence: %+v", u)
	}
	f.changed(t, map[string]string{"a": entryJSON(t, "a", int64(2), time.Time{})})
	if u := next(t, first); u.Snapshot || u.Value != int64(2) {
		t.Fatalf("a real change of a plain export is an occurrence: %+v", u)
	}
}

type countRunner struct{ n atomic.Int32 }

func (c *countRunner) Run(rule, event string, actions []config.Action) { c.n.Add(1) }

// M3 end to end: reloading the importer does not run `on` rules.
func TestRegressReloadsDoNotCountOccurrences(t *testing.T) {
	addr := startBus(t)
	exp := startNode(t, newHub(t, addr), exporterConfig, nil)
	exp.claim(t)
	exp.feed.send(t, plugin.Update{Fact: "a", Value: true})
	ihub := newHub(t, addr)
	reg := config.NewRegistry()
	reg.AddActionKind(config.ActionKind{Name: "count", Parse: func(v any, _ map[string]any) (any, error) { return v, nil }})
	comp := compileTOML(t, reg, `
settle = "100ms"
[fact.a]
import = "node"
event = true
type = "bool"
[[rule]]
name = "count"
on = "a"
enter = [{ count = true }]
`)
	im := NewImporter(ihub, map[string]Address{"node": testAddr})
	runner := &countRunner{}
	e := engine.New(comp, engine.Deps{NewSource: im.New, Actions: runner})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.Run(ctx)
	time.Sleep(800 * time.Millisecond)
	before := runner.n.Load()
	for i := 0; i < 3; i++ {
		e.Do(func() { e.Reload(comp) })
		time.Sleep(300 * time.Millisecond)
	}
	if after := runner.n.Load(); after != before {
		t.Fatalf("on rule ran %d times before the reloads and %d after", before, after)
	}
}

// L1: an exporter that has claimed its name but not settled yet exports
// every configured name, as having no value.
func TestRegressExportedBeforeFirstEvaluation(t *testing.T) {
	addr := startBus(t)
	exp := startNode(t, newHub(t, addr), `
export = ["a"]
settle = "3s"
[fact.a]
feed = true
type = "bool"
[fact.slow]
feed = true
`, nil)
	exp.claim(t)
	ihub := newHub(t, addr)
	imp := startNode(t, ihub, "settle = \"100ms\"\n[fact.a]\nimport = \"node\"\ntype = \"bool\"\n", NewImporter(ihub, map[string]Address{"node": testAddr}))
	f := imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.Error != "" })
	if strings.Contains(f.Error, "does not export") || !strings.Contains(f.Error, "no value") {
		t.Fatalf("got %q", f.Error)
	}
}

// L2: a name a reload stops exporting disappears from Exports() and
// importers see that it is not exported.
func TestRegressRemovedExportDisappears(t *testing.T) {
	addr := startBus(t)
	cfg := func(names string) string {
		return "export = " + names + "\nsettle = \"100ms\"\n[fact.a]\nfeed = true\ntype = \"bool\"\n[fact.b]\nfeed = true\ntype = \"bool\"\n"
	}
	exp := startNode(t, newHub(t, addr), cfg(`["a", "b"]`), nil)
	exp.claim(t)
	exp.feed.send(t, plugin.Update{Fact: "a", Value: true})
	exp.feed.send(t, plugin.Update{Fact: "b", Value: true})
	ihub := newHub(t, addr)
	imp := startNode(t, ihub, "settle = \"100ms\"\n[fact.a]\nimport = \"node\"\ntype = \"bool\"\n[fact.b]\nimport = \"node\"\ntype = \"bool\"\n", NewImporter(ihub, map[string]Address{"node": testAddr}))
	imp.waitFact(t, "b", func(f engine.FactStatus) bool { return f.Value == true })

	exp.reload(t, cfg(`["a"]`))
	f := imp.waitFact(t, "b", func(f engine.FactStatus) bool { return f.Error != "" })
	if f.Error != "node does not export b" {
		t.Fatalf("got %q", f.Error)
	}
	if _, ok := exp.x.Snapshot()["b"]; ok {
		t.Fatalf("Exports() still lists b: %v", exp.x.Snapshot())
	}
	imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.Value == true })

	// It can come back.
	exp.reload(t, cfg(`["a", "b"]`))
	time.Sleep(300 * time.Millisecond) // for the new source of b to start
	exp.feed.send(t, plugin.Update{Fact: "b", Value: false})
	imp.waitFact(t, "b", func(f engine.FactStatus) bool { return f.HasValue && f.Value == false })
}

// L3: a reload replaces every source, and the new ones reuse the link and
// what it knows, with no new Exports() call.
func TestRegressLinkSurvivesReload(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(1), time.Time{})})
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	ch, cancel := startWith(t, im, "node", "a", false)
	next(t, ch)
	cancel()
	time.Sleep(100 * time.Millisecond)
	ch2, _ := startWith(t, im, "node", "a", false)
	if u := next(t, ch2); u.Value != int64(1) {
		t.Fatalf("got %+v", u)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("Exports() was called %d times", n)
	}
	// The link is still live: a change reaches the new source.
	f.changed(t, map[string]string{"a": entryJSON(t, "a", int64(2), time.Time{})})
	if u := next(t, ch2); u.Value != int64(2) {
		t.Fatalf("got %+v", u)
	}
}

// L4: a failed Exports() call does not mark a name gone that a signal
// updated after the call started.
func TestRegressFailedCallKeepsNewerSignal(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{})
	f.mu.Lock()
	f.gate = make(chan struct{})
	f.failure = dbus.NewError("org.example.Error", []any{"busy"})
	gate := f.gate
	f.mu.Unlock()
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr})
	x, _ := startWith(t, im, "node", "x", false)
	y, _ := startWith(t, im, "node", "y", false)
	for f.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	f.changed(t, map[string]string{"x": entryJSON(t, "x", "fresh", time.Time{})})
	if u := next(t, x); u.Value != "fresh" {
		t.Fatalf("got %+v", u)
	}
	close(gate)
	if u := next(t, y); !strings.Contains(u.Gone, "cannot read what node exports") {
		t.Fatalf("y: %+v", u)
	}
	for {
		select {
		case u := <-x:
			if u.Gone != "" {
				t.Fatalf("a failed call marked x gone after a signal updated it: %+v", u)
			}
			continue
		case <-time.After(500 * time.Millisecond):
		}
		break
	}
}

// The first call's reply is ordered, not "unordered" (Seq 0).
func TestRegressFirstReplyHasSequence(t *testing.T) {
	addr := startBus(t)
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(1), time.Time{})})
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	if u := next(t, ch); u.Seq < 1 {
		t.Fatalf("Seq %d", u.Seq)
	}
}

// One bus, one link, however the address spells it.
func TestRegressLinkKeyIsNormalised(t *testing.T) {
	addr := startBus(t)
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(1), time.Time{})})
	explicit := testAddr
	explicit.Bus = bus.Session
	im := NewImporter(newHub(t, addr), map[string]Address{"node": testAddr, "other": explicit})
	startWith(t, im, "node", "a", false)
	startWith(t, im, "other", "a", false)
	im.mu.Lock()
	n := len(im.links)
	im.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d links", n)
	}
}

// An exporter from before fact sharing is reported once as too old, not
// retried.
func TestRegressTooOldExporter(t *testing.T) {
	addr := startBus(t)
	c, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.RequestName(testName, dbus.NameFlagDoNotQueue)
	if err := c.ExportMethodTable(map[string]any{"Status": func() (string, *dbus.Error) { return "", nil }}, testPath, testIface); err != nil {
		t.Fatal(err)
	}
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	if u := next(t, ch); u.Gone != "node is too old to share facts" {
		t.Fatalf("got %+v", u)
	}
	none(t, ch)
}

// M1, deterministically: every update one signal or one reply brings is
// reported inside one batch.
func TestRegressUpdatesOfOneSignalShareABatch(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{
		"a": entryJSON(t, "a", int64(1), time.Time{}),
		"b": entryJSON(t, "b", int64(1), time.Time{}),
	})
	hub := newHub(t, addr)
	var open, outside atomic.Int32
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
			if open.Load() == 0 {
				outside.Add(1)
			}
			got <- u
		}); err != nil {
			t.Fatal(err)
		}
	}
	next(t, got)
	next(t, got)
	f.changed(t, map[string]string{"a": entryJSON(t, "a", int64(2), time.Time{}), "b": entryJSON(t, "b", int64(2), time.Time{})})
	next(t, got)
	next(t, got)
	if n := outside.Load(); n != 0 {
		t.Fatalf("%d updates were reported outside a batch", n)
	}
}

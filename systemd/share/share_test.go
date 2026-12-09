package share

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
	wshare "github.com/PeterSR/whilst/share"
)

const (
	testName  = "org.example.Exporter"
	testPath  = "/org/example/Exporter"
	testIface = "org.example.Exporter1"
)

var testAddr = Address{Name: testName, Path: testPath, Iface: testIface}

// startBus runs a private session bus and returns its address.
func startBus(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is not available")
	}
	sock := filepath.Join(t.TempDir(), "bus")
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1", "--address=unix:path="+sock)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start dbus-daemon: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) == "" {
		t.Skipf("dbus-daemon did not print an address: %v", err)
	}
	return strings.TrimSpace(line)
}

func newHub(t *testing.T, addr string) *bus.Hub {
	t.Helper()
	h := bus.NewHubAt(addr)
	h.OnLost = func(b string, err error) { t.Errorf("lost the %s bus", b) }
	t.Cleanup(h.Close)
	return h
}

func entryJSON(t *testing.T, name string, v any, changed time.Time) string {
	t.Helper()
	b, err := wshare.Encode(wshare.Exported{Name: name, Has: true, Value: v, Changed: changed, Type: "dyn"})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fake is a hand-made exporter on a bus, which can say anything.
type fake struct {
	conn    *dbus.Conn
	mu      sync.Mutex
	entries map[string]string
	gate    chan struct{} // when set, replies wait for it after reading
	failure *dbus.Error   // when set, replies fail with it (after the gate)
	calls   atomic.Int32
}

func newFake(t *testing.T, addr, name string, entries map[string]string) *fake {
	t.Helper()
	c, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{conn: c, entries: entries}
	t.Cleanup(func() { c.Close() })
	if err := c.ExportMethodTable(map[string]any{"Exports": f.exports}, testPath, testIface); err != nil {
		t.Fatal(err)
	}
	if name != "" {
		if r, err := c.RequestName(name, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("cannot take %s: %v %v", name, r, err)
		}
	}
	return f
}

func (f *fake) exports() (map[string]string, *dbus.Error) {
	f.mu.Lock()
	out := map[string]string{}
	for k, v := range f.entries {
		out[k] = v
	}
	gate := f.gate
	f.mu.Unlock()
	f.calls.Add(1)
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	failure := f.failure
	f.mu.Unlock()
	if failure != nil {
		return nil, failure
	}
	return out, nil
}

func (f *fake) set(name, json string) {
	f.mu.Lock()
	f.entries[name] = json
	f.mu.Unlock()
}

func (f *fake) changed(t *testing.T, m map[string]string) {
	t.Helper()
	if err := f.conn.Emit(testPath, testIface+".ExportsChanged", m); err != nil {
		t.Fatal(err)
	}
}

func (f *fake) occurred(t *testing.T, name, json string) {
	t.Helper()
	if err := f.conn.Emit(testPath, testIface+".Occurred", name, json); err != nil {
		t.Fatal(err)
	}
}

// importer starts the source of one import fact and returns its updates.
func startImport(t *testing.T, hub *bus.Hub, from, fact string, event bool) (<-chan plugin.Update, func()) {
	t.Helper()
	im := NewImporter(hub, map[string]Address{"node": testAddr})
	return startWith(t, im, from, fact, event)
}

func startWith(t *testing.T, im *Importer, from, fact string, event bool) (<-chan plugin.Update, func()) {
	t.Helper()
	src, err := im.New(&config.Fact{Name: fact, Kind: config.SrcImport, Spec: config.ImportSpec{From: from, Fact: fact}, Event: event})
	if err != nil || src == nil {
		t.Fatalf("New: %v %v", src, err)
	}
	ch := make(chan plugin.Update, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	if err := src.Start(ctx, func(u plugin.Update) { ch <- u }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return ch, cancel
}

func next(t *testing.T, ch <-chan plugin.Update) plugin.Update {
	t.Helper()
	select {
	case u := <-ch:
		return u
	case <-time.After(5 * time.Second):
		t.Fatal("no update arrived")
		return plugin.Update{}
	}
}

func none(t *testing.T, ch <-chan plugin.Update) {
	t.Helper()
	select {
	case u := <-ch:
		t.Fatalf("unexpected update %+v", u)
	case <-time.After(400 * time.Millisecond):
	}
}

func TestInitialAndChanges(t *testing.T) {
	addr := startBus(t)
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	f := newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", true, ts)})
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	u := next(t, ch)
	if u.Fact != "a" || u.Value != true || !u.Changed.Equal(ts) || u.Gone != "" {
		t.Fatalf("initial: %+v", u)
	}
	f.changed(t, map[string]string{"a": entryJSON(t, "a", false, ts.Add(time.Hour)), "other": "x"})
	u = next(t, ch)
	if u.Value != false || !u.Changed.Equal(ts.Add(time.Hour)) {
		t.Fatalf("change: %+v", u)
	}
	none(t, ch)
}

func TestNotRunningThenAppears(t *testing.T) {
	addr := startBus(t)
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	if u := next(t, ch); u.Gone != "node is not running" {
		t.Fatalf("got %+v", u)
	}
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(7), time.Time{})})
	if u := next(t, ch); u.Value != int64(7) || u.Gone != "" {
		t.Fatalf("got %+v", u)
	}
}

func TestExporterRestarts(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", "one", time.Time{})})
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	if u := next(t, ch); u.Value != "one" {
		t.Fatalf("got %+v", u)
	}
	f.conn.Close()
	if u := next(t, ch); u.Gone != "node is not running" {
		t.Fatalf("got %+v", u)
	}
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", "two", time.Time{})})
	if u := next(t, ch); u.Value != "two" || u.Gone != "" {
		t.Fatalf("got %+v", u)
	}
}

func TestFactNotExported(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", true, time.Time{})})
	ch, _ := startImport(t, newHub(t, addr), "node", "b", false)
	if u := next(t, ch); u.Gone != "node does not export b" {
		t.Fatalf("got %+v", u)
	}
	// It starts to export it later.
	f.changed(t, map[string]string{"b": entryJSON(t, "b", 1.5, time.Time{})})
	if u := next(t, ch); u.Value != 1.5 || u.Gone != "" {
		t.Fatalf("got %+v", u)
	}
}

func TestUnknownExporter(t *testing.T) {
	addr := startBus(t)
	ch, _ := startImport(t, newHub(t, addr), "nobody", "a", false)
	if u := next(t, ch); !strings.Contains(u.Gone, `"nobody"`) || !strings.Contains(u.Gone, "whilst") {
		t.Fatalf("got %+v", u)
	}
}

func TestOccurrences(t *testing.T) {
	addr := startBus(t)
	ev := func(v int64) string {
		b, _ := wshare.Encode(wshare.Exported{Name: "ev", Has: true, Value: v, Changed: time.Now(), Type: "int", Event: true})
		return string(b)
	}
	f := newFake(t, addr, testName, map[string]string{"ev": ev(0)})
	hub := newHub(t, addr)
	im := NewImporter(hub, map[string]Address{"node": testAddr})
	evCh, _ := startWith(t, im, "node", "ev", true)
	plain, _ := startWith(t, im, "node", "ev", false)
	// The value that was there is a snapshot, not an occurrence.
	u := next(t, evCh)
	if u.Value != int64(0) || u.Gone != "" {
		t.Fatalf("initial: %+v", u)
	}
	if !snapshot(u) {
		t.Fatalf("an event fact's initial value must be a snapshot: %+v", u)
	}
	next(t, plain)
	for i := int64(1); i <= 5; i++ {
		f.occurred(t, "ev", ev(i))
	}
	for i := int64(1); i <= 5; i++ {
		u := next(t, evCh)
		if u.Value != i || snapshot(u) {
			t.Fatalf("occurrence %d: %+v", i, u)
		}
	}
	// A change signal about an event fact is no occurrence.
	f.changed(t, map[string]string{"ev": ev(5)})
	if u := next(t, evCh); !snapshot(u) {
		t.Fatalf("got %+v", u)
	}
	// A fact that is not an event takes no occurrences.
	none(t, evCh)
	for {
		select {
		case u := <-plain:
			if snapshot(u) {
				continue
			}
			t.Fatalf("a plain fact took an occurrence: %+v", u)
		default:
		}
		break
	}
}

func TestSignalBeforeInitialReply(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", "old", time.Time{})})
	f.mu.Lock()
	f.gate = make(chan struct{})
	gate := f.gate
	f.mu.Unlock()
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	for f.calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	// The newer value reaches the importer before the older reply.
	f.changed(t, map[string]string{"a": entryJSON(t, "a", "new", time.Time{})})
	if u := next(t, ch); u.Value != "new" {
		t.Fatalf("got %+v", u)
	}
	close(gate)
	for {
		select {
		case u := <-ch:
			if u.Value == "old" {
				t.Fatalf("the older reply overwrote the newer signal: %+v", u)
			}
			continue
		case <-time.After(500 * time.Millisecond):
		}
		break
	}
}

func TestOtherSenderIsIgnored(t *testing.T) {
	addr := startBus(t)
	newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", "real", time.Time{})})
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	if u := next(t, ch); u.Value != "real" {
		t.Fatalf("got %+v", u)
	}
	// Another program sends the same signals from the same path and
	// interface, but does not own the name.
	imp := newFake(t, addr, "", map[string]string{})
	imp.changed(t, map[string]string{"a": entryJSON(t, "a", "fake", time.Time{})})
	imp.occurred(t, "a", entryJSON(t, "a", "fake", time.Time{}))
	none(t, ch)
}

func TestGarbage(t *testing.T) {
	addr := startBus(t)
	huge := map[string]string{"a": "this is not json", "big": strings.Repeat("x", maxEntryBytes+1)}
	for i := 0; i < 20000; i++ {
		huge[fmt.Sprintf("n%d", i)] = entryJSON(t, "n", int64(i), time.Time{})
	}
	f := newFake(t, addr, testName, huge)
	hub := newHub(t, addr)
	im := NewImporter(hub, map[string]Address{"node": testAddr})
	a, _ := startWith(t, im, "node", "a", false)
	big, _ := startWith(t, im, "node", "big", false)
	if u := next(t, a); !strings.Contains(u.Gone, "cannot be read") {
		t.Fatalf("got %+v", u)
	}
	if u := next(t, big); !strings.Contains(u.Gone, "too large") {
		t.Fatalf("got %+v", u)
	}
	// Malformed signals are dropped, a good one recovers the fact.
	f.conn.Emit(testPath, testIface+".ExportsChanged", "not a map")
	f.conn.Emit(testPath, testIface+".Occurred", "a")
	f.changed(t, map[string]string{"a": `{"has":true,"value":{"kind":"int","data":"x"}}`})
	if u := next(t, a); u.Gone == "" {
		t.Fatalf("got %+v", u)
	}
	f.changed(t, map[string]string{"a": entryJSON(t, "a", true, time.Time{})})
	if u := next(t, a); u.Value != true || u.Gone != "" {
		t.Fatalf("got %+v", u)
	}
}

func TestExportsCallFails(t *testing.T) {
	addr := startBus(t)
	// An owner whose Exports method fails: reported, and retried.
	c, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.RequestName(testName, dbus.NameFlagDoNotQueue)
	var failing atomic.Bool
	failing.Store(true)
	if err := c.ExportMethodTable(map[string]any{"Exports": func() (map[string]string, *dbus.Error) {
		if failing.Load() {
			return nil, dbus.NewError("org.example.Error", []any{"busy"})
		}
		return map[string]string{"a": entryJSON(t, "a", true, time.Time{})}, nil
	}}, testPath, testIface); err != nil {
		t.Fatal(err)
	}
	ch, _ := startImport(t, newHub(t, addr), "node", "a", false)
	if u := next(t, ch); !strings.Contains(u.Gone, "cannot read what node exports") {
		t.Fatalf("got %+v", u)
	}
	failing.Store(false)
	if u := next(t, ch); u.Value != true {
		t.Fatalf("got %+v", u)
	}
}

func TestSourceStopsWithItsContext(t *testing.T) {
	addr := startBus(t)
	f := newFake(t, addr, testName, map[string]string{"a": entryJSON(t, "a", int64(1), time.Time{})})
	hub := newHub(t, addr)
	im := NewImporter(hub, map[string]Address{"node": testAddr})
	im.grace = 50 * time.Millisecond
	ch, cancel := startWith(t, im, "node", "a", false)
	next(t, ch)
	cancel()
	time.Sleep(300 * time.Millisecond) // the link outlives its last source by the grace
	im.mu.Lock()
	n := len(im.links)
	im.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d links left", n)
	}
	f.changed(t, map[string]string{"a": entryJSON(t, "a", int64(2), time.Time{})})
	// A new start works again, and the old context sees nothing more.
	ch2, _ := startWith(t, im, "node", "a", false)
	if u := next(t, ch2); u.Value != int64(1) {
		t.Fatalf("got %+v", u) // the fake's table still has the first value
	}
	none(t, ch)
}

// --- the real exporter, fed by a real engine ---

type feedSpec struct{}

func (feedSpec) SourceKey() string { return "feed" }

type feeder struct {
	mu    sync.Mutex
	emits map[string]func(plugin.Update)
}

func (f *feeder) source(fact string) plugin.Source { return &feedSource{f: f, fact: fact} }

func (f *feeder) send(t *testing.T, u plugin.Update) {
	t.Helper()
	for i := 0; i < 200; i++ {
		f.mu.Lock()
		emit := f.emits[u.Fact]
		f.mu.Unlock()
		if emit != nil {
			emit(u)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("source of %s never started", u.Fact)
}

type feedSource struct {
	f    *feeder
	fact string
}

func (s *feedSource) Start(ctx context.Context, emit func(plugin.Update)) error {
	s.f.mu.Lock()
	s.f.emits[s.fact] = emit
	s.f.mu.Unlock()
	return nil
}
func (s *feedSource) Refresh()         {}
func (s *feedSource) Describe() string { return "feed" }

// node is an engine that exports, on its own connection to the bus.
type node struct {
	e    *engine.Engine
	feed *feeder
	x    *Exporter
	hub  *bus.Hub
	bus  string
}

func startNode(t *testing.T, hub *bus.Hub, toml string, importer *Importer) *node {
	t.Helper()
	return startNodeWithState(t, hub, toml, importer, "")
}

// startNodeWithState is startNode with a state file to restore from.
func startNodeWithState(t *testing.T, hub *bus.Hub, toml string, importer *Importer, statePath string) *node {
	t.Helper()
	return startNodeOn(t, hub, bus.Session, toml, importer, statePath)
}

// startNodeOn is startNodeWithState on the named bus of the hub.
func startNodeOn(t *testing.T, hub *bus.Hub, busName, toml string, importer *Importer, statePath string) *node {
	t.Helper()
	reg := config.NewRegistry()
	reg.AddFactKind(config.FactKind{Name: "feed", Parse: func(any, map[string]any) (config.FactSpec, error) { return feedSpec{}, nil }})
	path := filepath.Join(t.TempDir(), "config.toml")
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
	conn, err := hub.Conn(busName)
	if err != nil {
		t.Fatal(err)
	}
	n := &node{feed: &feeder{emits: map[string]func(plugin.Update){}}, hub: hub, bus: busName}
	n.x = NewExporter(conn, testPath, testIface)
	n.e = engine.New(comp, engine.Deps{
		OnExport: n.x.OnExport, OnOccurrence: n.x.OnOccurrence,
		StatePath: statePath, BootID: "boot",
		NewSource: func(f *config.Fact) (plugin.Source, error) {
			if f.Kind == config.SrcImport && importer != nil {
				return importer.New(f)
			}
			if f.Kind == "feed" {
				return n.feed.source(f.Name), nil
			}
			return nil, nil
		},
	})
	// As whilst does: rules evaluate what one signal brings together, and
	// the exporter knows every export before the engine runs.
	hub.SetBatch(n.e.Batch)
	if err := n.e.Restore(); err != nil {
		t.Fatal(err)
	}
	n.x.Reset(n.e.Exports())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = n.e.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		n.x.Close()
	})
	if err := n.x.Serve(); err != nil {
		t.Fatal(err)
	}
	return n
}

func (n *node) claim(t *testing.T) {
	t.Helper()
	c, _ := n.hub.Conn(n.bus)
	if r, err := c.RequestName(testName, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("cannot take the name: %v %v", r, err)
	}
}

func (n *node) fact(name string) (st engine.FactStatus) {
	n.e.Do(func() {
		for _, f := range n.e.Snapshot().Facts {
			if f.Name == name {
				st = f
			}
		}
	})
	return st
}

func (n *node) waitFact(t *testing.T, name string, ok func(engine.FactStatus) bool) engine.FactStatus {
	t.Helper()
	var f engine.FactStatus
	for i := 0; i < 500; i++ {
		if f = n.fact(name); ok(f) {
			return f
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fact %s never got there: %+v", name, f)
	return f
}

const exporterConfig = `
export = ["a", "ev"]
settle = "1s"
[fact.a]
feed = true
type = "bool"
[fact.ev]
feed = true
event = true
type = "int"
`

func TestEngineToEngine(t *testing.T) {
	addr := startBus(t)
	exp := startNode(t, newHub(t, addr), exporterConfig, nil)
	exp.claim(t)
	exp.feed.send(t, plugin.Update{Fact: "a", Value: true})

	ihub := newHub(t, addr)
	imp := startNode(t, ihub, `
settle = "1s"
[fact.a]
import = "node"
type = "bool"
[fact.ev]
import = "node"
event = true
type = "int"
[fact.missing]
import = { from = "node", fact = "nope" }
[fact.wrong]
import = { from = "node", fact = "a" }
type = "string"
`, NewImporter(ihub, map[string]Address{"node": testAddr}))
	// Both exporters on one connection pair is fine: each side has its own
	// object path claim, only the first node serves the interface.
	f := imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.HasValue })
	if f.Value != true {
		t.Fatalf("a: %+v", f)
	}
	if f := imp.waitFact(t, "missing", func(f engine.FactStatus) bool { return f.Error != "" }); !strings.Contains(f.Error, "node does not export nope") {
		t.Fatalf("missing: %+v", f)
	}
	f = imp.waitFact(t, "wrong", func(f engine.FactStatus) bool { return f.Error != "" })
	if !strings.Contains(f.Error, "string") || !strings.Contains(f.Error, "bool") || f.HasValue {
		t.Fatalf("wrong: %+v", f)
	}

	exp.feed.send(t, plugin.Update{Fact: "a", Value: false})
	imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.HasValue && f.Value == false })

	exp.feed.send(t, plugin.Update{Fact: "ev", Value: int64(41)})
	f = imp.waitFact(t, "ev", func(f engine.FactStatus) bool { return f.HasValue && f.Value == int64(41) })
	exp.feed.send(t, plugin.Update{Fact: "ev", Value: int64(42)})
	imp.waitFact(t, "ev", func(f engine.FactStatus) bool { return f.Value == int64(42) })

	// The exporter introspects with the new members.
	c, _ := ihub.Conn(bus.Session)
	var xml string
	if err := c.Object(testName, testPath).Call("org.freedesktop.DBus.Introspectable.Introspect", 0).Store(&xml); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Exports", "ExportsChanged", "Occurred"} {
		if !strings.Contains(xml, want) {
			t.Errorf("introspection lacks %s:\n%s", want, xml)
		}
	}
	var out map[string]string
	if err := c.Object(testName, testPath).Call(testIface+".Exports", 0).Store(&out); err != nil {
		t.Fatal(err)
	}
	e, err := wshare.Decode([]byte(out["a"]))
	if err != nil || e.Value != false {
		t.Fatalf("Exports()[a] = %v %v", e, err)
	}
}

func TestEngineRestart(t *testing.T) {
	addr := startBus(t)
	ehub := bus.NewHubAt(addr)
	exp := startNode(t, ehub, exporterConfig, nil)
	exp.claim(t)
	exp.feed.send(t, plugin.Update{Fact: "a", Value: true})
	ihub := newHub(t, addr)
	imp := startNode(t, ihub, "settle = \"1s\"\n[fact.a]\nimport = \"node\"\ntype = \"bool\"\n", NewImporter(ihub, map[string]Address{"node": testAddr}))
	imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.Value == true })
	ehub.Close()
	f := imp.waitFact(t, "a", func(f engine.FactStatus) bool { return !f.HasValue && f.Error != "" })
	if f.Error != "node is not running" {
		t.Fatalf("got %+v", f)
	}
	ehub2 := newHub(t, addr)
	exp2 := startNode(t, ehub2, exporterConfig, nil)
	exp2.claim(t)
	exp2.feed.send(t, plugin.Update{Fact: "a", Value: false})
	imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.HasValue && f.Value == false })
}

// Exporter and importer in one process, on one connection: the call to
// Exports() is answered while the importer's own goroutines wait for it.
func TestSameProcess(t *testing.T) {
	addr := startBus(t)
	hub := newHub(t, addr)
	n := startNode(t, hub, exporterConfig+"[fact.copy]\nimport = { from = \"node\", fact = \"a\" }\n", NewImporter(hub, map[string]Address{"node": testAddr}))
	n.claim(t)
	n.feed.send(t, plugin.Update{Fact: "a", Value: true})
	n.waitFact(t, "copy", func(f engine.FactStatus) bool { return f.Value == true })
	n.feed.send(t, plugin.Update{Fact: "a", Value: false})
	n.waitFact(t, "copy", func(f engine.FactStatus) bool { return f.HasValue && f.Value == false })
}

func TestExporterCoalescesAndCloses(t *testing.T) {
	addr := startBus(t)
	hub := newHub(t, addr)
	conn, _ := hub.Conn(bus.Session)
	x := NewExporter(conn, testPath, testIface)
	for i := 0; i < 1000; i++ {
		x.OnExport([]engine.Exported{{Name: "a", Has: true, Value: int64(i), Type: "int"}})
		x.OnOccurrence(engine.Exported{Name: "ev", Has: true, Value: int64(i), Event: true})
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		e, err := wshare.Decode([]byte(x.Snapshot()["a"]))
		if err == nil && e.Value == int64(999) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the latest state was not published")
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.OnExport([]engine.Exported{{Name: "a", Has: true, Value: int64(1)}})
	x.Close()
	x.OnExport([]engine.Exported{{Name: "a", Has: true, Value: int64(2)}}) // no panic, no effect
	x.OnOccurrence(engine.Exported{Name: "ev"})
	x.Close()
}

func TestUnencodableValueIsShownAsNoValue(t *testing.T) {
	addr := startBus(t)
	hub := newHub(t, addr)
	conn, _ := hub.Conn(bus.Session)
	x := NewExporter(conn, testPath, testIface)
	defer x.Close()
	x.OnExport([]engine.Exported{{Name: "a", Has: true, Value: struct{}{}, Type: "dyn"}})
	deadline := time.Now().Add(5 * time.Second)
	for x.Snapshot()["a"] == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	e, err := wshare.Decode([]byte(x.Snapshot()["a"]))
	if err != nil || e.Has {
		t.Fatalf("got %+v %v", e, err)
	}
}

func snapshot(u plugin.Update) bool { return u.Snapshot }

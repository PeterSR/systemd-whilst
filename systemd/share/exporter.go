// Package share carries facts between whilst engines over D-Bus.
//
// An application that embeds the whilst engine exports the facts and rules
// named by its config's export list with an Exporter, and reads the facts
// other applications export with an Importer. Both are reusable: whilst uses
// them under its own bus name, and another application (systemd-sluice, say)
// can serve its own exports under its own name and import whilst's.
//
// # The D-Bus interface
//
// An exporter serves, on a path and interface of its choosing:
//
//	method Exports() -> a{ss}              fact name -> JSON (package whilst/share)
//	signal ExportsChanged(a{ss})           only the entries that changed
//	signal Occurred(s name, s json)        each occurrence of an exported event fact
//
// Rules are exported under the name rule:NAME. An entry for a fact that has
// no value (yet) has "has": false in its JSON.
//
// # Exporting
//
//	x := share.NewExporter(conn, path, iface)
//	defer x.Close()
//	e := engine.New(comp, engine.Deps{OnExport: x.OnExport, OnOccurrence: x.OnOccurrence, ...})
//	e.Restore() // if the state persists
//	x.Reset(e.Exports()) // before the name is claimed, and after each reload (in e.Do)
//	err := x.Serve() // or put x.Methods() in your own method table, see ipc.Serve
//	// then claim your bus name
//
// # Importing
//
//	im := share.NewImporter(hub, map[string]share.Address{"sluice": {Name: "...", Path: "...", Iface: "..."}})
//	engine.Deps.NewSource: func(f *config.Fact) (plugin.Source, error) {
//		if f.Kind == config.SrcImport {
//			return im.New(f)
//		}
//		...
//	}
package share

import (
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"

	"github.com/PeterSR/whilst/engine"
	wshare "github.com/PeterSR/whilst/share"
)

// Names of the interface's members.
const (
	MethodExports  = "Exports"
	SignalChanged  = "ExportsChanged"
	SignalOccurred = "Occurred"
)

// maxQueuedOccurrences bounds the occurrences waiting to be sent, so a stuck
// bus cannot grow memory without limit. The oldest are dropped first.
const maxQueuedOccurrences = 10000

// Members is the introspection XML of the interface's methods and signals,
// to be placed inside an <interface> element.
const Members = `
    <method name="Exports"><arg direction="out" type="a{ss}"/></method>
    <signal name="ExportsChanged"><arg type="a{ss}"/></signal>
    <signal name="Occurred"><arg name="name" type="s"/><arg name="json" type="s"/></signal>`

// InterfaceXML returns introspection XML of a node that has only this
// interface (and the standard ones).
func InterfaceXML(iface string) string {
	return `<node><interface name="` + iface + `">` + Members + `
  </interface>` + introspect.IntrospectDataString + `</node>`
}

// Exporter publishes an engine's exports on a bus connection. It is fed by
// the engine's OnExport and OnOccurrence callbacks, which run on the engine
// goroutine: they only queue, and a goroutine of the exporter's own sends.
// Changes are coalesced (the latest state of a name is never dropped) and
// occurrences are sent in the order they happened.
type Exporter struct {
	conn  *dbus.Conn
	path  dbus.ObjectPath
	iface string

	qmu    sync.Mutex
	queue  []item
	nocc   int // occurrences in queue
	closed bool
	wake   chan struct{}
	done   chan struct{}
	exited chan struct{}

	// emu is held while one item is sent, so Exports() answers between
	// items, never between a signal and the state that follows it. It is
	// held across the D-Bus write, so nothing on the engine goroutine may
	// take it.
	emu sync.Mutex
	// smu guards published and names. It is never held across a D-Bus
	// write, so Reset, which runs on the engine goroutine, never waits on
	// the bus.
	smu       sync.Mutex
	published map[string]string
	// names is what the engine exports now, once Reset has said so. A
	// change for any other name is dropped, so a name a reload removed
	// cannot come back from something still queued.
	names map[string]bool
	// inflight is the names of the change being sent: they may be known to
	// importers before they are in published.
	inflight map[string]bool
}

type item struct {
	changes    map[string]engine.Exported
	occurrence *engine.Exported
	removed    []string
}

func (it item) empty() bool { return it.changes == nil && it.occurrence == nil && it.removed == nil }

// NewExporter returns an exporter that sends its signals from path with the
// given interface name on conn, and starts its sending goroutine. Close it
// when done.
func NewExporter(conn *dbus.Conn, path dbus.ObjectPath, iface string) *Exporter {
	x := &Exporter{
		conn: conn, path: path, iface: iface,
		wake: make(chan struct{}, 1), done: make(chan struct{}), exited: make(chan struct{}),
		published: map[string]string{},
	}
	go x.run()
	return x
}

// OnExport is engine.Deps.OnExport. It never blocks.
func (x *Exporter) OnExport(changed []engine.Exported) {
	if len(changed) == 0 {
		return
	}
	x.qmu.Lock()
	defer x.qmu.Unlock()
	if x.closed {
		return
	}
	var batch map[string]engine.Exported
	if n := len(x.queue); n > 0 && x.queue[n-1].changes != nil {
		batch = x.queue[n-1].changes
	} else {
		batch = map[string]engine.Exported{}
		x.queue = append(x.queue, item{changes: batch})
	}
	for _, c := range changed {
		batch[c.Name] = c
	}
	x.signal()
}

// OnOccurrence is engine.Deps.OnOccurrence. It never blocks.
func (x *Exporter) OnOccurrence(occurrence engine.Exported) {
	x.qmu.Lock()
	defer x.qmu.Unlock()
	if x.closed {
		return
	}
	if x.nocc >= maxQueuedOccurrences {
		// Drop the oldest; the queue starts with it, or nearly.
		for i, it := range x.queue {
			if it.occurrence != nil {
				x.queue[i] = item{}
				x.nocc--
				break
			}
		}
		slog.Warn("sharing: too many occurrences waiting to be sent; dropped the oldest", "interface", x.iface)
	}
	x.nocc++
	x.queue = append(x.queue, item{occurrence: &occurrence})
	x.signal()
}

func (x *Exporter) signal() {
	select {
	case x.wake <- struct{}{}:
	default:
	}
}

// Close stops sending. Anything still queued is dropped.
func (x *Exporter) Close() {
	x.qmu.Lock()
	if x.closed {
		x.qmu.Unlock()
		return
	}
	x.closed = true
	x.queue, x.nocc = nil, 0
	close(x.done)
	x.qmu.Unlock()
	<-x.exited
}

func (x *Exporter) run() {
	defer close(x.exited)
	for {
		select {
		case <-x.wake:
		case <-x.done:
			return
		}
		for {
			x.qmu.Lock()
			if x.closed || len(x.queue) == 0 {
				x.qmu.Unlock()
				break
			}
			it := x.queue[0]
			x.queue[0] = item{}
			x.queue = x.queue[1:]
			if it.occurrence != nil {
				x.nocc--
			}
			x.qmu.Unlock()
			x.send(it)
		}
	}
}

func (x *Exporter) send(it item) {
	if it.empty() {
		return
	}
	x.emu.Lock()
	defer x.emu.Unlock()
	if it.occurrence != nil {
		s := encodeEntry(*it.occurrence)
		if err := x.conn.Emit(x.path, x.iface+"."+SignalOccurred, it.occurrence.Name, s); err != nil {
			slog.Debug("sharing: cannot send an occurrence", "error", err)
		}
		return
	}
	if it.removed != nil {
		// An empty entry says the name is not exported any more.
		out := make(map[string]string, len(it.removed))
		for _, name := range it.removed {
			out[name] = ""
		}
		if err := x.conn.Emit(x.path, x.iface+"."+SignalChanged, out); err != nil {
			slog.Debug("sharing: cannot send a removal", "error", err)
		}
		return
	}
	out := make(map[string]string, len(it.changes))
	x.smu.Lock()
	for name, c := range it.changes {
		if x.names == nil || x.names[name] {
			out[name] = encodeEntry(c)
		}
	}
	if len(out) > 0 {
		x.inflight = make(map[string]bool, len(out))
		for name := range out {
			x.inflight[name] = true
		}
	}
	x.smu.Unlock()
	if len(out) == 0 {
		return
	}
	err := x.conn.Emit(x.path, x.iface+"."+SignalChanged, out)
	if err != nil {
		slog.Debug("sharing: cannot send a change", "error", err)
	}
	// Exports() answers from published, so it only takes what was sent. A
	// name a reload removed meanwhile stays removed.
	x.smu.Lock()
	x.inflight = nil
	if err == nil {
		for name, s := range out {
			if x.names == nil || x.names[name] {
				x.published[name] = s
			}
		}
	}
	x.smu.Unlock()
}

// Reset tells the exporter what the engine exports now, from
// engine.Exports(). Call it once before the engine runs (and before the bus
// name is claimed), so that a fact that is exported but not known yet reads
// as having no value rather than as not exported, and again after each
// reload, on the engine goroutine (engine.Do), so that names the config no
// longer exports disappear from Exports() and are announced as removed: an
// ExportsChanged entry with an empty string.
func (x *Exporter) Reset(exports []engine.Exported) {
	names := make(map[string]bool, len(exports))
	for _, e := range exports {
		names[e.Name] = true
	}
	x.smu.Lock()
	first := x.names == nil
	var removed []string
	for name := range x.published {
		if !names[name] {
			delete(x.published, name)
			removed = append(removed, name)
		}
	}
	// A name being sent right now may already be known to importers.
	for name := range x.inflight {
		if !names[name] {
			if _, listed := x.published[name]; !listed && !slices.Contains(removed, name) {
				removed = append(removed, name)
			}
		}
	}
	var added []engine.Exported
	for _, e := range exports {
		if first {
			if _, ok := x.published[e.Name]; !ok {
				x.published[e.Name] = encodeEntry(e)
			}
		} else if !x.names[e.Name] {
			added = append(added, e)
		}
	}
	x.names = names
	x.smu.Unlock()
	sort.Strings(removed)
	if len(removed) > 0 {
		x.qmu.Lock()
		if !x.closed {
			x.queue = append(x.queue, item{removed: removed})
			x.signal()
		}
		x.qmu.Unlock()
	}
	// A name that is new to the exporter is announced like any change.
	x.OnExport(added)
}

// encodeEntry returns the JSON of one export. A value the codec cannot
// carry is shared as having no value rather than not at all.
func encodeEntry(e engine.Exported) string {
	b, err := wshare.Encode(e)
	if err != nil {
		slog.Warn("sharing: cannot encode a value; sharing it as having none", "name", e.Name, "error", err)
		b, err = wshare.Encode(engine.Exported{Name: e.Name, Type: e.Type, Event: e.Event})
		if err != nil {
			return `{"has":false}`
		}
	}
	return string(b)
}

// Snapshot returns what Exports answers: the JSON of every export, by name,
// as of the changes sent so far. It waits for a bus write in progress, so do
// not call it on the engine goroutine.
func (x *Exporter) Snapshot() map[string]string {
	x.emu.Lock()
	defer x.emu.Unlock()
	x.smu.Lock()
	defer x.smu.Unlock()
	out := make(map[string]string, len(x.published))
	for k, v := range x.published {
		out[k] = v
	}
	return out
}

func (x *Exporter) exports() (map[string]string, *dbus.Error) {
	x.qmu.Lock()
	closed := x.closed
	x.qmu.Unlock()
	if closed {
		return nil, dbus.NewError(x.iface+".Error", []any{"the exporter is stopping"})
	}
	return x.Snapshot(), nil
}

// Methods returns the exported method table, for applications that serve
// more methods on the same path and interface (the bus allows one object per
// path and interface; see ipc.Serve).
func (x *Exporter) Methods() map[string]any {
	return map[string]any{MethodExports: x.exports}
}

// Members returns the introspection XML of the methods and signals.
func (x *Exporter) Members() string { return Members }

// Serve exports the object on its own and answers introspection for it. Use
// it when nothing else is served on the same path and interface. It does not
// claim a bus name.
func (x *Exporter) Serve() error {
	if err := x.conn.ExportMethodTable(x.Methods(), x.path, x.iface); err != nil {
		return fmt.Errorf("export %s: %w", x.iface, err)
	}
	return x.conn.Export(introspect.Introspectable(InterfaceXML(x.iface)), x.path, "org.freedesktop.DBus.Introspectable")
}

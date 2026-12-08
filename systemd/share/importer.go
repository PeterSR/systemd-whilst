package share

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/plugin"
)

// Address says where an exporter is on a bus.
type Address struct {
	// Bus is bus.Session (the default) or bus.System.
	Bus string
	// Name is the exporter's well-known bus name.
	Name string
	Path dbus.ObjectPath
	// Iface is the interface name the exporter serves.
	Iface string
}

// busName returns the bus the address is on: "", "session" and "user" mean
// the session bus, "system" the system bus. Anything else is returned as it
// is, and valid reports it.
func (a Address) busName() string {
	switch a.Bus {
	case "", bus.Session, "user":
		return bus.Session
	}
	return a.Bus
}

func (a Address) valid() bool {
	b := a.busName()
	return b == bus.Session || b == bus.System
}

// WhilstAddress is where a running whilst exports its facts.
func WhilstAddress() Address {
	return Address{Bus: bus.Session, Name: ipc.Name, Path: ipc.Path, Iface: ipc.Iface}
}

// maxEntryBytes bounds the JSON of one shared entry the importer reads.
const maxEntryBytes = 1 << 20

// Importer builds the sources of import facts. One subscription and one
// Exports() call serve every import fact of the same exporter, and the
// subscriptions end with the last fact that uses them. Use one Importer for
// the life of the engine: engine reloads replace the sources, and the
// importer keeps what it already knows across them.
type Importer struct {
	hub   *bus.Hub
	addrs map[string]Address
	// seq orders the updates of all links, so that a source replaced by a
	// reload never sends an update the engine would drop as older than
	// one it already took.
	seq atomic.Int64

	grace time.Duration // how long a link outlives its last source
	// retryBase is the first delay before a failed owner lookup is asked
	// again; lookup replaces the bus call, for tests.
	retryBase time.Duration
	lookup    func(ctx context.Context, a Address) (string, error)

	mu    sync.Mutex
	links map[Address]*link
}

// NewImporter returns an importer that finds exporters by the name a config
// gives in `from`. The name "whilst" means a running whilst unless addrs
// says otherwise.
func NewImporter(hub *bus.Hub, addrs map[string]Address) *Importer {
	m := map[string]Address{"whilst": WhilstAddress()}
	for k, v := range addrs {
		m[k] = v
	}
	im := &Importer{hub: hub, addrs: m, links: map[Address]*link{}, grace: defaultLinkGrace, retryBase: time.Second}
	// Sequence 0 means "unordered" to the engine, so the first call's
	// reply must not carry it.
	im.seq.Store(1)
	return im
}

// defaultLinkGrace is how long a link outlives its last source. A reload
// replaces every source, and the link they share is reused if the new ones
// start within this time.
const defaultLinkGrace = 5 * time.Second

// New builds the source of an import fact, or returns nil for a fact of
// another kind. An exporter name that is not known gives a source that
// reports the fact as gone, with the reason.
func (im *Importer) New(f *config.Fact) (plugin.Source, error) {
	spec, ok := f.Spec.(config.ImportSpec)
	if !ok || f.Kind != config.SrcImport {
		return nil, nil
	}
	s := &importSource{im: im, fact: f.Name, from: spec.From, remote: spec.Fact, event: f.Event}
	addr, ok := im.addrs[spec.From]
	if !ok {
		names := make([]string, 0, len(im.addrs))
		for k := range im.addrs {
			names = append(names, k)
		}
		sort.Strings(names)
		s.unknown = fmt.Sprintf("no exporter named %q is configured (known: %s)", spec.From, strings.Join(names, ", "))
		return s, nil
	}
	if !addr.valid() {
		s.unknown = fmt.Sprintf("exporter %q is on an unknown bus %q (use session or system)", spec.From, addr.Bus)
		return s, nil
	}
	s.addr = addr
	return s, nil
}

// Factory returns New as an engine source factory.
func (im *Importer) Factory() func(*config.Fact) (plugin.Source, error) { return im.New }

// acquire returns the link to an exporter, starting it if it is new.
func (im *Importer) acquire(a Address) (*link, error) {
	a.Bus = a.busName() // "" and "session" are one bus
	im.mu.Lock()
	defer im.mu.Unlock()
	if l := im.links[a]; l != nil {
		l.refs++
		if l.idle != nil {
			l.idle.Stop()
			l.idle = nil
		}
		return l, nil
	}
	l, err := newLink(im, a)
	if err != nil {
		return nil, err
	}
	l.refs = 1
	im.links[a] = l
	return l, nil
}

// release gives a source's hold on a link back. The link stays for linkGrace
// in case a reload starts new sources for the same exporter.
func (im *Importer) release(l *link) {
	im.mu.Lock()
	defer im.mu.Unlock()
	l.refs--
	if l.refs > 0 || im.links[l.addr] != l {
		return
	}
	var t *time.Timer
	t = time.AfterFunc(im.grace, func() {
		im.mu.Lock()
		if l.refs > 0 || l.idle != t || im.links[l.addr] != l {
			im.mu.Unlock()
			return
		}
		delete(im.links, l.addr)
		im.mu.Unlock()
		l.stop()
	})
	l.idle = t
}

// importSource is the source of one import fact.
type importSource struct {
	im      *Importer
	fact    string
	from    string
	remote  string
	event   bool
	addr    Address
	unknown string // why the exporter name is not usable, if so

	link atomic.Pointer[link]
}

func (s *importSource) Describe() string {
	state := "not started"
	if l := s.link.Load(); l != nil {
		state = "exporter not running"
		if l.running.Load() {
			state = "exporter running"
		}
	}
	if s.unknown != "" {
		state = "unknown exporter"
	}
	return fmt.Sprintf("%s from %s (%s)", s.remote, s.from, state)
}

// Refresh does nothing: an exporter pushes its changes.
func (s *importSource) Refresh() {}

func (s *importSource) Start(ctx context.Context, emit func(plugin.Update)) error {
	if s.unknown != "" {
		go emit(plugin.Update{Fact: s.fact, Gone: s.unknown})
		return nil
	}
	l, err := s.im.acquire(s.addr)
	if err != nil {
		return err
	}
	s.link.Store(l)
	r := &reg{src: s, ctx: ctx, emit: emit}
	l.push(evAdd{r})
	go func() {
		<-ctx.Done()
		l.push(evRemove{r})
		s.im.release(l)
	}()
	return nil
}

// reg is one Start of a source.
type reg struct {
	src  *importSource
	ctx  context.Context
	emit func(plugin.Update)
}

func (r *reg) send(u plugin.Update, seq int64) {
	if r.ctx.Err() != nil {
		return
	}
	u.Fact, u.Seq = r.src.fact, seq
	r.emit(u)
}

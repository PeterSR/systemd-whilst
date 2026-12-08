package share

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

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

func (a Address) busName() string {
	if a.Bus == "" {
		return bus.Session
	}
	return a.Bus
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
	return &Importer{hub: hub, addrs: m, links: map[Address]*link{}}
}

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
	s.addr = addr
	return s, nil
}

// Factory returns New as an engine source factory.
func (im *Importer) Factory() func(*config.Fact) (plugin.Source, error) { return im.New }

// acquire returns the link to an exporter, starting it if it is new.
func (im *Importer) acquire(a Address) (*link, error) {
	im.mu.Lock()
	defer im.mu.Unlock()
	if l := im.links[a]; l != nil {
		l.refs++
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

func (im *Importer) release(l *link) {
	im.mu.Lock()
	l.refs--
	last := l.refs == 0
	if last && im.links[l.addr] == l {
		delete(im.links, l.addr)
	}
	im.mu.Unlock()
	if last {
		l.stop()
	}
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

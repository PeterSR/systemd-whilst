package share

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/plugin"
	wshare "github.com/PeterSR/whilst/share"
	"github.com/PeterSR/whilst/value"
)

// entry is what is known about one exported name: its JSON as the exporter
// last sent it. An empty raw means the name is not exported. It is decoded
// when delivered, because the reason a source reports depends on which
// exporter name it was configured with.
type entry struct {
	raw string
}

// How a delivery counts for an event fact.
const (
	// modeChange is an entry of an ExportsChanged signal: an occurrence
	// when the importing fact is an event and the export is not.
	modeChange = iota
	// modeResync is a value read from an Exports() reply, or handed again
	// to a source that was added later. It is never an occurrence.
	modeResync
	// modeOccurred is an Occurred signal.
	modeOccurred
)

// Events the link's worker handles, in the order they happened.
type (
	evAdd    struct{ r *reg }
	evRemove struct{ r *reg }
	evOwner  struct {
		owner   string
		initial bool // the answer to the first lookup, not a change
	}
	evSignal struct {
		member string
		body   []any
	}
	evReply struct {
		gen     int
		before  int64
		entries map[string]string
		err     error
	}
	evRetry struct{ gen int }
)

// link is everything the import facts of one exporter share: its
// subscription, its owner, the Exports() call and what it answered. A single
// worker goroutine owns the state below, so nothing in it needs a lock; the
// bus callbacks only queue events.
type link struct {
	im   *Importer
	addr Address
	refs int         // guarded by im.mu
	idle *time.Timer // guarded by im.mu; set while no source uses the link

	ctx    context.Context
	cancel context.CancelFunc
	undo   []func()

	qmu   sync.Mutex
	queue []any
	wake  chan struct{}

	running   atomic.Bool // the exporter has an owner; for Describe
	ownerSeen atomic.Bool // a change of owner arrived, so the first lookup is moot

	// Worker state.
	regs        map[*reg]struct{}
	owner       string
	ownerKnown  bool
	ownerEvents int
	gen         int // changes with the owner
	loaded      bool
	tooOld      bool // the owner has no Exports method
	inflight    bool
	failures    int
	state       map[string]entry
	touched     map[string]int64 // the seq of the last signal about a name
}

func newLink(im *Importer, a Address) (*link, error) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &link{
		im: im, addr: a, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1),
		regs: map[*reg]struct{}{}, state: map[string]entry{}, touched: map[string]int64{},
	}
	b := a.busName()
	// Subscribe first, so nothing sent between the lookups below and the
	// call is missed. The hub matches the sender by the name's current
	// owner, so another program that sends the same signals does not count.
	undoSig, err := im.hub.Subscribe(b, bus.Match{
		Sender: a.Name, Path: string(a.Path), Interface: a.Iface,
	}, l.onSignal)
	if err != nil {
		cancel()
		return nil, err
	}
	l.undo = append(l.undo, undoSig)
	undoOwner, err := im.hub.WatchOwner(b, a.Name, func(owner string) {
		l.ownerSeen.Store(true)
		l.push(evOwner{owner: owner})
	})
	if err != nil {
		undoSig()
		cancel()
		return nil, err
	}
	l.undo = append(l.undo, undoOwner)
	go l.run()
	go l.lookupOwner()
	return l, nil
}

func (l *link) stop() {
	l.cancel()
	for _, u := range l.undo {
		u()
	}
}

func (l *link) push(ev any) {
	l.qmu.Lock()
	l.queue = append(l.queue, ev)
	l.qmu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *link) onSignal(sig *dbus.Signal) {
	prefix := l.addr.Iface + "."
	if len(sig.Name) <= len(prefix) || sig.Name[:len(prefix)] != prefix {
		return
	}
	l.push(evSignal{member: sig.Name[len(prefix):], body: sig.Body})
}

// lookupOwner asks who has the name now, in case it was already running.
// Only an answer that nobody owns the name means "not running"; any other
// failure is asked again, with a growing delay, until it is answered or the
// link stops.
func (l *link) lookupOwner() {
	for failures := 0; ; failures++ {
		if l.ctx.Err() != nil || l.ownerSeen.Load() {
			return // stopped, or a change already told us
		}
		owner, err := l.im.getOwner(l.ctx, l.addr)
		switch {
		case err == nil:
		case isNoOwner(err):
			owner = ""
		default:
			slog.Debug("sharing: cannot look up the owner", "exporter", l.addr.Name, "error", err)
			select {
			case <-time.After(l.im.retryBase << min(failures, 5)):
				continue
			case <-l.ctx.Done():
				return
			}
		}
		l.push(evOwner{owner: owner, initial: true})
		return
	}
}

func isNoOwner(err error) bool {
	var de dbus.Error
	return errors.As(err, &de) && de.Name == "org.freedesktop.DBus.Error.NameHasNoOwner"
}

// getOwner asks the bus who owns the exporter's name.
func (im *Importer) getOwner(ctx context.Context, a Address) (string, error) {
	if im.lookup != nil {
		return im.lookup(ctx, a)
	}
	c, err := im.hub.Conn(a.busName())
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, bus.CallTimeout)
	defer cancel()
	var owner string
	err = c.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, a.Name).Store(&owner)
	return owner, err
}

func (l *link) run() {
	for {
		select {
		case <-l.wake:
		case <-l.ctx.Done():
			return
		}
		for {
			l.qmu.Lock()
			if len(l.queue) == 0 {
				l.qmu.Unlock()
				break
			}
			ev := l.queue[0]
			l.queue[0] = nil
			l.queue = l.queue[1:]
			l.qmu.Unlock()
			if l.ctx.Err() != nil {
				return
			}
			l.handle(ev)
		}
	}
}

func (l *link) handle(ev any) {
	switch ev.(type) {
	case evSignal, evReply, evOwner, evAdd:
		// Everything one signal or one reply tells the sources, or one
		// owner change, is evaluated together, so rules never see some
		// names changed without the others.
		defer l.im.hub.BeginBatch()()
	}
	switch ev := ev.(type) {
	case evAdd:
		l.regs[ev.r] = struct{}{}
		l.added(ev.r)
	case evRemove:
		delete(l.regs, ev.r)
	case evOwner:
		l.ownerChanged(ev)
	case evSignal:
		l.signal(ev)
	case evReply:
		l.reply(ev)
	case evRetry:
		if ev.gen == l.gen && l.owner != "" && !l.inflight && !l.loaded {
			l.call()
		}
	}
}

// added brings a new source up to date from what is already known.
func (l *link) added(r *reg) {
	switch {
	case !l.ownerKnown:
	case l.owner == "":
		r.send(plugin.Update{Gone: r.src.from + " is not running"}, l.im.seq.Add(1))
	default:
		if en, ok := l.state[r.src.remote]; ok {
			l.deliver(r, en.raw, modeResync, l.im.seq.Add(1))
		} else if l.tooOld {
			r.send(plugin.Update{Gone: r.src.from + " is too old to share facts"}, l.im.seq.Add(1))
		} else if l.loaded {
			l.deliver(r, "", modeResync, l.im.seq.Add(1))
		} else if !l.inflight {
			l.call()
		}
	}
}

func (l *link) ownerChanged(ev evOwner) {
	if ev.initial {
		if l.ownerEvents > 0 {
			return // a change came first, so this answer may be older
		}
	} else {
		l.ownerEvents++
	}
	if l.ownerKnown && ev.owner == l.owner {
		return
	}
	l.ownerKnown, l.owner = true, ev.owner
	l.gen++
	l.loaded, l.inflight, l.tooOld, l.failures = false, false, false, 0
	l.state = map[string]entry{}
	l.touched = map[string]int64{}
	l.running.Store(ev.owner != "")
	if ev.owner == "" {
		seq := l.im.seq.Add(1)
		for r := range l.regs {
			r.send(plugin.Update{Gone: r.src.from + " is not running"}, seq)
		}
		return
	}
	l.call()
}

// call asks the current owner for its exports, in the background. The
// answer is an event, with the sequence number the call started at.
func (l *link) call() {
	l.inflight = true
	gen, owner, before := l.gen, l.owner, l.im.seq.Load()
	go func() {
		ev := evReply{gen: gen, before: before}
		c, err := l.im.hub.Conn(l.addr.busName())
		if err == nil {
			ctx, cancel := context.WithTimeout(l.ctx, bus.CallTimeout)
			// Call the owner itself, so that the answer cannot come from
			// a later owner of the name.
			err = c.Object(owner, l.addr.Path).CallWithContext(ctx, l.addr.Iface+"."+MethodExports, 0).Store(&ev.entries)
			cancel()
		}
		ev.err = err
		if l.ctx.Err() == nil {
			l.push(ev)
		}
	}()
}

func (l *link) reply(ev evReply) {
	if ev.gen != l.gen {
		return // from an owner that is gone
	}
	l.inflight = false
	if ev.err != nil {
		var de dbus.Error
		if errors.As(ev.err, &de) && (de.Name == "org.freedesktop.DBus.Error.UnknownMethod" || de.Name == "org.freedesktop.DBus.Error.UnknownInterface") {
			// An exporter from before fact sharing. Asking again would
			// not help; a new owner is asked.
			l.tooOld = true
			seq := l.im.seq.Add(1)
			for r := range l.regs {
				r.send(plugin.Update{Gone: r.src.from + " is too old to share facts"}, seq)
			}
			return
		}
		l.failures++
		reason := fmt.Sprintf("cannot read what %s exports: %v", l.fromNames(), ev.err)
		slog.Debug("sharing: Exports() failed", "exporter", l.addr.Name, "error", ev.err)
		seq := l.im.seq.Add(1)
		for r := range l.regs {
			// A signal that arrived after the call started told this
			// source more than the failure does.
			if l.touched[r.src.remote] > ev.before {
				continue
			}
			r.send(plugin.Update{Gone: reason}, seq)
		}
		delay := time.Second << min(l.failures-1, 5)
		gen := l.gen
		time.AfterFunc(delay, func() {
			if l.ctx.Err() == nil {
				l.push(evRetry{gen: gen})
			}
		})
		return
	}
	l.loaded = true
	l.failures = 0
	// A signal that arrived after the call started is newer than the
	// answer, whatever order they reached us in. Every other name is kept,
	// held by a source yet or not, for the sources that join later.
	for name, raw := range ev.entries {
		if l.touched[name] <= ev.before {
			l.state[name] = entry{raw: raw}
		}
	}
	for r := range l.regs {
		name := r.src.remote
		if l.touched[name] > ev.before {
			continue
		}
		if _, ok := ev.entries[name]; !ok {
			l.state[name] = entry{}
		}
		l.deliver(r, l.state[name].raw, modeResync, ev.before)
	}
}

// fromNames names the exporter in a message: the first of the names the
// sources use for it, so that the message does not change from run to run.
func (l *link) fromNames() string {
	name := ""
	for r := range l.regs {
		if name == "" || r.src.from < name {
			name = r.src.from
		}
	}
	if name == "" {
		return l.addr.Name
	}
	return name
}

func (l *link) signal(ev evSignal) {
	switch ev.member {
	case SignalChanged:
		if len(ev.body) != 1 {
			return
		}
		changes, ok := ev.body[0].(map[string]string)
		if !ok {
			slog.Debug("sharing: ignored a malformed change", "exporter", l.addr.Name)
			return
		}
		// Remember every name, held by a source or not: a reply to a
		// call that started earlier must not overwrite it, and a source
		// that joins later starts from it.
		//
		// Known limit: an Exports() reply comes back on its own path, so
		// it can overtake older signals still waiting on the hub's
		// dispatch goroutine, and a value can then go new, old, new. The
		// signals that follow put it right, within milliseconds of
		// connecting.
		modes := make(map[string]int, len(changes))
		for name, raw := range changes {
			modes[name] = changeMode(l.state[name].raw, raw)
			l.touched[name] = l.im.seq.Add(1)
			l.state[name] = entry{raw: raw}
		}
		for r := range l.regs {
			name := r.src.remote
			if raw, ok := changes[name]; ok {
				l.deliver(r, raw, modes[name], l.touched[name])
			}
		}
	case SignalOccurred:
		if len(ev.body) != 2 {
			return
		}
		name, ok1 := ev.body[0].(string)
		raw, ok2 := ev.body[1].(string)
		if !ok1 || !ok2 {
			slog.Debug("sharing: ignored a malformed occurrence", "exporter", l.addr.Name)
			return
		}
		for r := range l.regs {
			if r.src.remote == name && r.src.event {
				l.deliver(r, raw, modeOccurred, l.im.seq.Add(1))
			}
		}
	}
}

// changeMode says whether an entry of ExportsChanged is a real change: the
// link held a value for the name from this owner, and the new one differs
// from it. A name that was absent, had no value, or only changed its change
// time or its provisional mark is a snapshot, as is a guess replaced by its
// first real reading and anything that does not decode (it is reported as
// gone anyway). Values compare as the engine compares them, so 80 and 80.0
// are equal.
func changeMode(oldRaw, newRaw string) int {
	if oldRaw == "" || len(oldRaw) > maxEntryBytes || len(newRaw) > maxEntryBytes {
		return modeResync
	}
	old, err := wshare.Decode([]byte(oldRaw))
	if err != nil || !old.Has || old.Provisional {
		// A guess replaced by its first real reading is no change.
		return modeResync
	}
	cur, err := wshare.Decode([]byte(newRaw))
	if err != nil || !cur.Has || value.Equal(value.Normalize(old.Value), value.Normalize(cur.Value)) {
		return modeResync
	}
	return modeChange
}

// deliver gives one source what the exporter said about its name. Values
// from ExportsChanged and Exports() are snapshots (share.Update): an event
// fact takes them without counting an occurrence, if the export is an event
// itself. A real change of a plain export counts as one occurrence of an
// event fact, but a value read by Exports() or handed again to a new source
// never does (modeResync). Only an Occurred signal is an occurrence
// (share.Occurrence), and only an event fact takes it. The change time is
// passed through as the exporter gave it.
func (l *link) deliver(r *reg, raw string, mode int, seq int64) {
	from, name := r.src.from, r.src.remote
	switch {
	case raw == "":
		r.send(plugin.Update{Gone: from + " does not export " + name}, seq)
		return
	case len(raw) > maxEntryBytes:
		r.send(plugin.Update{Gone: fmt.Sprintf("%s sent a value for %s that is too large (%d bytes)", from, name, len(raw))}, seq)
		return
	}
	e, err := wshare.Decode([]byte(raw))
	if err != nil {
		r.send(plugin.Update{Gone: fmt.Sprintf("%s sent a value for %s that cannot be read: %v", from, name, err)}, seq)
		return
	}
	if !e.Has {
		if e.Event {
			// An event that has not occurred is a state, not a failure.
			u := wshare.Update(r.src.fact, e)
			u.Gone = name + " has not occurred yet"
			r.send(u, seq)
			return
		}
		r.send(plugin.Update{Gone: fmt.Sprintf("%s has no value for %s", from, name)}, seq)
		return
	}
	switch mode {
	case modeOccurred:
		if r.src.event {
			r.send(wshare.Occurrence(r.src.fact, e), seq)
		}
	case modeResync:
		u := wshare.Update(r.src.fact, e)
		u.Snapshot = true
		r.send(u, seq)
	default:
		r.send(wshare.Update(r.src.fact, e), seq)
	}
}

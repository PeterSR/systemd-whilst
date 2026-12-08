package share

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/plugin"
	wshare "github.com/PeterSR/whilst/share"
)

// entry is what is known about one exported name.
type entry struct {
	exp  wshare.Exported
	gone string // when not empty the fact has no value, for this reason
}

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
	refs int // guarded by im.mu

	ctx    context.Context
	cancel context.CancelFunc
	undo   []func()

	qmu   sync.Mutex
	queue []any
	wake  chan struct{}

	running atomic.Bool // the exporter has an owner; for Describe

	// Worker state.
	regs        map[*reg]struct{}
	owner       string
	ownerKnown  bool
	ownerEvents int
	gen         int // changes with the owner
	loaded      bool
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
	undoOwner, err := im.hub.WatchOwner(b, a.Name, func(owner string) { l.push(evOwner{owner: owner}) })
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
func (l *link) lookupOwner() {
	c, err := l.im.hub.Conn(l.addr.busName())
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, bus.CallTimeout)
	defer cancel()
	var owner string
	if err := c.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, l.addr.Name).Store(&owner); err != nil {
		owner = ""
	}
	l.push(evOwner{owner: owner, initial: true})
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
			l.deliver(r, en, false, l.im.seq.Add(1))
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
	l.loaded, l.inflight, l.failures = false, false, 0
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
		l.failures++
		reason := fmt.Sprintf("cannot read what %s exports: %v", l.fromNames(), ev.err)
		slog.Debug("sharing: Exports() failed", "exporter", l.addr.Name, "error", ev.err)
		seq := l.im.seq.Add(1)
		for r := range l.regs {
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
	done := map[string]bool{}
	for r := range l.regs {
		name := r.src.remote
		if !done[name] {
			done[name] = true
			// A signal that arrived after the call started is newer than
			// the answer, whatever order they reached us in.
			if l.touched[name] <= ev.before {
				raw, ok := ev.entries[name]
				if !ok {
					l.state[name] = entry{gone: r.src.from + " does not export " + name}
				} else {
					l.state[name] = l.decode(r.src.from, name, raw)
				}
			}
		}
		if en, ok := l.state[name]; ok && l.touched[name] <= ev.before {
			l.deliver(r, en, false, ev.before)
		}
	}
}

func (l *link) fromNames() string {
	for r := range l.regs {
		return r.src.from
	}
	return l.addr.Name
}

func (l *link) decode(from, name, raw string) entry {
	if len(raw) > maxEntryBytes {
		return entry{gone: fmt.Sprintf("%s sent a value for %s that is too large (%d bytes)", from, name, len(raw))}
	}
	e, err := wshare.Decode([]byte(raw))
	if err != nil {
		return entry{gone: fmt.Sprintf("%s sent a value for %s that cannot be read: %v", from, name, err)}
	}
	return entry{exp: e}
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
		done := map[string]bool{}
		for r := range l.regs {
			name := r.src.remote
			raw, ok := changes[name]
			if !ok {
				continue
			}
			if !done[name] {
				done[name] = true
				seq := l.im.seq.Add(1)
				l.touched[name] = seq
				l.state[name] = l.decode(r.src.from, name, raw)
			}
			l.deliver(r, l.state[name], false, l.touched[name])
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
				l.deliver(r, l.decode(r.src.from, name, raw), true, l.im.seq.Add(1))
			}
		}
	}
}

// deliver gives one source what is known about its name. Values from
// Exports() and ExportsChanged are snapshots (share.Update): an event fact
// records them without counting an occurrence. Only an Occurred signal is an
// occurrence (share.Occurrence), and only an event fact takes it. The change
// time is passed through as the exporter gave it.
func (l *link) deliver(r *reg, en entry, occurred bool, seq int64) {
	if en.gone != "" {
		r.send(plugin.Update{Gone: en.gone}, seq)
		return
	}
	if !en.exp.Has {
		r.send(plugin.Update{Gone: fmt.Sprintf("%s has no value for %s", r.src.from, r.src.remote)}, seq)
		return
	}
	if occurred {
		if r.src.event {
			r.send(wshare.Occurrence(r.src.fact, en.exp), seq)
		}
		return
	}
	r.send(wshare.Update(r.src.fact, en.exp), seq)
}

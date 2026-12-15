package output

import (
	"sync/atomic"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
)

// GnomeWhats are the inhibit types that go to gnome-session instead of
// logind, with the flag each sets in org.gnome.SessionManager.Inhibit.
// GNOME's own idle handling (screen blank, lock and idle suspend in
// gsd-power) reads gnome-session's list and ignores logind's idle lock.
var GnomeWhats = map[string]uint32{
	"gnome-idle": 8,
}

const gnomeSessionManager = "org.gnome.SessionManager"

// GnomeLock is a held gnome-session inhibitor.
type GnomeLock interface {
	// Alive is false once gnome-session has restarted or gone, which
	// drops the inhibitor. It must be cheap.
	Alive() bool
	// Release lifts the inhibitor.
	Release()
}

// GnomeInhibitor takes gnome-session inhibitors. It is an interface so tests
// can fake gnome-session.
type GnomeInhibitor interface {
	Inhibit(flags uint32, why string) (GnomeLock, error)
}

// GnomeSession takes inhibitors from gnome-session over the session bus.
// gnome-session holds one for as long as the caller's bus connection lives,
// or until Uninhibit, and whilst keeps that connection for its whole life.
type GnomeSession struct{ Hub *bus.Hub }

func (g GnomeSession) Inhibit(flags uint32, why string) (GnomeLock, error) {
	c, err := g.Hub.Conn(bus.Session)
	if err != nil {
		return nil, err
	}
	l := &gnomeLock{hub: g.Hub}
	l.alive.Store(true)
	// Watch before the call, so a restart during it is not missed.
	cancel, err := g.Hub.WatchOwner(bus.Session, gnomeSessionManager, func(string) { l.alive.Store(false) })
	if err != nil {
		return nil, err
	}
	l.cancel = cancel
	if err := bus.Call(c, gnomeSessionManager, "/org/gnome/SessionManager", gnomeSessionManager+".Inhibit", "whilst", uint32(0), why, flags).Store(&l.cookie); err != nil {
		cancel()
		return nil, err
	}
	return l, nil
}

type gnomeLock struct {
	hub    *bus.Hub
	cookie uint32
	alive  atomic.Bool
	cancel func()
}

func (l *gnomeLock) Alive() bool { return l.alive.Load() }

func (l *gnomeLock) Release() {
	l.cancel()
	if !l.alive.Swap(false) {
		return // gnome-session already dropped it
	}
	if c, err := l.hub.Conn(bus.Session); err == nil {
		bus.Call(c, gnomeSessionManager, "/org/gnome/SessionManager", gnomeSessionManager+".Uninhibit", l.cookie)
	}
}

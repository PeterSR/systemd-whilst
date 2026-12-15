package output

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/plugin"
)

// InhibitWhats are the inhibit types: the lock types logind accepts, then
// the ones that go to gnome-session (GnomeWhats).
var InhibitWhats = []string{
	"shutdown", "sleep", "idle",
	"handle-power-key", "handle-suspend-key", "handle-hibernate-key",
	"handle-lid-switch", "handle-reboot-key",
	"gnome-idle",
}

// Locker takes a logind inhibitor lock. It is an interface so tests can fake
// logind.
type Locker interface {
	Inhibit(what, who, why, mode string) (*os.File, error)
}

// LogindLocker takes locks from logind over the system bus.
type LogindLocker struct{ Hub *bus.Hub }

// Inhibit calls org.freedesktop.login1.Manager.Inhibit and returns the lock's
// file descriptor. The lock is held until the file is closed.
func (l LogindLocker) Inhibit(what, who, why, mode string) (*os.File, error) {
	c, err := l.Hub.Conn(bus.System)
	if err != nil {
		return nil, err
	}
	var fd dbus.UnixFD
	err = bus.Call(c, "org.freedesktop.login1", "/org/freedesktop/login1", "org.freedesktop.login1.Manager.Inhibit", what, who, why, mode).Store(&fd)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "inhibitor:"+what), nil
}

// Inhibit holds one blocking logind lock covering the union of every matching
// rule's `inhibit` list, and one gnome-session inhibitor for the gnome-*
// types in it. When either set changes, the new lock is taken before the old
// one is released, so there is never a gap.
type Inhibit struct {
	locker Locker
	gnome  GnomeInhibitor

	file   *os.File
	whats  []string
	why    string
	wanted map[string][]string
	err    error

	glock  GnomeLock
	gwhats []string
	gwhy   string
	gerr   error
}

// NewInhibit returns the inhibit output. gnome may be nil where nothing
// applies the output (validation only).
func NewInhibit(l Locker, gnome GnomeInhibitor) *Inhibit { return &Inhibit{locker: l, gnome: gnome} }

func (*Inhibit) Name() string { return "inhibit" }

func (*Inhibit) Parse(raw any) (any, error) {
	list, err := config.StringList(raw)
	if err != nil {
		return nil, fmt.Errorf("inhibit: %w", err)
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("inhibit: list at least one lock type")
	}
	seen := map[string]bool{}
	var out []string
	for _, w := range list {
		if !contains(InhibitWhats, w) {
			return nil, fmt.Errorf("inhibit: unknown lock type %q (one of %s)", w, strings.Join(InhibitWhats, ", "))
		}
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out, nil
}

func (i *Inhibit) Reconcile(wants []plugin.Want) error {
	u := union(wants)
	i.wanted = u
	var whats, gwhats []string
	for _, w := range sortedKeys(u) {
		if _, ok := GnomeWhats[w]; ok {
			gwhats = append(gwhats, w)
		} else {
			whats = append(whats, w)
		}
	}
	return errors.Join(i.reconcileLogind(whats, u), i.reconcileGnome(gwhats, u))
}

// reason names the rules that want any of whats, for the lock's reason.
func reason(whats []string, u map[string][]string) string {
	var rules []string
	seen := map[string]bool{}
	for _, w := range whats {
		for _, r := range u[w] {
			if !seen[r] {
				seen[r] = true
				rules = append(rules, r)
			}
		}
	}
	return "whilst: " + strings.Join(rules, ", ")
}

func (i *Inhibit) reconcileLogind(whats []string, u map[string][]string) error {
	if len(whats) == 0 {
		i.release()
		i.err = nil
		return nil
	}
	why := reason(whats, u)
	// Re-take the lock when the rules behind it change too, so that
	// `systemd-inhibit --list` names the right ones.
	if i.file != nil && equalStrings(whats, i.whats) && why == i.why {
		i.err = nil
		return nil
	}
	f, err := i.locker.Inhibit(strings.Join(whats, ":"), "whilst", why, "block")
	if err != nil {
		// Keep the old lock: blocking too much beats blocking too little.
		i.err = fmt.Errorf("take %s lock: %w", strings.Join(whats, ":"), err)
		return i.err
	}
	old := i.file
	i.file, i.whats, i.why, i.err = f, whats, why, nil
	if old != nil {
		old.Close()
	}
	return nil
}

func (i *Inhibit) reconcileGnome(whats []string, u map[string][]string) error {
	if len(whats) == 0 {
		i.releaseGnome()
		i.gerr = nil
		return nil
	}
	why := reason(whats, u)
	// gnome-session drops the inhibitor when it restarts, so one that is no
	// longer alive is taken again.
	if i.glock != nil && i.glock.Alive() && equalStrings(whats, i.gwhats) && why == i.gwhy {
		i.gerr = nil
		return nil
	}
	if i.gnome == nil {
		i.gerr = fmt.Errorf("take %s inhibitor: no gnome-session", strings.Join(whats, ":"))
		return i.gerr
	}
	var flags uint32
	for _, w := range whats {
		flags |= GnomeWhats[w]
	}
	l, err := i.gnome.Inhibit(flags, why)
	if err != nil {
		i.gerr = fmt.Errorf("take %s inhibitor: %w", strings.Join(whats, ":"), err)
		return i.gerr
	}
	old := i.glock
	i.glock, i.gwhats, i.gwhy, i.gerr = l, whats, why, nil
	if old != nil {
		old.Release()
	}
	return nil
}

func (i *Inhibit) release() {
	if i.file != nil {
		i.file.Close()
	}
	i.file, i.whats, i.why = nil, nil, ""
}

func (i *Inhibit) releaseGnome() {
	if i.glock != nil {
		i.glock.Release()
	}
	i.glock, i.gwhats, i.gwhy = nil, nil, ""
}

func (i *Inhibit) Status() []plugin.Item {
	keys := map[string]bool{}
	for _, w := range append(append([]string{}, i.whats...), i.gwhats...) {
		keys[w] = true
	}
	for w := range i.wanted {
		keys[w] = true
	}
	var items []plugin.Item
	for _, w := range InhibitWhats {
		if !keys[w] {
			continue
		}
		it := plugin.Item{Key: w, WantedBy: i.wanted[w]}
		err := i.err
		if _, ok := GnomeWhats[w]; ok {
			it.Held = i.glock != nil && i.glock.Alive() && contains(i.gwhats, w)
			err = i.gerr
		} else {
			it.Held = i.file != nil && contains(i.whats, w)
		}
		if err != nil {
			it.Err = err.Error()
		}
		items = append(items, it)
	}
	return items
}

// The locks die with the process, so there is nothing to persist.
func (*Inhibit) Save() json.RawMessage      { return nil }
func (*Inhibit) Load(json.RawMessage) error { return nil }

func (i *Inhibit) Close() {
	i.release()
	i.releaseGnome()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

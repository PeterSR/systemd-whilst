package output

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/PeterSR/whilst/plugin"
)

type fakeLocker struct{ taken []string }

func (l *fakeLocker) Inhibit(what, who, why, mode string) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	r.Close()
	l.taken = append(l.taken, what)
	return w, nil
}

type fakeGnomeLock struct {
	flags    uint32
	why      string
	alive    bool
	released bool
}

func (l *fakeGnomeLock) Alive() bool { return l.alive && !l.released }
func (l *fakeGnomeLock) Release()    { l.released = true }

type fakeGnome struct {
	locks []*fakeGnomeLock
	fail  bool
}

func (g *fakeGnome) Inhibit(flags uint32, why string) (GnomeLock, error) {
	if g.fail {
		return nil, errors.New("no gnome-session")
	}
	l := &fakeGnomeLock{flags: flags, why: why, alive: true}
	g.locks = append(g.locks, l)
	return l, nil
}

// held lists the gnome locks not yet released, as "flags why".
func (g *fakeGnome) held() []*fakeGnomeLock {
	var out []*fakeGnomeLock
	for _, l := range g.locks {
		if !l.released {
			out = append(out, l)
		}
	}
	return out
}

func want(rule string, whats ...string) plugin.Want {
	return plugin.Want{Rule: rule, Claim: whats}
}

func TestInhibitParseGnome(t *testing.T) {
	i := NewInhibit(nil, nil)
	got, err := i.Parse([]any{"sleep", "gnome-idle"})
	if err != nil || strings.Join(got.([]string), ",") != "sleep,gnome-idle" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := i.Parse([]any{"gnome-sleep"}); err == nil || !strings.Contains(err.Error(), "gnome-idle") {
		t.Fatalf("unknown type: %v", err)
	}
}

// gnome-* types go to gnome-session, the others to logind, each with the
// reason naming only the rules that want it.
func TestInhibitSplitsGnome(t *testing.T) {
	l, g := &fakeLocker{}, &fakeGnome{}
	i := NewInhibit(l, g)
	if err := i.Reconcile([]plugin.Want{want("a", "sleep"), want("b", "gnome-idle")}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(l.taken, " ") != "sleep" {
		t.Fatalf("logind took %v", l.taken)
	}
	h := g.held()
	if len(h) != 1 || h[0].flags != 8 || h[0].why != "whilst: b" {
		t.Fatalf("gnome holds %+v", h)
	}
	for _, it := range i.Status() {
		if !it.Held || it.Err != "" {
			t.Fatalf("status %+v", it)
		}
	}
	// Nothing changed: nothing is taken again.
	if err := i.Reconcile([]plugin.Want{want("a", "sleep"), want("b", "gnome-idle")}); err != nil || len(g.locks) != 1 || len(l.taken) != 1 {
		t.Fatalf("re-took: %v, %d gnome, %v logind", err, len(g.locks), l.taken)
	}
	// Only the logind side wanted now: the gnome inhibitor is released.
	if err := i.Reconcile([]plugin.Want{want("a", "sleep")}); err != nil || len(g.held()) != 0 || len(l.taken) != 1 {
		t.Fatalf("after drop: %v, %d gnome held, %v logind", err, len(g.held()), l.taken)
	}
}

// A new inhibitor is taken before the old one goes, when the rules behind it
// change or gnome-session dropped it.
func TestInhibitGnomeRetake(t *testing.T) {
	g := &fakeGnome{}
	i := NewInhibit(&fakeLocker{}, g)
	i.Reconcile([]plugin.Want{want("a", "gnome-idle")})
	i.Reconcile([]plugin.Want{want("a", "gnome-idle"), want("b", "gnome-idle")})
	if len(g.locks) != 2 || !g.locks[0].released || g.locks[1].why != "whilst: a, b" {
		t.Fatalf("locks %+v %+v", g.locks[0], g.locks[1])
	}
	g.locks[1].alive = false // gnome-session restarted
	i.Reconcile([]plugin.Want{want("a", "gnome-idle"), want("b", "gnome-idle")})
	if len(g.locks) != 3 || len(g.held()) != 1 || !g.held()[0].Alive() {
		t.Fatalf("not re-taken after a restart: %d locks", len(g.locks))
	}
	i.Close()
	if len(g.held()) != 0 {
		t.Fatal("Close kept the gnome inhibitor")
	}
}

// A gnome-session failure keeps the old inhibitor and shows on the gnome
// item only.
func TestInhibitGnomeFailure(t *testing.T) {
	g := &fakeGnome{}
	i := NewInhibit(&fakeLocker{}, g)
	i.Reconcile([]plugin.Want{want("a", "gnome-idle")})
	g.fail = true
	err := i.Reconcile([]plugin.Want{want("a", "sleep", "gnome-idle"), want("b", "gnome-idle")})
	if err == nil || !strings.Contains(err.Error(), "take gnome-idle inhibitor") {
		t.Fatalf("error %v", err)
	}
	if len(g.held()) != 1 {
		t.Fatal("old inhibitor dropped on failure")
	}
	for _, it := range i.Status() {
		if (it.Key == "gnome-idle") != (it.Err != "") || !it.Held {
			t.Fatalf("status %+v", it)
		}
	}
	if err := NewInhibit(&fakeLocker{}, nil).Reconcile([]plugin.Want{want("a", "gnome-idle")}); err == nil {
		t.Fatal("no gnome inhibitor and no error")
	}
}

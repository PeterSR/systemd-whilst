package bus

import (
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"
)

// One signal handed to several subscribers is wrapped in one batch; a
// signal with a single subscriber is not.
func TestDispatchBatchesSubscribers(t *testing.T) {
	h := NewHub()
	h.closing = true // the channel closes at the end; do not report a lost bus
	var log []string
	h.SetBatch(func() func() {
		log = append(log, "begin")
		return func() { log = append(log, "end") }
	})
	c := &conn{name: System, subs: map[int]*sub{}, owners: map[string]string{}}
	m := Match{Interface: "org.example.I", Member: "Changed"}
	c.subs[0] = &sub{m: m, fn: func(*dbus.Signal) { log = append(log, "a") }}
	c.subs[1] = &sub{m: m, fn: func(*dbus.Signal) { log = append(log, "b") }}
	c.subs[2] = &sub{m: Match{Interface: "org.example.I", Member: "Other"}, fn: func(*dbus.Signal) { log = append(log, "c") }}

	ch := make(chan *dbus.Signal, 2)
	ch <- &dbus.Signal{Name: "org.example.I.Changed"}
	ch <- &dbus.Signal{Name: "org.example.I.Other"}
	close(ch)
	c.dispatch(ch, h)

	got := strings.Join(log, " ")
	if got != "begin a b end c" && got != "begin b a end c" {
		t.Fatalf("calls %q", got)
	}
}

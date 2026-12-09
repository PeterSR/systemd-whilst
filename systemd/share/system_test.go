package share

import (
	"testing"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
)

// Sharing over the system bus: a private daemon stands in for it, found
// through DBUS_SYSTEM_BUS_ADDRESS. The session bus points nowhere, so
// nothing can quietly use it.
func TestSharingOverSystemBus(t *testing.T) {
	addr := startBus(t)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", addr)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/session")

	sysAddr := testAddr
	sysAddr.Bus = bus.System

	hub := func() *bus.Hub {
		h := bus.NewHub()
		h.OnLost = func(b string, err error) { t.Errorf("lost the %s bus", b) }
		t.Cleanup(h.Close)
		return h
	}
	exp := startNodeOn(t, hub(), bus.System, exporterConfig, nil, "")
	exp.claim(t)
	exp.feed.send(t, plugin.Update{Fact: "a", Value: true})

	ihub := hub()
	imp := startNodeOn(t, ihub, bus.System, `
settle = "1s"
[fact.a]
import = "node"
type = "bool"
[fact.ev]
import = "node"
event = true
type = "int"
`, NewImporter(ihub, map[string]Address{"node": sysAddr}), "")

	if f := imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.HasValue }); f.Value != true {
		t.Fatalf("a: %+v", f)
	}
	exp.feed.send(t, plugin.Update{Fact: "a", Value: false})
	imp.waitFact(t, "a", func(f engine.FactStatus) bool { return f.HasValue && f.Value == false })

	exp.feed.send(t, plugin.Update{Fact: "ev", Value: int64(41)})
	imp.waitFact(t, "ev", func(f engine.FactStatus) bool { return f.HasValue && f.Value == int64(41) })
	exp.feed.send(t, plugin.Update{Fact: "ev", Value: int64(42)})
	imp.waitFact(t, "ev", func(f engine.FactStatus) bool { return f.Value == int64(42) })
}

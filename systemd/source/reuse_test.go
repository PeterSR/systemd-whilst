package source_test

import (
	"fmt"
	"testing"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/systemd-whilst/systemd/source"
	"github.com/PeterSR/whilst/config"
)

type psiSpec struct{ Field string }

func (s psiSpec) SourceKey() string { return "psi:" + s.Field }

// Another application registers these kinds beside its own, and the factory
// leaves facts of its kinds to it.
func TestReuseBesideOwnKinds(t *testing.T) {
	reg := config.NewRegistry()
	source.Register(reg)
	reg.AddFactKind(config.FactKind{Name: "psi", Rereadable: true, Parse: func(v any, _ map[string]any) (config.FactSpec, error) {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("psi must be a field name")
		}
		return psiSpec{s}, nil
	}})
	cfg, err := config.Parse(`
[fact.pressure]
psi = "memory.some.avg10"

[fact.ac]
file  = "/sys/class/power_supply/AC/online"
every = "10s"
`, reg)
	if err != nil {
		t.Fatal(err)
	}
	hub := bus.NewHub() // connects lazily: nothing here touches a bus
	defer hub.Close()
	newSource := source.Factory(hub)
	if s, err := newSource(cfg.Facts["pressure"]); s != nil || err != nil {
		t.Errorf("psi fact: %v, %v", s, err)
	}
	s, err := newSource(cfg.Facts["ac"])
	if err != nil || s == nil {
		t.Fatalf("file fact: %v, %v", s, err)
	}
	if d := s.Describe(); d == "" {
		t.Error("no description")
	}
}

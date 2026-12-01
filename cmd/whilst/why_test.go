package main

import (
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/plugin"
)

func TestDescribeOutputsSystemUnits(t *testing.T) {
	got := describeOutputs(map[string]any{
		"units":   []any{"a.service", map[string]any{"name": "b.service", "bus": "system"}, map[string]any{"name": "c.service", "bus": "user"}},
		"inhibit": "sleep",
	})
	if got != "inhibit=sleep units=a.service,system:b.service,c.service" {
		t.Fatalf("got %q", got)
	}
}

func TestWhySystemUnit(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st := &engine.Status{
		Now: now,
		Rules: []engine.RuleStatus{
			{Name: "sync", While: "home", Matched: true, Outputs: map[string]any{"units": []any{"b.service", map[string]any{"name": "b.service", "bus": "system"}}}},
		},
		Outputs: []engine.OutputStatus{{Output: "units", Items: []plugin.Item{
			{Key: "b.service", Held: true, WantedBy: []string{"sync"}, Note: "started by whilst"},
			{Key: "system:b.service", WantedBy: []string{"sync"}, Err: "not allowed: needs a polkit rule for this unit (denied)"},
		}}},
	}
	for _, target := range []string{"system:b.service", "units:system:b.service"} {
		var b strings.Builder
		if err := explain(&b, st, target); err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		out := b.String()
		if !strings.HasPrefix(out, "units system:b.service: wanted by sync but NOT held\n  error: not allowed: needs a polkit rule for this unit (denied)\n") || !strings.Contains(out, "rule sync matches") {
			t.Fatalf("%s:\n%s", target, out)
		}
	}
	var b strings.Builder
	if err := explain(&b, st, "b.service"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.String(), "units b.service: held, wanted by sync\n  started by whilst\n") {
		t.Fatalf("user unit:\n%s", b.String())
	}
	if err := explain(&b, st, "nope:b.service"); err == nil {
		t.Fatal("expected an error for an unknown target")
	}
}

func TestWhyCauseAndStateMachine(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st := &engine.Status{
		Now: now,
		Facts: []engine.FactStatus{
			{Name: "trip", Kind: "state_machine", Value: "waiting", HasValue: true, Changed: now.Add(-3 * time.Minute),
				Source: "state machine (2 transitions)",
				Transitions: []engine.TransitionStatus{
					{From: []string{"idle"}, To: "waiting", When: "hotspot"},
					{From: []string{"waiting"}, To: "settled", When: "base_seen", After: "15m0s", Error: "waiting for a first reading of base_seen"},
				}},
		},
		Rules: []engine.RuleStatus{
			{Name: "commute", While: "trip == 'waiting'", Matched: true, Since: now.Add(-3 * time.Minute), Facts: []string{"trip"},
				Cause: []plugin.Cause{{Fact: "ssid", From: `"home"`, To: `"phone"`}, {Fact: "trip", From: `"idle"`, To: `"waiting"`, By: "transition"}}},
		},
	}
	var b strings.Builder
	if err := explain(&b, st, "commute"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `  because ssid: "home" -> "phone"; trip: "idle" -> "waiting" (by transition)`) {
		t.Fatalf("rule:\n%s", b.String())
	}
	b.Reset()
	if err := explain(&b, st, "trip"); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`fact trip = "waiting", changed `,
		"  -> settled when base_seen, after 15m0s\n     cannot evaluate: waiting for a first reading of base_seen\n",
		"  read by rule commute\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "-> waiting") {
		t.Fatalf("shows a transition that does not leave the current state:\n%s", out)
	}
}

// An output item wins over a fact of the same name.
func TestWhyItemBeforeFact(t *testing.T) {
	st := &engine.Status{
		Now:   time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC),
		Facts: []engine.FactStatus{{Name: "idle", Value: true, HasValue: true}},
		Outputs: []engine.OutputStatus{{Output: "inhibit", Items: []plugin.Item{
			{Key: "idle", Held: true, WantedBy: []string{"r"}},
		}}},
	}
	var b strings.Builder
	if err := explain(&b, st, "idle"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.String(), "inhibit idle") {
		t.Fatalf("got:\n%s", b.String())
	}
}

func TestStatusShowsOnRules(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	st := &engine.Status{
		Now: now,
		Rules: []engine.RuleStatus{
			{Name: "dock-button", On: "button", While: "docked", Fired: now.Add(-2 * time.Minute)},
		},
	}
	var b strings.Builder
	printStatus(&b, st)
	out := b.String()
	if !strings.Contains(out, "~ dock-button [on button]") || !strings.Contains(out, "ran ") {
		t.Fatalf("status:\n%s", out)
	}
}

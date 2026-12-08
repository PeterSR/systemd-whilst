package ipc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/systemd-whilst/systemd/share"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
)

// whilst's own object serves the sharing members next to its own, and
// Status lists the exports.
func TestServeWithSharing(t *testing.T) {
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is not available")
	}
	sock := filepath.Join(t.TempDir(), "bus")
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1", "--address=unix:path="+sock)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Skip(err)
	}
	addr = strings.TrimSpace(addr)

	hub := bus.NewHubAt(addr)
	defer hub.Close()
	conn, err := hub.Conn(bus.Session)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "c.toml")
	if err := writeFile(cfgPath, "export = [\"x\"]\n[fact.x]\nstate = true\ninitial = 1\n"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, config.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	comp, err := engine.Compile(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	x := share.NewExporter(conn, ipc.Path, ipc.Iface)
	defer x.Close()
	e := engine.New(comp, engine.Deps{OnExport: x.OnExport, OnOccurrence: x.OnOccurrence})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = e.Run(ctx) }()
	if err := ipc.Serve(hub, e, nil, x); err != nil {
		t.Fatal(err)
	}

	client := bus.NewHubAt(addr)
	defer client.Close()
	cc, _ := client.Conn(bus.Session)
	obj := cc.Object(ipc.Name, ipc.Path)
	var xml string
	if err := obj.Call("org.freedesktop.DBus.Introspectable.Introspect", 0).Store(&xml); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"Status", "Ensure", "Exports", "ExportsChanged", "Occurred"} {
		if !strings.Contains(xml, `"`+m+`"`) {
			t.Errorf("introspection lacks %s", m)
		}
	}
	var raw string
	if err := obj.Call(ipc.Iface+".Status", 0).Store(&raw); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Exports []string `json:"exports"`
		Facts   []any    `json:"facts"`
	}
	if err := json.Unmarshal([]byte(raw), &st); err != nil || len(st.Exports) != 1 || st.Exports[0] != "x" || len(st.Facts) != 1 {
		t.Fatalf("status %s: %v", raw, err)
	}
	var m map[string]string
	deadline := time.Now().Add(5 * time.Second)
	for len(m) == 0 && time.Now().Before(deadline) {
		if err := obj.Call(ipc.Iface+".Exports", 0).Store(&m); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(m["x"], `"has":true`) {
		t.Fatalf("exports: %v", m)
	}
}

func writeFile(p, s string) error { return os.WriteFile(p, []byte(s), 0o600) }

type clashing struct{ name string }

func (c clashing) Methods() map[string]any { return map[string]any{c.name: func() {}} }
func (c clashing) Members() string         { return "" }

// An extension cannot replace a method whilst serves itself.
func TestServeRefusesAClashingExtension(t *testing.T) {
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is not available")
	}
	sock := filepath.Join(t.TempDir(), "bus")
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1", "--address=unix:path="+sock)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Skip(err)
	}
	hub := bus.NewHubAt(strings.TrimSpace(addr))
	defer hub.Close()
	for _, name := range []string{"Status", "Ensure", "Release", "Reload"} {
		err := ipc.Serve(hub, &engine.Engine{}, nil, clashing{name})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

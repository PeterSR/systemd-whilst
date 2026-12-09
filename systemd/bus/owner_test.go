package bus

import (
	"bufio"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// startDaemon runs a private bus and returns its address.
func startDaemon(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is not available")
	}
	sock := filepath.Join(t.TempDir(), "bus")
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1", "--address=unix:path="+sock)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start dbus-daemon: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || strings.TrimSpace(line) == "" {
		t.Skipf("dbus-daemon did not print an address: %v", err)
	}
	return strings.TrimSpace(line)
}

// A GetNameOwner error other than NameHasNoOwner leaves the owner unknown,
// so its signals are held back, and a background retry settles it, after
// which its signals arrive.
func TestOwnerLookupFailureIsRetried(t *testing.T) {
	addr := startDaemon(t)
	const name = "org.example.Sender"

	sender, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sender.Close() })
	if r, err := sender.RequestName(name, dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("cannot take %s: %v %v", name, r, err)
	}

	h := NewHubAt(addr)
	h.OnLost = func(b string, err error) { t.Errorf("lost the %s bus", b) }
	t.Cleanup(h.Close)
	c, err := h.get(Session)
	if err != nil {
		t.Fatal(err)
	}
	c.retryBase = 20 * time.Millisecond
	var calls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open) // a failing test must not leave the lookup blocked
	c.lookup = func(n string) (string, error) {
		if calls.Add(1) <= 2 {
			return "", errors.New("the bus is busy")
		}
		<-release
		return c.lookupOwner(n)
	}

	got := make(chan string, 10)
	cancel, err := h.Subscribe(Session, Match{Sender: name, Interface: "org.example.I", Member: "Ping"},
		func(s *dbus.Signal) { got <- s.Name })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)

	emit := func() {
		t.Helper()
		if err := sender.Emit("/org/example", "org.example.I.Ping"); err != nil {
			t.Fatal(err)
		}
	}
	// While the owner is unknown, the signal is held back.
	emit()
	select {
	case s := <-got:
		t.Fatalf("signal %s delivered while the owner was unknown", s)
	case <-time.After(300 * time.Millisecond):
	}
	c.mu.Lock()
	state := c.owners[name]
	c.mu.Unlock()
	if state != unknownOwner {
		t.Fatalf("owner = %q, want unknown", state)
	}
	// Let the retry through; the owner is then known and signals resume.
	open()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		state = c.owners[name]
		c.mu.Unlock()
		if state == sender.Names()[0] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("owner never settled, is %q after %d lookups", state, calls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() < 3 {
		t.Fatalf("%d lookups, want at least 3", calls.Load())
	}
	emit()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("signal did not arrive after the retry settled the owner")
	}
}

// NameHasNoOwner is an answer ("nobody"), not a failure: no retry.
func TestOwnerLookupNoOwnerIsNotRetried(t *testing.T) {
	addr := startDaemon(t)
	h := NewHubAt(addr)
	t.Cleanup(h.Close)
	c, err := h.get(Session)
	if err != nil {
		t.Fatal(err)
	}
	c.retryBase = 10 * time.Millisecond
	var calls atomic.Int32
	c.lookup = func(n string) (string, error) {
		calls.Add(1)
		return c.lookupOwner(n)
	}
	c.trackOwner("org.example.Nobody")
	time.Sleep(200 * time.Millisecond)
	c.mu.Lock()
	state, ok := c.owners["org.example.Nobody"]
	c.mu.Unlock()
	if !ok || state != "" || calls.Load() != 1 {
		t.Fatalf("owner %q (tracked %v) after %d lookups, want empty after 1", state, ok, calls.Load())
	}
}

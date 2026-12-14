package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/systemd-whilst/systemd/eventsvc"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/config"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/eventlog"
	"github.com/PeterSR/whilst/plugin"
)

func TestParseSince(t *testing.T) {
	now := time.UnixMilli(1_000_000_000)
	for _, c := range []struct {
		in, want string
		bad      bool
	}{
		{in: "5m", want: "@999700000"},
		{in: "1.5", want: "@994600000"},
		{in: "@123", want: "@123"},
		{in: "abc123:7", want: "abc123:7"},
		{in: "99999h", want: "@0"}, // before 1970 clamps
		{in: "-5m", bad: true},
		{in: "", bad: true},
		{in: "@", bad: true},
		{in: "@12x", bad: true},
		{in: "run:", bad: true},
		{in: "run:-1", bad: true},
		{in: "soon", bad: true},
		{in: "1e30", bad: true}, // would overflow a Duration
	} {
		got, err := parseSince(c.in, now)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("parseSince(%q) = %q, %v", c.in, got, err)
		}
	}
}

func TestSelectorFlags(t *testing.T) {
	var sf selectorFlags
	sf.add(`{"kind":"rule.match","name":"a=b"}`)
	sf.add(`[{"kind":"fact.value","state":"x"},{"kind":"rule.fired"}]`)
	sels, err := sf.parse([]string{"fact.value:env=A=b", "output.held:inhibit:sleep=held", "machine.moved:trip=home"})
	if err != nil {
		t.Fatal(err)
	}
	if len(sels) != 6 {
		t.Fatalf("%d selectors", len(sels))
	}
	if *sels[0].Name != "env" || *sels[0].State != "A=b" {
		t.Errorf("%+v", sels[0])
	}
	if *sels[1].Name != "inhibit:sleep" || *sels[1].State != "held" {
		t.Errorf("%+v", sels[1])
	}
	if *sels[3].Name != "a=b" {
		t.Errorf("%+v", sels[3])
	}
	for _, bad := range []string{"", "=x", ":x", "rule.fired=x", "rule.match:=x", "[", "rule.["} {
		var s selectorFlags
		if _, err := s.parse([]string{bad}); err == nil {
			t.Errorf("selector %q accepted", bad)
		}
	}
	var s selectorFlags
	s.add(`{"kind":"rule.match","bogus":1}`)
	if _, err := s.parse(nil); err == nil {
		t.Error("unknown JSON field accepted")
	}
	if filterJSON(nil) != "" {
		t.Error("empty filter is not empty")
	}
}

func TestFormatEvent(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	at := time.Date(2026, 12, 1, 9, 8, 7, 6_000_000, time.Local)
	for _, c := range []struct {
		ev   eventlog.Event
		want string
	}{
		{eventlog.Event{Time: at, Kind: "rule.match", Name: "r", Prev: "unmatched", State: "matched", Cause: "ac is true"},
			"09:08:07.006  rule.match       r  unmatched -> matched  (ac is true)"},
		{eventlog.Event{Time: at, Kind: "rule.match", Name: "t", ID: "t3", State: "matched"},
			"09:08:07.006  rule.match       t [t3]  (new) -> matched"},
		{eventlog.Event{Time: at, Kind: "rule.match", Name: "gone", Prev: "matched", State: "removed", Detail: map[string]any{"removed": true}},
			"09:08:07.006  rule.match       gone  removed (was matched)"},
		{eventlog.Event{Time: at, Kind: "rule.fired", Name: "r"}, "09:08:07.006  rule.fired       r"},
		{eventlog.Event{Time: at, Kind: "engine.started"}, "09:08:07.006  engine.started   -"},
		{eventlog.Event{Time: at, Kind: "fact.health", Name: "f", Prev: "ok", State: "ok"},
			"09:08:07.006  fact.health      f  ok (details changed)"},
		{eventlog.Event{Time: at, Kind: "fact.value", Name: "f", State: "removed"},
			"09:08:07.006  fact.value       f  (new) -> removed"}, // a value that reads "removed" is not a removal
		{eventlog.Event{Time: at, Kind: "fact.value", Name: "f\x1b[2J", State: "x"},
			`09:08:07.006  fact.value       "f\x1b[2J"  (new) -> x`},
		{eventlog.Event{Time: at.AddDate(0, 0, -2), Kind: "rule.fired", Name: "r"}, "2026-11-29 09:08:07  rule.fired       r"},
	} {
		if got := formatEvent(c.ev, now); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}

// --- end to end over a private bus ---

type e2e struct {
	t    *testing.T
	addr string
	e    *engine.Engine
	svc  *eventsvc.Service
}

func privateBus(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon is not available")
	}
	sock := filepath.Join(t.TempDir(), "bus")
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1", "--address=unix:path="+sock)
	// A killed test binary cannot run its cleanup: the kernel stops the bus.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Skip(err)
	}
	return strings.TrimSpace(addr)
}

const e2eConfig = "[fact.x]\nstate = true\ninitial = 0\n[fact.y]\nstate = true\ninitial = 0\n"

func newE2E(t *testing.T) *e2e {
	t.Helper()
	addr := privateBus(t)
	hub := bus.NewHubAt(addr)
	t.Cleanup(hub.Close)
	conn, err := hub.Conn(bus.Session)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "c.toml")
	if err := os.WriteFile(cfgPath, []byte(e2eConfig), 0o600); err != nil {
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
	svc := eventsvc.New(conn, ipc.Path, ipc.Iface, 0)
	e := engine.New(comp, engine.Deps{OnEvent: svc.OnEvent})
	svc.Bind(e)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = e.Run(ctx) }()
	if err := ipc.Serve(hub, e, nil, svc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return")
		}
		svc.Close()
	})
	return &e2e{t: t, addr: addr, e: e, svc: svc}
}

func (x *e2e) set(name string, v int64) {
	x.t.Helper()
	if !x.e.Do(func() { x.e.Apply(plugin.Update{Fact: name, Value: v}, time.Now()) }) {
		x.t.Fatal("engine stopped")
	}
}

// syncBuffer is a bytes.Buffer that a test can read while a command writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Len()
}

func (x *e2e) env() (cmdEnv, *syncBuffer, *syncBuffer) {
	var out, errw syncBuffer
	return cmdEnv{dial: func() (*ipc.Client, error) { return ipc.DialAt(x.addr) }, clk: realClock{}, out: &out, err: &errw}, &out, &errw
}

func TestE2EEventsLevelsAndCursor(t *testing.T) {
	x := newE2E(t)
	x.set("x", 1)
	env, out, _ := x.env()
	code, err := env.events(context.Background(), []string{"--levels", "fact.value:x"})
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if got := out.String(); !strings.Contains(got, "fact.value") || !strings.Contains(got, "x") || !strings.Contains(got, "1") || strings.Contains(got, " y ") {
		t.Fatalf("levels:\n%s", got)
	}

	env, out, _ = x.env()
	if code, err := env.events(context.Background(), []string{"--levels", "--json", "--selector-json", `{"kind":"fact.value","name":"y"}`}); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	var lv eventsvc.LevelsReply
	if err := json.Unmarshal([]byte(out.String()), &lv); err != nil {
		t.Fatal(err, out.String())
	}
	if len(lv.Levels) != 1 || lv.Levels[0].Name != "y" || lv.Run == "" {
		t.Fatalf("%+v", lv)
	}

	env, out, _ = x.env()
	if code, err := env.events(context.Background(), []string{"--cursor"}); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if _, err := eventlog.ParseCursor(strings.TrimSpace(out.String())); err != nil {
		t.Fatalf("cursor %q: %v", out.String(), err)
	}

	// The events themselves, once, and as JSON.
	env, out, _ = x.env()
	if code, err := env.events(context.Background(), []string{"--json", "fact.value:x=1"}); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	var ev eventlog.Event
	if err := json.Unmarshal(bytes.TrimSpace([]byte(out.String())), &ev); err != nil || ev.State != "1" || ev.Prev != "0" {
		t.Fatalf("%v: %q", err, out.String())
	}
}

func TestE2EEventsFlagErrors(t *testing.T) {
	x := newE2E(t)
	for _, args := range [][]string{
		{"--cursor", "--levels"},
		{"--levels", "--follow"},
		{"--levels", "--since", "5m"},
		{"--since", "nope"},
		{"rule.fired=x"},
	} {
		env, _, _ := x.env()
		if _, err := env.events(context.Background(), args); err == nil {
			t.Errorf("%v accepted", args)
		} else if _, ok := err.(usageError); !ok {
			t.Errorf("%v: %v is not a usage error", args, err)
		}
	}
}

func TestE2EWaitMatchesEventAfterCursor(t *testing.T) {
	x := newE2E(t)
	env, out, _ := x.env()
	if _, err := env.events(context.Background(), []string{"--cursor"}); err != nil {
		t.Fatal(err)
	}
	cursor := strings.TrimSpace(out.String())
	x.set("x", 5) // between the cursor and the wait
	env, out, _ = x.env()
	code, err := env.wait(context.Background(), []string{"fact.value:x=5", "--since", cursor, "--timeout", "10s"})
	if code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if !strings.Contains(out.String(), "0 -> 5") {
		t.Fatalf("output %q", out.String())
	}
}

func TestE2EWaitLiveEvent(t *testing.T) {
	x := newE2E(t)
	env, out, _ := x.env()
	type res struct {
		code int
		err  error
	}
	done := make(chan res, 1)
	go func() {
		c, err := env.wait(context.Background(), []string{"fact.value:y=9", "--timeout", "20s", "--json"})
		done <- res{c, err}
	}()
	// Keep changing y until the wait has seen it: it starts reading some time
	// after this goroutine, and an event before its cursor does not count.
	deadline := time.After(10 * time.Second)
	for v := int64(1); ; v++ {
		select {
		case r := <-done:
			if r.code != 0 || r.err != nil {
				t.Fatal(r.code, r.err)
			}
			var ev eventlog.Event
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out.String())), &ev); err != nil || ev.Name != "y" || ev.State != "9" {
				t.Fatalf("%v: %q", err, out.String())
			}
			return
		case <-deadline:
			t.Fatal("wait did not return")
		case <-time.After(20 * time.Millisecond):
			x.set("y", 8+v%2) // 9, 8, 9, ... so every other change is a match
		}
	}
}

func TestE2EWaitLevelAlreadySatisfiedAndTimeout(t *testing.T) {
	x := newE2E(t)
	x.set("x", 3)
	env, out, _ := x.env()
	code, err := env.wait(context.Background(), []string{"fact.value:x=3", "--level"})
	if code != 0 || err != nil || !strings.Contains(out.String(), "fact.value") {
		t.Fatal(code, err, out.String())
	}
	// A level that does not hold and nothing changes: exit 1.
	env, out, errw := x.env()
	code, err = env.wait(context.Background(), []string{"fact.value:x=4", "--level", "--timeout", "100ms"})
	if code != 1 || err != nil || out.Len() != 0 || !strings.Contains(errw.String(), "timed out") {
		t.Fatal(code, err, out.String(), errw.String())
	}
	// Plain wait for the same value: it already holds but is not an event.
	env, _, _ = x.env()
	code, err = env.wait(context.Background(), []string{"fact.value:x=3", "--timeout", "100ms"})
	if code != 1 || err != nil {
		t.Fatal(code, err)
	}
}

func TestE2EWaitErrorsExit2(t *testing.T) {
	x := newE2E(t)
	for _, args := range [][]string{
		nil,              // no selector
		{"rule.fired=x"}, // state on an edge kind
		{"fact.value:x=1", "--level", "--since", "5m"}, // both
		{"fact.value:x=1", "--since", "garbage"},
		{"fact.value:x=1", "--timeout", "soon"},
		{"fact.value:x=1", "--timeout", "-1s"},
		{"fact.value:x=1", "--selector-json", "{"},
	} {
		env, _, _ := x.env()
		code, err := env.wait(context.Background(), append([]string{"--timeout", "100ms"}, args...))
		if code != 2 || err == nil {
			t.Errorf("%v: code %d, err %v", args, code, err)
		}
	}
	// A cursor past the newest event is rejected by the daemon: exit 2.
	env, _, _ := x.env()
	cl, _ := ipc.DialAt(x.addr)
	lv, _ := cl.Levels()
	cl.Close()
	c, _ := eventlog.ParseCursor(lv.Cursor)
	code, err := env.wait(context.Background(), []string{"fact.value:x=1", "--since", eventlog.Cursor{Run: c.Run, Seq: c.Seq + 100}.String(), "--timeout", "1s"})
	if code != 2 || err == nil {
		t.Fatal(code, err)
	}
}

func TestE2EWaitNotRunningExits2(t *testing.T) {
	addr := privateBus(t)
	var out, errw syncBuffer
	env := cmdEnv{dial: func() (*ipc.Client, error) { return ipc.DialAt(addr) }, clk: realClock{}, out: &out, err: &errw}
	code, err := env.wait(context.Background(), []string{"rule.fired", "--timeout", "1s"})
	if code != 2 || err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatal(code, err)
	}
}

func TestE2EEventsFollowDeliversAndStopsOnCancel(t *testing.T) {
	x := newE2E(t)
	env, out, _ := x.env()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		c, _ := env.events(ctx, []string{"--follow", "--json", "fact.value:y"})
		done <- c
	}()
	// Change y until the follower has printed one (it may start reading after the first).
	for v := int64(1); !strings.Contains(out.String(), `"state":"`); v++ {
		x.set("y", v)
		time.Sleep(20 * time.Millisecond)
		if v > 400 {
			t.Fatal("no event followed")
		}
	}
	cancel()
	if c := <-done; c != 130 {
		t.Fatal(c)
	}
}

func TestCleanQuotesLineSeparatorsAndBidiControls(t *testing.T) {
	for _, s := range []string{"a\u2028b", "a\u2029b", "a\u202eb", "a\u202ab", "a\u2066b", "a\u2069b", "a\x1bb"} {
		if got := clean(s); got == s || !strings.HasPrefix(got, `"`) {
			t.Errorf("clean(%q) = %q, not quoted", s, got)
		}
	}
	for _, s := range []string{"plain", "blåbær", "日本語", "a​b"[:1]} {
		if got := clean(s); got != s {
			t.Errorf("clean(%q) = %q", s, got)
		}
	}
}

func TestNameWithIDIsUnambiguous(t *testing.T) {
	for _, c := range []struct{ name, id, want string }{
		{"r", "", "r"}, {"t", "t3", "t [t3]"}, {"", "t3", "[t3]"}, {"", "", "-"}, {"a#b", "", "a#b"},
		// Names that read like the other forms are quoted.
		{"x [y]", "", `"x [y]"`}, {"x [y]", "t3", `"x [y]" [t3]`}, {"-", "", `"-"`}, {"[t3]", "", `"[t3]"`}, {`"q"`, "", `"\"q\""`},
		// Controls are quoted in the name only, so these two differ.
		{"a\x01b [t3]", "", `"a\x01b [t3]"`}, {"a\x01b", "t3", `"a\x01b" [t3]`},
	} {
		if got := nameWithID(c.name, c.id); got != c.want {
			t.Errorf("nameWithID(%q, %q) = %q, want %q", c.name, c.id, got, c.want)
		}
	}
}

func TestJSONOutputIsNotHTMLEscaped(t *testing.T) {
	var b bytes.Buffer
	if err := writeJSON(&b, eventlog.Event{Kind: "fact.value", Name: "a<b>&c"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), `"a<b>&c"`) || !strings.HasSuffix(b.String(), "\n") {
		t.Fatalf("%q", b.String())
	}
}

func TestSelectorLongerThanLogStringsIsRejected(t *testing.T) {
	long := strings.Repeat("x", eventlog.MaxString+1)
	for _, pos := range []string{"fact.value:" + long, "fact.value=" + long} {
		var s selectorFlags
		if _, err := s.parse([]string{pos}); err == nil || !strings.Contains(err.Error(), "never match") {
			t.Errorf("%.30s...: %v", pos, err)
		}
	}
	for _, j := range []string{`{"kind":"fact.value","name":"` + long + `"}`, `{"kind":"fact.value","state":"` + long + `"}`} {
		var s selectorFlags
		s.add(j)
		if _, err := s.parse(nil); err == nil || !strings.Contains(err.Error(), "never match") {
			t.Errorf("%.40s...: %v", j, err)
		}
	}
	var s selectorFlags
	if _, err := s.parse([]string{"fact.value:" + long[:eventlog.MaxString] + "=" + long[:eventlog.MaxString]}); err != nil {
		t.Errorf("selector at the limit: %v", err)
	}
}

func TestE2EWaitTimeoutThatRoundsToZeroIsRejected(t *testing.T) {
	x := newE2E(t)
	for _, tm := range []string{"0.00000000000001", "1e-20"} {
		env, _, _ := x.env()
		// Its own deadline, so a missing check fails fast instead of waiting forever.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		code, err := env.wait(ctx, []string{"fact.value:x=1", "--timeout", tm})
		cancel()
		if code != 2 || err == nil || !strings.Contains(err.Error(), "--timeout") {
			t.Errorf("%s: code %d, err %v", tm, code, err)
		}
	}
	// A literal zero still means no limit (an event after the cursor ends it).
	env, out, _ := x.env()
	if _, err := env.events(context.Background(), []string{"--cursor"}); err != nil {
		t.Fatal(err)
	}
	cursor := strings.TrimSpace(out.String())
	x.set("x", 7)
	for _, tm := range []string{"0", "0s", "0.0", "0e5"} {
		env, _, _ := x.env()
		if code, err := env.wait(context.Background(), []string{"fact.value:x=7", "--since", cursor, "--timeout", tm}); code != 0 || err != nil {
			t.Errorf("%s: code %d, err %v", tm, code, err)
		}
	}
}

// hangingBus is a private bus with a whilst that never answers Events or
// Levels. called gets a value for each call that arrived.
func hangingBus(t *testing.T) (addr string, called <-chan struct{}) {
	t.Helper()
	addr = privateBus(t)
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release); conn.Close() })
	seen := make(chan struct{}, 16)
	hang := func() {
		select {
		case seen <- struct{}{}:
		default:
		}
		<-release
	}
	if err := conn.ExportMethodTable(map[string]any{
		"Events": func(string, string, uint32) (string, *dbus.Error) { hang(); return "", nil },
		"Levels": func() (string, *dbus.Error) { hang(); return "", nil },
	}, ipc.Path, ipc.Iface); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.RequestName(ipc.Name, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	return addr, seen
}

// H2: the client calls give up when their context ends, even if whilst never
// answers.
func TestClientCallsHonorContext(t *testing.T) {
	addr, _ := hangingBus(t)
	cl, err := ipc.DialAt(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for name, call := range map[string]func(context.Context) error{
		"Events": func(ctx context.Context) error { _, err := cl.EventsContext(ctx, "", "", 0); return err },
		"Levels": func(ctx context.Context) error { _, err := cl.LevelsContext(ctx); return err },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		done := make(chan error, 1)
		go func() { done <- call(ctx) }()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s did not return when its context ended", name)
		}
		cancel()
	}
}

// The loop's adapter passes its context to the real client: against a whilst
// that never answers, wait times out (exit 1) and a follow stops on cancel.
func TestClientAPIHonorsContextAgainstHangingWhilst(t *testing.T) {
	addr, _ := hangingBus(t)
	cl, err := ipc.DialAt(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	f := &feed{api: clientAPI{cl}, clk: realClock{}, notice: func(string) {}}
	for _, since := range []string{"", "a:0"} { // the hang is in Levels, then in Events
		done := make(chan int, 1)
		go func() {
			c, _ := runWait(context.Background(), f, waitOpts{sels: sel(t, "rule.fired"), since: since, timeout: 200 * time.Millisecond}, &bytes.Buffer{})
			done <- c
		}()
		select {
		case c := <-done:
			if c != 1 {
				t.Errorf("since %q: exit %d, want 1", since, c)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("since %q: wait did not time out", since)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.run(ctx, readSpec{since: "a:0", onEvent: noEvent}) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop on cancel")
	}
}

// The real signal wiring: a wait stuck on a whilst that never answers ends
// with exit code 143 soon after SIGTERM. The test binary runs itself as the
// command.
func TestSignalHelperProcess(t *testing.T) {
	addr := os.Getenv("WHILST_TEST_SIGNAL_ADDR")
	if addr == "" {
		t.Skip("helper process of TestSIGTERMEndsWaitWith143")
	}
	ctx, stop, st := signalContext()
	defer stop()
	env := cmdEnv{dial: func() (*ipc.Client, error) { return ipc.DialAt(addr) }, clk: realClock{}, out: os.Stdout, err: os.Stderr, sigCode: st.code}
	code, _ := env.wait(ctx, []string{"rule.fired", "--timeout", "1h"})
	os.Exit(code)
}

func TestSIGTERMEndsWaitWith143(t *testing.T) {
	addr, called := hangingBus(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSignalHelperProcess$")
	cmd.Env = append(os.Environ(), "WHILST_TEST_SIGNAL_ADDR="+addr)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	select {
	case <-called:
	case <-time.After(10 * time.Second):
		t.Fatal("the helper never called whilst")
	}
	time.Sleep(100 * time.Millisecond) // the call is in flight and the handler is installed
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var ee *exec.ExitError
		code := 0
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != 143 {
			t.Fatalf("exit code %d (%v), want 143", code, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the command did not end after SIGTERM")
	}
}

// putLatest keeps the newest restart state, so a flap cannot leave the loop
// believing whilst is down.
func TestPutLatestKeepsTheNewestState(t *testing.T) {
	ch := make(chan bool, 1)
	for i := 0; i < 50; i++ {
		putLatest(ch, i%2 == 1) // false, true, ..., ending with true
	}
	if up := <-ch; !up {
		t.Fatal("the last state (up) was lost")
	}
	select {
	case <-ch:
		t.Fatal("more than one state kept")
	default:
	}
}

// stoppingBus is a whilst that answers every call with the Stopping error.
func stoppingBus(t *testing.T) string {
	t.Helper()
	addr := privateBus(t)
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	stopping := func() *dbus.Error { return dbus.NewError(ipc.StoppingError(ipc.Iface), []any{"whilst is stopping"}) }
	if err := conn.ExportMethodTable(map[string]any{
		"Events": func(string, string, uint32) (string, *dbus.Error) { return "", stopping() },
		"Levels": func() (string, *dbus.Error) { return "", stopping() },
	}, ipc.Path, ipc.Iface); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.RequestName(ipc.Name, dbus.NameFlagDoNotQueue); err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestEventsCursorAndLevelsWhileStoppingSayTryAgain(t *testing.T) {
	addr := stoppingBus(t)
	for _, args := range [][]string{{"--cursor"}, {"--levels"}, {}} {
		var out, errw syncBuffer
		env := cmdEnv{dial: func() (*ipc.Client, error) { return ipc.DialAt(addr) }, clk: realClock{}, out: &out, err: &errw}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		code, err := env.events(ctx, args)
		cancel()
		if code != 0 || err == nil || !errors.Is(err, ipc.ErrStopping) || !strings.Contains(err.Error(), "try again") {
			t.Errorf("%v: code %d, err %v", args, code, err)
		}
	}
}

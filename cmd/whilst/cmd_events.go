package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/PeterSR/systemd-whilst/systemd/eventsvc"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/eventlog"
)

// codedError is an error that picks the process exit code.
type codedError struct {
	code int
	err  error
}

func (c codedError) Error() string { return c.err.Error() }
func (c codedError) Unwrap() error { return c.err }

// waitErr marks an error of wait, which always exits 2.
func waitErr(err error) error { return codedError{2, err} }

// cmdEnv is what the event commands run against, so tests can give them a
// private bus, a clock and their own output.
type cmdEnv struct {
	dial func() (*ipc.Client, error)
	clk  clock
	out  io.Writer
	err  io.Writer
}

// signalContext returns a context that ends on SIGINT, SIGTERM or SIGHUP
// (unless ignored when whilst started).
func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 1)
	notifyUnlessIgnored(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		select {
		case <-sigs:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func cmdEvents(args []string) (int, error) {
	ctx, cancel := signalContext()
	defer cancel()
	return cmdEnv{dial: dial, clk: realClock{}, out: os.Stdout, err: os.Stderr}.events(ctx, args)
}

func cmdWait(args []string) (int, error) {
	ctx, cancel := signalContext()
	defer cancel()
	return cmdEnv{dial: dial, clk: realClock{}, out: os.Stdout, err: os.Stderr}.wait(ctx, args)
}

// selectorFlags collects --selector-json values. Each value is a JSON list of
// selector objects (the form of the Events filter), or one object; the flag
// can be given several times and the selectors are ORed with the positional
// ones.
type selectorFlags struct{ jsons []string }

func (s *selectorFlags) add(v string) error {
	s.jsons = append(s.jsons, v)
	return nil
}

// parse turns positional selectors and --selector-json values into one list.
func (s *selectorFlags) parse(positional []string) ([]eventlog.Selector, error) {
	var sels []eventlog.Selector
	for _, p := range positional {
		sel, err := eventlog.ParseSelector(p)
		if err != nil {
			return nil, err
		}
		sels = append(sels, sel)
	}
	for _, j := range s.jsons {
		t := strings.TrimSpace(j)
		if strings.HasPrefix(t, "{") {
			t = "[" + t + "]"
		}
		more, err := eventlog.ParseSelectorsJSON(t)
		if err != nil {
			return nil, fmt.Errorf("--selector-json: %w", err)
		}
		sels = append(sels, more...)
	}
	if len(sels) > eventlog.MaxSelectors {
		return nil, fmt.Errorf("more than %d selectors", eventlog.MaxSelectors)
	}
	return sels, nil
}

// filterJSON is the Events filter for sels ("" for all).
func filterJSON(sels []eventlog.Selector) string {
	if len(sels) == 0 {
		return ""
	}
	b, _ := json.Marshal(sels)
	return string(b)
}

func anyMatches(sels []eventlog.Selector, ev eventlog.Event) bool {
	if len(sels) == 0 {
		return true
	}
	for _, s := range sels {
		if s.Matches(ev) {
			return true
		}
	}
	return false
}

// levelMatches reports whether a level satisfies a wait --level: a selector
// with a state that matches it. Selectors without a state only wait.
func levelMatches(sels []eventlog.Selector, l eventlog.Level) bool {
	for _, s := range sels {
		if s.State != nil && s.MatchesLevel(l) {
			return true
		}
	}
	return false
}

// parseSince turns the --since argument into the Events since: a cursor
// (RUN:SEQ), "@UNIXMS", or a duration ago ("5m", "1.5" hours).
func parseSince(s string, now time.Time) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", errors.New("--since is empty")
	case s[0] == '@':
		for _, r := range s[1:] {
			if r < '0' || r > '9' {
				return "", fmt.Errorf("--since %q: want @ and Unix milliseconds", s)
			}
		}
		if len(s) == 1 {
			return "", fmt.Errorf("--since %q: want @ and Unix milliseconds", s)
		}
		return s, nil
	case strings.Contains(s, ":"):
		if _, err := eventlog.ParseCursor(s); err != nil {
			return "", err
		}
		return s, nil
	}
	d, err := parseDuration(s)
	if err != nil {
		return "", fmt.Errorf("--since %q is neither a cursor (RUN:SEQ) nor a duration", s)
	}
	if d < 0 {
		return "", fmt.Errorf("--since %q: a duration cannot be negative", s)
	}
	ms := now.Add(-d).UnixMilli()
	if ms < 0 {
		ms = 0
	}
	return "@" + strconv.FormatInt(ms, 10), nil
}

// clean makes a string safe for one line of terminal output: control
// characters (a fact value is outside data) would otherwise move the cursor.
func clean(s string) string {
	for _, r := range s {
		if unicode.IsControl(r) {
			return strconv.Quote(s)
		}
	}
	return s
}

func nameWithID(name, id string) string {
	switch {
	case name != "" && id != "":
		return name + "#" + id
	case id != "":
		return "#" + id
	case name == "":
		return "-"
	}
	return name
}

func fmtTime(t, now time.Time) string {
	t = t.Local()
	if y1, m1, d1 := t.Date(); y1 == now.Year() && m1 == now.Month() && d1 == now.Day() {
		return t.Format("15:04:05.000")
	}
	return t.Format("2006-01-02 15:04:05")
}

// formatEvent is the one human line of an event.
func formatEvent(ev eventlog.Event, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %-15s  %s", fmtTime(ev.Time, now), clean(ev.Kind), clean(nameWithID(ev.Name, ev.ID)))
	removed, _ := ev.Detail["removed"].(bool)
	switch {
	case removed:
		b.WriteString("  removed")
		if ev.Prev != "" {
			fmt.Fprintf(&b, " (was %s)", clean(ev.Prev))
		}
	case ev.Prev != "" || ev.State != "":
		switch {
		case ev.Prev == ev.State:
			fmt.Fprintf(&b, "  %s (details changed)", clean(ev.State))
		case ev.Prev == "":
			fmt.Fprintf(&b, "  (new) -> %s", clean(ev.State))
		default:
			fmt.Fprintf(&b, "  %s -> %s", clean(ev.Prev), clean(ev.State))
		}
	}
	if ev.Cause != "" {
		fmt.Fprintf(&b, "  (%s)", clean(ev.Cause))
	}
	return b.String()
}

// formatLevel is the one human line of a level.
func formatLevel(l eventlog.Level, now time.Time) string {
	return fmt.Sprintf("%-15s  %s  %s  (since %s)", clean(l.Kind), clean(nameWithID(l.Name, l.ID)), clean(l.State), fmtTime(l.Since, now))
}

func (e cmdEnv) noticef(format string, a ...any) {
	fmt.Fprintf(e.err, "whilst: "+format+"\n", a...)
}

// connect dials and subscribes to doorbells and restarts, before any read.
func (e cmdEnv) connect(follow bool) (*ipc.Client, *feed, error) {
	cl, err := e.dial()
	if err != nil {
		return nil, nil, err
	}
	f := &feed{api: cl, clk: e.clk, notice: func(s string) { e.noticef("%s", s) }}
	if follow {
		bells, err := cl.WatchLogged()
		if err != nil {
			cl.Close()
			return nil, nil, err
		}
		f.bells = bells
		notes := make(chan bool, 16)
		if err := cl.WatchRestarts(func(up bool) {
			select {
			case notes <- up:
			default:
			}
		}); err != nil {
			e.noticef("warning: cannot watch for restarts of the service: %v", err)
		} else {
			f.notes = notes
		}
	}
	return cl, f, nil
}

func (e cmdEnv) events(ctx context.Context, args []string) (int, error) {
	fs := newFlags("events")
	var (
		since  = fs.String("since", "", "")
		follow = fs.Bool("follow", false, "")
		asJSON = fs.Bool("json", false, "")
		levels = fs.Bool("levels", false, "")
		cursor = fs.Bool("cursor", false, "")
		sf     selectorFlags
	)
	fs.Func("selector-json", "", sf.add)
	pos, err := parseFlags(fs, args)
	if err != nil {
		return 0, err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	sels, err := sf.parse(pos)
	if err != nil {
		return 0, usagef("%v", err)
	}
	switch {
	case *cursor && (*levels || *follow || set["since"] || len(sels) > 0 || *asJSON):
		return 0, usagef("--cursor takes no other flags or selectors")
	case *levels && (*follow || set["since"]):
		return 0, usagef("--levels cannot be combined with --follow or --since")
	}
	sinceArg := ""
	if set["since"] {
		if sinceArg, err = parseSince(*since, e.clk.Now()); err != nil {
			return 0, usagef("%v", err)
		}
	}

	cl, f, err := e.connect(*follow)
	if err != nil {
		return 0, err
	}
	defer cl.Close()

	switch {
	case *cursor:
		lv, err := cl.Levels()
		if err != nil {
			return 0, err
		}
		fmt.Fprintln(e.out, lv.Cursor)
		return 0, nil
	case *levels:
		lv, err := cl.Levels()
		if err != nil {
			return 0, err
		}
		kept := lv.Levels[:0:0]
		for _, l := range lv.Levels {
			if len(sels) == 0 || levelMatchesAny(sels, l) {
				kept = append(kept, l)
			}
		}
		lv.Levels = kept
		return 0, e.printLevels(lv, *asJSON)
	}

	sp := readSpec{filter: filterJSON(sels), since: sinceArg, once: !*follow}
	sp.onEvent = func(ev eventlog.Event) (bool, error) {
		if *asJSON {
			b, _ := json.Marshal(ev)
			_, err := fmt.Fprintf(e.out, "%s\n", b)
			return false, err
		}
		_, err := fmt.Fprintln(e.out, formatEvent(ev, e.clk.Now()))
		return false, err
	}
	err = f.run(ctx, sp)
	switch {
	case err == nil:
		return 0, nil
	case ctx.Err() != nil:
		return 130, nil
	}
	return 0, err
}

func levelMatchesAny(sels []eventlog.Selector, l eventlog.Level) bool {
	for _, s := range sels {
		if s.MatchesLevel(l) {
			return true
		}
	}
	return false
}

func (e cmdEnv) printLevels(lv eventsvc.LevelsReply, asJSON bool) error {
	if lv.Levels == nil {
		lv.Levels = []eventlog.Level{}
	}
	if asJSON {
		b, err := json.Marshal(lv)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(e.out, "%s\n", b)
		return err
	}
	now := e.clk.Now()
	tw := tabwriter.NewWriter(e.out, 0, 4, 2, ' ', 0)
	for _, l := range lv.Levels {
		fmt.Fprintf(tw, "%s\t%s\t%s\tsince %s\n", clean(l.Kind), clean(nameWithID(l.Name, l.ID)), clean(l.State), fmtTime(l.Since, now))
	}
	return tw.Flush()
}

// wait exit codes.
const (
	waitMatched = 0
	waitTimeout = 1
	waitFailed  = 2
)

func (e cmdEnv) wait(ctx context.Context, args []string) (int, error) {
	code, err := e.waitRun(ctx, args)
	if err != nil {
		var ce codedError
		if !errors.As(err, &ce) {
			err = waitErr(err)
		}
		return waitFailed, err
	}
	return code, nil
}

func (e cmdEnv) waitRun(ctx context.Context, args []string) (int, error) {
	fs := newFlags("wait")
	var (
		since   = fs.String("since", "", "")
		level   = fs.Bool("level", false, "")
		timeout = fs.String("timeout", "1h", "")
		asJSON  = fs.Bool("json", false, "")
		sf      selectorFlags
	)
	fs.Func("selector-json", "", sf.add)
	pos, err := parseFlags(fs, args)
	if err != nil {
		return 0, err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	sels, err := sf.parse(pos)
	if err != nil {
		return 0, err
	}
	if len(sels) == 0 {
		return 0, errors.New("wait needs at least one selector (KIND[:NAME][=STATE])")
	}
	if *level && set["since"] {
		return 0, errors.New("--level and --since cannot be combined")
	}
	d, err := parseDuration(*timeout)
	if err != nil {
		return 0, fmt.Errorf("--timeout: %w", err)
	}
	if strings.HasPrefix(strings.TrimSpace(*timeout), "-") {
		return 0, errors.New("--timeout cannot be negative")
	}
	sinceArg := ""
	if set["since"] {
		if sinceArg, err = parseSince(*since, e.clk.Now()); err != nil {
			return 0, err
		}
	}

	cl, f, err := e.connect(true)
	if err != nil {
		return 0, err
	}
	defer cl.Close()
	return runWait(ctx, f, waitOpts{sels: sels, since: sinceArg, level: *level, timeout: d, json: *asJSON}, e.out)
}

// waitOpts is a parsed wait command.
type waitOpts struct {
	sels    []eventlog.Selector
	since   string // an Events since, or "" for from now
	level   bool
	timeout time.Duration // zero means forever
	json    bool
}

// runWait is wait without the command line and the connection: f carries the
// client, the clock and the notices. It returns the exit code.
func runWait(ctx context.Context, f *feed, o waitOpts, out io.Writer) (int, error) {
	var timeoutC <-chan time.Time
	if o.timeout > 0 {
		t := f.clk.NewTimer(o.timeout)
		defer t.Stop()
		timeoutC = t.C()
	}
	now := f.clk.Now
	printEvent := func(ev eventlog.Event) error {
		if o.json {
			b, _ := json.Marshal(ev)
			_, err := fmt.Fprintf(out, "%s\n", b)
			return err
		}
		_, err := fmt.Fprintln(out, formatEvent(ev, now()))
		return err
	}
	// checkLevels prints the first level a selector with a state matches.
	checkLevels := func(lv eventsvc.LevelsReply) (bool, error) {
		for _, l := range lv.Levels {
			if !levelMatches(o.sels, l) {
				continue
			}
			if o.json {
				b, _ := json.Marshal(l)
				_, err := fmt.Fprintf(out, "%s\n", b)
				return true, err
			}
			_, err := fmt.Fprintln(out, formatLevel(l, now()))
			return true, err
		}
		return false, nil
	}

	sp := readSpec{filter: filterJSON(o.sels), since: o.since, timeout: timeoutC}
	sp.onEvent = func(ev eventlog.Event) (bool, error) {
		if !anyMatches(o.sels, ev) {
			return false, nil
		}
		return true, printEvent(ev)
	}
	if o.level || o.since == "" {
		// One call gives the levels and the cursor they agree with, so no
		// event falls between the check and the wait.
		lv, err := f.api.Levels()
		if err != nil {
			return waitFailed, err
		}
		c, err := eventlog.ParseCursor(lv.Cursor)
		if err != nil {
			return waitFailed, err
		}
		if o.level {
			if ok, err := checkLevels(lv); ok || err != nil {
				if err != nil {
					return waitFailed, err
				}
				return waitMatched, nil
			}
			sp.onLevels = checkLevels
			sp.floor = c
		}
		sp.since = lv.Cursor
	}

	err := f.run(ctx, sp)
	switch {
	case err == nil:
		return waitMatched, nil
	case errors.Is(err, errTimeout):
		f.notice(fmt.Sprintf("timed out after %s", o.timeout))
		return waitTimeout, nil
	case ctx.Err() != nil:
		return 130, nil
	}
	return waitFailed, err
}

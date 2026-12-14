// Package eventsvc keeps the daemon's event log and serves it on D-Bus.
//
// A Service is fed by the engine's OnEvent callback, which runs on the engine
// goroutine: it appends to an eventlog.Log (cheap, mutex protected) and rings
// a doorbell without blocking. One goroutine of the service's own sends the
// doorbell, the Logged signal, with at most one pending, so a burst of events
// collapses into few signals and a client that never reads them costs
// nothing. The signal carries no event, only (run, seq) of the newest one.
//
// The service is an ipc.Extension. It adds to the interface:
//
//	method Events(s since, s filter, u limit) -> s json   (see eventlog.Reply)
//	method Levels() -> s json                              (see LevelsReply)
//	signal Logged(s run, t seq)
//
// There is no ordering between Logged and the sharing signals. The log is
// per process: a reload changes nothing here, the engine reports
// engine.reloaded itself.
package eventsvc

import (
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/eventlog"
)

// Names of the interface's members.
const (
	MethodEvents = "Events"
	MethodLevels = "Levels"
	SignalLogged = "Logged"
)

// Members is the introspection XML of the methods and signal.
const Members = `
    <method name="Events"><arg direction="in" type="s" name="since"/><arg direction="in" type="s" name="filter"/><arg direction="in" type="u" name="limit"/><arg direction="out" type="s"/></method>
    <method name="Levels"><arg direction="out" type="s"/></method>
    <signal name="Logged"><arg name="run" type="s"/><arg name="seq" type="t"/></signal>`

// LevelsReply is what Levels returns, as JSON.
type LevelsReply struct {
	Run string `json:"run"`
	// Cursor is the position of the newest event the levels include.
	Cursor string           `json:"cursor"`
	Levels []eventlog.Level `json:"levels"`
}

// closeWait bounds how long Close waits for the sender to exit, so a wedged
// bus cannot hold up the shutdown.
var closeWait atomic.Int64 // nanoseconds

func init() { closeWait.Store(int64(2 * time.Second)) }

// errStopping mirrors ipc.ErrStopping; the packages cannot share it because
// ipc imports eventsvc.
var errStopping = errors.New("whilst is stopping")

// Service is the event log and its D-Bus face.
type Service struct {
	log   *eventlog.Log
	conn  *dbus.Conn
	path  dbus.ObjectPath
	iface string
	eng   atomic.Pointer[engine.Engine]

	mu      sync.Mutex
	pending bool
	closed  bool
	wake    chan struct{}
	done    chan struct{}
	exited  chan struct{}
}

// New returns a service that keeps the last size events (the default if size
// is not positive) and sends its doorbell from path with the interface name
// iface on conn. It starts the sender goroutine; Close it when done. Call
// Bind before the methods are used.
func New(conn *dbus.Conn, path dbus.ObjectPath, iface string, size int) *Service {
	s := &Service{
		log: eventlog.New(size), conn: conn, path: path, iface: iface,
		wake: make(chan struct{}, 1), done: make(chan struct{}), exited: make(chan struct{}),
	}
	go s.run()
	return s
}

// Log returns the log, for tests and other readers in the process.
func (s *Service) Log() *eventlog.Log { return s.log }

// Bind tells the service which engine Levels reads. The engine needs
// OnEvent at construction, so the service exists first.
func (s *Service) Bind(e *engine.Engine) { s.eng.Store(e) }

// OnEvent is engine.Deps.OnEvent. It never blocks.
func (s *Service) OnEvent(ev engine.Event) {
	s.log.Append(FromEngine(ev))
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.pending = true
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// FromEngine copies an engine event into a log event.
func FromEngine(ev engine.Event) eventlog.Event {
	return eventlog.Event{
		At: ev.At, Kind: ev.Kind, Name: ev.Name, ID: ev.ID,
		State: ev.State, Prev: ev.Prev, Cause: ev.Cause, Detail: ev.Detail,
	}
}

// LevelFromEngine copies an engine level into a log level, capped as the log
// caps events, so the level equals what the events rebuild.
func LevelFromEngine(l engine.Level) eventlog.Level {
	return eventlog.CapLevel(eventlog.Level{Kind: l.Kind, Name: l.Name, ID: l.ID, State: l.State, Since: l.Since, Detail: l.Detail})
}

// Close stops the sender, which first rings one last doorbell if one is
// pending, so a watcher learns of the final events (engine.stopping). Levels
// then answers "whilst is stopping"; Events keeps answering from the log,
// which does not need the engine. Close waits for the sender for a short
// while only.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	s.mu.Unlock()
	select {
	case <-s.exited:
	case <-time.After(time.Duration(closeWait.Load())):
		slog.Warn("events: the doorbell sender did not stop in time; the bus may be stuck")
	}
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// ring sends the doorbell if one is pending, and reports whether it was.
func (s *Service) ring() bool {
	s.mu.Lock()
	if !s.pending {
		s.mu.Unlock()
		return false
	}
	s.pending = false
	s.mu.Unlock()
	// The newest event at send time, so events that came while the previous
	// doorbell was on its way share this one.
	c := s.log.Cursor()
	if err := s.conn.Emit(s.path, s.iface+"."+SignalLogged, c.Run, c.Seq); err != nil {
		slog.Debug("events: cannot send a doorbell", "error", err)
	}
	return true
}

func (s *Service) run() {
	defer close(s.exited)
	for {
		select {
		case <-s.wake:
		case <-s.done:
			// The last doorbell, for what came before Close.
			s.ring()
			return
		}
		for s.ring() {
		}
	}
}

func (s *Service) dbusErr(err error) *dbus.Error {
	name := s.iface + ".Error"
	if errors.Is(err, errStopping) {
		// Same name as ipc.StoppingError (not shared, import cycle).
		name = s.iface + ".Stopping"
	}
	return dbus.NewError(name, []any{err.Error()})
}

func (s *Service) events(since, filter string, limit uint32) (string, *dbus.Error) {
	// Answers even after Close: the log does not need the engine.
	sel, err := eventlog.ParseSelectorsJSON(filter)
	if err != nil {
		return "", s.dbusErr(err)
	}
	if limit > 1<<30 {
		limit = 1 << 30
	}
	r, err := s.log.Events(since, sel, int(limit))
	if err != nil {
		return "", s.dbusErr(err)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", s.dbusErr(err)
	}
	return string(b), nil
}

func (s *Service) levels() (string, *dbus.Error) {
	e := s.eng.Load()
	if e == nil || s.isClosed() {
		return "", s.dbusErr(errStopping)
	}
	var out LevelsReply
	// Events are appended on the engine goroutine, and the levels are as of
	// the last projection. Level events come only from a projection, so
	// none falls between the levels and the cursor; edges are reported as
	// they happen, so the cursor may be ahead of the levels by edges only.
	if !e.Do(func() {
		ls := e.Levels()
		out.Levels = make([]eventlog.Level, len(ls))
		for i, l := range ls {
			out.Levels[i] = LevelFromEngine(l)
		}
		out.Cursor = s.log.Cursor().String()
	}) {
		return "", s.dbusErr(errStopping)
	}
	out.Run = s.log.Run()
	b, err := json.Marshal(out)
	if err != nil {
		return "", s.dbusErr(err)
	}
	return string(b), nil
}

// Methods returns the method table (see ipc.Extension).
func (s *Service) Methods() map[string]any {
	return map[string]any{MethodEvents: s.events, MethodLevels: s.levels}
}

// Members returns the introspection XML (see ipc.Extension).
func (s *Service) Members() string { return Members }

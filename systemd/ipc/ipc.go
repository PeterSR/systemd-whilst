// Package ipc exposes the running engine on the session bus, and is the
// client the CLI uses to talk to it.
package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"

	"github.com/PeterSR/systemd-whilst/systemd/bus"
	"github.com/PeterSR/systemd-whilst/systemd/eventsvc"
	"github.com/PeterSR/whilst/engine"
	"github.com/PeterSR/whilst/eventlog"
)

// Bus name, object path and interface of the running engine.
const (
	Name  = "io.github.PeterSR.Whilst"
	Path  = "/io/github/PeterSR/Whilst"
	Iface = "io.github.PeterSR.Whilst1"
)

// Reloader loads, compiles and applies the config again, recording a
// failure in the engine; it runs off the engine goroutine because it reads
// files.
type Reloader func() (*engine.Compiled, error)

// Server is the exported object.
type Server struct {
	e      *engine.Engine
	reload Reloader
}

const ownMembers = `
    <method name="Status"><arg direction="out" type="s"/></method>
    <method name="Ensure"><arg direction="in" type="s"/><arg direction="out" type="s"/></method>
    <method name="Release"><arg direction="in" type="s"/><arg direction="out" type="i"/></method>
    <method name="Reload"><arg direction="out" type="s"/></method>`

// Extension adds methods and signals to the interface Serve exports, such as
// the fact sharing of package share.
type Extension interface {
	// Methods is a method table (see dbus.Conn.ExportMethodTable).
	Methods() map[string]any
	// Members is the introspection XML of the methods and signals.
	Members() string
}

// Serve exports the engine on the session bus and claims the bus name. It
// fails if another whilst already runs. The extensions add their methods to
// the same interface and path.
func Serve(hub *bus.Hub, e *engine.Engine, reload Reloader, ext ...Extension) error {
	c, err := hub.Conn(bus.Session)
	if err != nil {
		return err
	}
	s := &Server{e: e, reload: reload}
	methods := map[string]any{"Status": s.Status, "Ensure": s.Ensure, "Release": s.Release, "Reload": s.Reload}
	members := ownMembers
	for _, x := range ext {
		for name, fn := range x.Methods() {
			if _, taken := methods[name]; taken {
				return fmt.Errorf("an extension cannot replace the method %s", name)
			}
			methods[name] = fn
		}
		members += x.Members()
	}
	if err := c.ExportMethodTable(methods, Path, Iface); err != nil {
		return err
	}
	introspection := `<node><interface name="` + Iface + `">` + members + `
  </interface>` + introspect.IntrospectDataString + `</node>`
	if err := c.Export(introspect.Introspectable(introspection), Path, "org.freedesktop.DBus.Introspectable"); err != nil {
		return err
	}
	reply, err := c.RequestName(Name, dbus.NameFlagDoNotQueue)
	if err != nil {
		return err
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		return fmt.Errorf("another whilst is already running (%s is taken)", Name)
	}
	return nil
}

// ErrStopping is what a client call returns when whilst answered that it is
// shutting down (the D-Bus error Iface+".Stopping"). Test for it with
// errors.Is.
var ErrStopping = errors.New("whilst is stopping")

// StoppingError is the D-Bus error name for "whilst is stopping", on iface.
func StoppingError(iface string) string { return iface + ".Stopping" }

// errStopping answers calls that arrive after the engine stopped, while the
// process is shutting down.
var errStopping = ErrStopping

func dbusErr(err error) *dbus.Error {
	if errors.Is(err, ErrStopping) {
		return dbus.NewError(StoppingError(Iface), []any{err.Error()})
	}
	return dbus.NewError(Iface+".Error", []any{err.Error()})
}

// Status is what the Status method returns, as JSON: the engine's snapshot
// and the names the config exports.
type Status struct {
	engine.Status
	// Exports lists what the config shares with other applications: fact
	// names and rule:NAME.
	Exports []string `json:"exports,omitempty"`
}

// Status returns the engine snapshot as JSON.
func (s *Server) Status() (string, *dbus.Error) {
	var st Status
	if !s.e.Do(func() {
		st.Status = s.e.Snapshot()
		for _, x := range s.e.Exports() {
			st.Exports = append(st.Exports, x.Name)
		}
	}) {
		return "", dbusErr(errStopping)
	}
	b, err := json.Marshal(st)
	if err != nil {
		return "", dbusErr(err)
	}
	return string(b), nil
}

// Ensure adds a temporary rule described by a JSON TempSpec.
func (s *Server) Ensure(sender dbus.Sender, specJSON string) (string, *dbus.Error) {
	var spec engine.TempSpec
	if err := json.Unmarshal([]byte(specJSON), &spec); err != nil {
		return "", dbusErr(fmt.Errorf("bad request: %w", err))
	}
	var res EnsureResult
	var err error
	if !s.e.Do(func() { res.ID, res.Problems, res.Waiting, err = s.e.EnsureNow(spec, string(sender)) }) {
		return "", dbusErr(errStopping)
	}
	switch {
	case errors.Is(err, engine.ErrNoLifetimes):
		err = errors.New("attach needs a bus connection")
	case errors.Is(err, engine.ErrNoOutputs):
		err = errors.New("name at least one output, like inhibit=sleep")
	}
	if err != nil {
		return "", dbusErr(err)
	}
	b, _ := json.Marshal(res)
	return string(b), nil
}

// EnsureResult is the reply to Ensure.
type EnsureResult struct {
	ID string `json:"id"`
	// Problems lists outputs that could not be applied yet.
	Problems []string `json:"problems,omitempty"`
	// Waiting says why the condition cannot be evaluated yet, if so.
	Waiting string `json:"waiting,omitempty"`
}

// Release drops temporary rules by id or name, or all with "".
func (s *Server) Release(id string) (int32, *dbus.Error) {
	var n int
	if !s.e.Do(func() { n = s.e.Release(id) }) {
		return 0, dbusErr(errStopping)
	}
	return int32(n), nil
}

// Reload re-reads the config.
func (s *Server) Reload() (string, *dbus.Error) {
	comp, err := s.reload()
	if err != nil {
		return "", dbusErr(err)
	}
	return fmt.Sprintf("loaded %d facts and %d rules", len(comp.Facts), len(comp.Rules)), nil
}

// Client calls a running whilst.
type Client struct {
	obj dbus.BusObject
	c   *dbus.Conn
}

// Dial connects to the session bus. The connection is private so that an
// attached temporary rule lives exactly as long as this process.
func Dial() (*Client, error) {
	c, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("connect to session bus: %w", err)
	}
	return &Client{c: c, obj: c.Object(Name, Path)}, nil
}

// DialAt is Dial for the bus at addr, such as a private bus for tests.
func DialAt(addr string) (*Client, error) {
	c, err := dbus.Connect(addr)
	if err != nil {
		return nil, fmt.Errorf("connect to bus: %w", err)
	}
	return &Client{c: c, obj: c.Object(Name, Path)}, nil
}

// Conn is the client's bus connection, for tests that need to add their own
// match rules next to the client's.
func (cl *Client) Conn() *dbus.Conn { return cl.c }

func (cl *Client) call(method string, args ...any) *dbus.Call {
	return cl.callContext(context.Background(), method, args...)
}

// callContext is call that gives up when ctx ends (the call then fails with
// the context's error).
func (cl *Client) callContext(ctx context.Context, method string, args ...any) *dbus.Call {
	call := cl.obj.CallWithContext(ctx, Iface+"."+method, 0, args...)
	if e, ok := call.Err.(dbus.Error); ok {
		switch e.Name {
		case "org.freedesktop.DBus.Error.ServiceUnknown", "org.freedesktop.DBus.Error.NameHasNoOwner":
			call.Err = fmt.Errorf("whilst is not running (start it with `systemctl --user start whilst` or `whilst run`)")
		case StoppingError(Iface):
			call.Err = ErrStopping
		case Iface + ".Error":
			if len(e.Body) > 0 {
				call.Err = fmt.Errorf("%v", e.Body[0])
			}
		}
	}
	return call
}

// Status fetches the engine snapshot.
func (cl *Client) Status() (*engine.Status, error) {
	st, err := cl.FullStatus()
	if err != nil {
		return nil, err
	}
	return &st.Status, nil
}

// FullStatus fetches the engine snapshot with the list of exports.
func (cl *Client) FullStatus() (*Status, error) {
	var raw string
	if err := cl.call("Status").Store(&raw); err != nil {
		return nil, err
	}
	var st Status
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Ensure adds a temporary rule. The engine applies it before replying.
func (cl *Client) Ensure(spec engine.TempSpec) (EnsureResult, error) {
	var res EnsureResult
	b, err := json.Marshal(spec)
	if err != nil {
		return res, err
	}
	var raw string
	if err := cl.call("Ensure", string(b)).Store(&raw); err != nil {
		return res, err
	}
	err = json.Unmarshal([]byte(raw), &res)
	return res, err
}

// WatchRestarts calls fn(true) whenever whilst (re)appears on the bus and
// fn(false) when it goes away, until the client is closed.
func (cl *Client) WatchRestarts(fn func(up bool)) error {
	if err := cl.c.AddMatchSignal(
		dbus.WithMatchSender("org.freedesktop.DBus"),
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, Name),
	); err != nil {
		return err
	}
	ch := make(chan *dbus.Signal, 16)
	cl.c.Signal(ch)
	go func() {
		for sig := range ch {
			if sig.Name != "org.freedesktop.DBus.NameOwnerChanged" || len(sig.Body) != 3 {
				continue
			}
			if name, _ := sig.Body[0].(string); name != Name {
				continue
			}
			newOwner, _ := sig.Body[2].(string)
			fn(newOwner != "")
		}
	}()
	return nil
}

// Release drops temporary rules.
func (cl *Client) Release(id string) (int, error) {
	var n int32
	err := cl.call("Release", id).Store(&n)
	return int(n), err
}

// Reload asks for a config reload.
func (cl *Client) Reload() (string, error) {
	var msg string
	err := cl.call("Reload").Store(&msg)
	return msg, err
}

// Events reads the event log (see package eventlog for the meaning of since,
// the reply's Next, Gap and More). filter is a JSON list of selectors, or ""
// for all; limit 0 means the daemon's default.
func (cl *Client) Events(since, filter string, limit uint32) (eventlog.Reply, error) {
	return cl.EventsContext(context.Background(), since, filter, limit)
}

// EventsContext is Events that returns when ctx ends, even if whilst never
// answers.
func (cl *Client) EventsContext(ctx context.Context, since, filter string, limit uint32) (eventlog.Reply, error) {
	var r eventlog.Reply
	var raw string
	if err := cl.callContext(ctx, eventsvc.MethodEvents, since, filter, limit).Store(&raw); err != nil {
		return r, err
	}
	err := json.Unmarshal([]byte(raw), &r)
	return r, err
}

// Levels reads every track's state and the log cursor they agree with.
func (cl *Client) Levels() (eventsvc.LevelsReply, error) {
	return cl.LevelsContext(context.Background())
}

// LevelsContext is Levels that returns when ctx ends, even if whilst never
// answers.
func (cl *Client) LevelsContext(ctx context.Context) (eventsvc.LevelsReply, error) {
	var r eventsvc.LevelsReply
	var raw string
	if err := cl.callContext(ctx, eventsvc.MethodLevels).Store(&raw); err != nil {
		return r, err
	}
	err := json.Unmarshal([]byte(raw), &r)
	return r, err
}

// Doorbell is the Logged signal: the run and sequence number of the newest
// logged event.
type Doorbell struct {
	Run string
	Seq uint64
}

// WatchLogged is WatchLoggedCancel for a watch that lives until the client is
// closed.
func (cl *Client) WatchLogged() (<-chan Doorbell, error) {
	ch, _, err := cl.WatchLoggedCancel()
	return ch, err
}

// WatchLoggedCancel subscribes to the Logged doorbell. Subscribe before the
// first Levels or Events call, so no doorbell falls between them. The channel
// holds at most one doorbell, the newest: one that is not read yet is
// replaced, so a slow reader never stalls the connection and never misses
// that something is new. Only signals from the current owner of the whilst
// bus name are accepted, so another process cannot ring a false doorbell; the
// owner is followed across restarts of whilst. The channel is closed when the
// client is closed or cancel is called; cancel removes the subscription and
// may be called more than once.
func (cl *Client) WatchLoggedCancel() (<-chan Doorbell, func(), error) {
	matches := [][]dbus.MatchOption{{
		dbus.WithMatchSender(Name),
		dbus.WithMatchObjectPath(Path),
		dbus.WithMatchInterface(Iface),
		dbus.WithMatchMember(eventsvc.SignalLogged),
	}, {
		dbus.WithMatchSender("org.freedesktop.DBus"),
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, Name),
	}}
	var added int
	remove := func() {
		for _, m := range matches[:added] {
			_ = cl.c.RemoveMatchSignal(m...)
		}
	}
	for _, m := range matches {
		if err := cl.c.AddMatchSignal(m...); err != nil {
			remove()
			return nil, nil, err
		}
		added++
	}
	in := make(chan *dbus.Signal, 64)
	cl.c.Signal(in)
	// Match first, then ask: an owner change after the match is queued in
	// in and applied after this answer.
	var owner string
	if err := cl.c.BusObject().Call("org.freedesktop.DBus.GetNameOwner", 0, Name).Store(&owner); err != nil {
		owner = "" // not running yet: the first change tells
	}
	out := make(chan Doorbell, 1)
	stop := make(chan struct{})
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			cl.c.RemoveSignal(in)
			remove()
			close(stop)
		})
	}
	// Note: godbus delivers signals on separate goroutines when the channel
	// is full, so the order of NameOwnerChanged against doorbells can be lost
	// under heavy load. dbus-daemon already enforces the sender through the
	// match rule, and the client's 30 s safety poll limits the damage.
	go func() {
		defer close(out)
		for {
			var sig *dbus.Signal
			var ok bool
			select {
			case sig, ok = <-in:
				if !ok {
					return
				}
			case <-stop:
				return
			}
			if sig.Name == "org.freedesktop.DBus.NameOwnerChanged" {
				if len(sig.Body) == 3 {
					if n, _ := sig.Body[0].(string); n == Name {
						owner, _ = sig.Body[2].(string)
					}
				}
				continue
			}
			d, ok := doorbellFrom(sig, owner)
			if !ok {
				continue
			}
			for {
				select {
				case out <- d:
				default:
					// Replace the unread one.
					select {
					case <-out:
					default:
					}
					continue
				}
				break
			}
		}
	}()
	return out, cancel, nil
}

// doorbellFrom reads a Logged signal, if sig is one and was sent by owner (a
// unique bus name; empty means nobody owns the name, so nothing is accepted).
func doorbellFrom(sig *dbus.Signal, owner string) (Doorbell, bool) {
	if owner == "" || sig.Sender != owner {
		return Doorbell{}, false
	}
	if sig.Name != Iface+"."+eventsvc.SignalLogged || sig.Path != Path || len(sig.Body) != 2 {
		return Doorbell{}, false
	}
	run, ok1 := sig.Body[0].(string)
	seq, ok2 := sig.Body[1].(uint64)
	if !ok1 || !ok2 {
		return Doorbell{}, false
	}
	return Doorbell{Run: run, Seq: seq}, true
}

// Close closes the connection.
func (cl *Client) Close() { cl.c.Close() }

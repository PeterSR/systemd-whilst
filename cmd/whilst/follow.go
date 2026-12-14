package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/PeterSR/systemd-whilst/systemd/eventsvc"
	"github.com/PeterSR/systemd-whilst/systemd/ipc"
	"github.com/PeterSR/whilst/eventlog"
)

// The reading loop behind `events` and `wait`. It follows the client rules of
// the event log: the caller subscribes to the doorbell before the first read,
// doorbells collapse into one more read, a safety poll covers a lost
// doorbell, and a gap is handled by re-reading the levels (when the caller
// keeps levels) while still reading on from the loop's own next.

// eventsAPI is the part of ipc.Client the loop needs. Calls give up when
// their context ends.
type eventsAPI interface {
	Events(ctx context.Context, since, filter string, limit uint32) (eventlog.Reply, error)
	Levels(ctx context.Context) (eventsvc.LevelsReply, error)
}

// clientAPI adapts the ipc client to eventsAPI.
type clientAPI struct{ *ipc.Client }

func (c clientAPI) Events(ctx context.Context, since, filter string, limit uint32) (eventlog.Reply, error) {
	return c.Client.EventsContext(ctx, since, filter, limit)
}

func (c clientAPI) Levels(ctx context.Context) (eventsvc.LevelsReply, error) {
	return c.Client.LevelsContext(ctx)
}

// clock is time, so tests can drive the safety poll and the timeout.
type clock interface {
	Now() time.Time
	NewTimer(d time.Duration) clockTimer
}

type clockTimer interface {
	C() <-chan time.Time
	Stop()
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) NewTimer(d time.Duration) clockTimer {
	return realTimer{time.NewTimer(d)}
}

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time { return r.t.C }
func (r realTimer) Stop()               { r.t.Stop() }

const (
	safetyPoll  = 30 * time.Second
	retryAfter  = 2 * time.Second
	gapNotice   = "some events may be missing (whilst restarted, or its log dropped them)"
	downNotice  = "the whilst service stopped; waiting for it to come back"
	upNotice    = "the whilst service (re)started"
	errorNotice = "cannot read events: %v (retrying)"
)

// errProtocol marks an answer of whilst that breaks the rules of the event
// log; it is never retried.
var errProtocol = errors.New("protocol error")

// feed reads the event log of one daemon.
type feed struct {
	api    eventsAPI
	clk    clock
	bells  <-chan ipc.Doorbell // nil: no doorbells, only the safety poll
	notes  <-chan bool         // whilst appeared (true) or went away (false); may be nil
	poll   time.Duration       // zero means safetyPoll
	retry  time.Duration       // zero means retryAfter
	limit  uint32              // page size, zero means the daemon's default
	notice func(string)
}

// readSpec says what one run of the loop reads and does with it.
type readSpec struct {
	filter string
	// since is where to start (see ipc.Client.Events).
	since string
	// contacted says the caller already got an answer from whilst, so a
	// failing first read is retried like a later one.
	contacted bool
	// once ends the run (nil) when the log is read to its end, instead of
	// waiting for more. A failing read then ends it with that error.
	once bool
	// onEvent sees each event in order. It returns true to end the run.
	onEvent func(eventlog.Event) (bool, error)
	// onLevels, when not nil, is called with fresh levels each time a read
	// reports a gap, before that read's events. It returns true to end the
	// run. Events are still read on from the loop's own next, whatever the
	// levels cover: a transient state between two levels is an event the
	// caller may be waiting for.
	onLevels func(eventsvc.LevelsReply) (bool, error)
}

// run reads until onEvent or onLevels ends it (nil), ctx ends (its error) or
// the first read fails (that error; in once mode any failing read). A later
// read that fails is retried: the service may be restarting. A reply that
// breaks the rules of the log (a cursor that goes backwards or a page that
// says more without moving on) ends the run with errProtocol.
func (f *feed) run(ctx context.Context, sp readSpec) error {
	poll, retry := f.poll, f.retry
	if poll <= 0 {
		poll = safetyPoll
	}
	if retry <= 0 {
		retry = retryAfter
	}
	bells, notes := f.bells, f.notes
	watching := notes != nil
	var (
		next    = sp.since
		nextC   eventlog.Cursor
		haveC   bool
		first   = !sp.contacted
		failing bool
		down    bool
	)
	if c, err := eventlog.ParseCursor(sp.since); err == nil {
		nextC, haveC = c, true
	}

	markDown := func() {
		if !down {
			down = true
			f.notice(downNotice)
		}
	}

	// sleep waits for something worth a read: a fresh doorbell, the whilst
	// service appearing, or d passing.
	sleep := func(d time.Duration) error {
		t := f.clk.NewTimer(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case b, ok := <-bells:
				if !ok {
					bells = nil
					continue
				}
				if haveC && b.Run == nextC.Run && b.Seq <= nextC.Seq {
					continue // nothing newer than what was read
				}
				return nil
			case up, ok := <-notes:
				if !ok {
					notes = nil
					continue
				}
				if up {
					down = false
					f.notice(upNotice)
					return nil
				}
				markDown()
			case <-t.C():
				return nil
			}
		}
	}
	// outage waits after a failed read. While the watcher says whilst is
	// gone, a read is pointless until it is back (or the safety poll).
	outage := func() error {
		if down && watching {
			return sleep(poll)
		}
		return sleep(retry)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		r, err := f.api.Events(ctx, next, sp.filter, f.limit)
		if err == nil && r.Gap && sp.onLevels != nil {
			var lv eventsvc.LevelsReply
			if lv, err = f.api.Levels(ctx); err == nil {
				if lv.Run != r.Run {
					// whilst restarted again in between: read again, but
					// not in a tight loop.
					if werr := sleep(retry); werr != nil {
						return werr
					}
					continue
				}
				if _, perr := eventlog.ParseCursor(lv.Cursor); perr != nil {
					return fmt.Errorf("%w: levels cursor: %v", errProtocol, perr)
				}
				if stop, herr := sp.onLevels(lv); herr != nil || stop {
					return herr
				}
			}
		}
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if first || sp.once {
				return err
			}
			if errors.Is(err, ipc.ErrStopping) {
				markDown()
			} else if !failing && !down {
				f.notice(fmt.Sprintf(errorNotice, err))
			}
			failing = true
			if werr := outage(); werr != nil {
				return werr
			}
			continue
		}
		failing, down = false, false
		c, perr := eventlog.ParseCursor(r.Next)
		if perr != nil {
			return fmt.Errorf("%w: next cursor: %v", errProtocol, perr)
		}
		if haveC && c.Run == nextC.Run && (c.Seq < nextC.Seq || r.More && c.Seq == nextC.Seq) {
			return fmt.Errorf("%w: next cursor %s does not move on from %s", errProtocol, r.Next, nextC)
		}
		if r.Gap && !(first && sp.since == "") {
			f.notice(gapNotice)
		}
		first = false
		for _, ev := range r.Events {
			if err := ctx.Err(); err != nil {
				return err
			}
			if stop, herr := sp.onEvent(ev); herr != nil || stop {
				return herr
			}
		}
		next, nextC, haveC = r.Next, c, true
		if r.More {
			continue
		}
		if sp.once {
			return nil
		}
		if werr := sleep(poll); werr != nil {
			return werr
		}
	}
}

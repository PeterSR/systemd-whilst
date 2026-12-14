package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// eventsAPI is the part of ipc.Client the loop needs.
type eventsAPI interface {
	Events(since, filter string, limit uint32) (eventlog.Reply, error)
	Levels() (eventsvc.LevelsReply, error)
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

var errTimeout = errors.New("timed out")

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
	// timeout, when not nil, ends the run with errTimeout when it fires.
	timeout <-chan time.Time
	// once ends the run (nil) when the log is read to its end, instead of
	// waiting for more.
	once bool
	// onEvent sees each event in order. It returns true to end the run.
	onEvent func(eventlog.Event) (bool, error)
	// onLevels, when not nil, is called with fresh levels each time a read
	// reports a gap, before that read's events. It returns true to end the
	// run. Level events at or below the levels' cursor are then not passed
	// to onEvent, since the levels include them.
	onLevels func(eventsvc.LevelsReply) (bool, error)
	// floor is the cursor of levels the caller already applied.
	floor eventlog.Cursor
}

func isLevelKind(kind string) bool { return slices.Contains(eventlog.LevelKinds, kind) }

// run reads until onEvent or onLevels ends it (nil), the timeout fires
// (errTimeout), ctx ends (its error) or the first read fails (that error).
// A later read that fails is retried: the service may be restarting.
func (f *feed) run(ctx context.Context, sp readSpec) error {
	poll, retry := f.poll, f.retry
	if poll <= 0 {
		poll = safetyPoll
	}
	if retry <= 0 {
		retry = retryAfter
	}
	bells, notes := f.bells, f.notes
	var (
		next    = sp.since
		nextC   eventlog.Cursor
		haveC   bool
		floor   = sp.floor
		first   = true
		failing bool
		down    bool
	)

	// sleep waits for something worth a read: a fresh doorbell, the whilst
	// service appearing, or d passing.
	sleep := func(d time.Duration) error {
		t := f.clk.NewTimer(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-sp.timeout:
				return errTimeout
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
				down = true
				f.notice(downNotice)
			case <-t.C():
				return nil
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sp.timeout:
			return errTimeout
		default:
		}

		r, err := f.api.Events(next, sp.filter, f.limit)
		if err == nil && r.Gap && sp.onLevels != nil {
			var lv eventsvc.LevelsReply
			if lv, err = f.api.Levels(); err == nil {
				if lv.Run != r.Run {
					continue // whilst restarted again in between: read again
				}
				c, perr := eventlog.ParseCursor(lv.Cursor)
				if perr != nil {
					return perr
				}
				floor = c
				if stop, herr := sp.onLevels(lv); herr != nil || stop {
					return herr
				}
			}
		}
		if err != nil {
			if first {
				return err
			}
			if !failing && !down {
				f.notice(fmt.Sprintf(errorNotice, err))
			}
			failing = true
			if werr := sleep(retry); werr != nil {
				return werr
			}
			continue
		}
		failing = false
		if r.Gap && !(first && sp.since == "") {
			f.notice(gapNotice)
		}
		first = false
		for _, ev := range r.Events {
			if floor.Run == ev.Run && ev.Seq <= floor.Seq && isLevelKind(ev.Kind) {
				continue
			}
			if stop, herr := sp.onEvent(ev); herr != nil || stop {
				return herr
			}
		}
		c, perr := eventlog.ParseCursor(r.Next)
		if perr != nil {
			return perr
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

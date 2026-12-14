package eventsvc

import "time"

// SetCloseWait changes how long Close waits for the sender, for tests, and
// returns a function that restores it.
func SetCloseWait(d time.Duration) func() {
	old := closeWait.Swap(int64(d))
	return func() { closeWait.Store(old) }
}

package venue

import (
	"sync"

	"github.com/hmlax/muskdeer/deer/trading/native"
)

// The window admits unseen, fresh events whose independent RPCs may arrive out
// of order. Every admitted identity, including UNKNOWN, stays fenced forever
// within this process: either in seen or below the retired floor.
type washSourceWindow struct {
	mu      sync.Mutex
	retired int64
	seen    map[int64]struct{}
}

func (w *washSourceWindow) admit(id int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if id <= w.retired {
		return false
	}
	if _, exists := w.seen[id]; exists {
		return false
	}
	if len(w.seen) >= native.WashSourceReplayWindow {
		oldest := id
		for previous := range w.seen {
			oldest = min(oldest, previous)
		}
		if oldest == id {
			return false
		}
		w.retired = oldest
		delete(w.seen, oldest)
	}
	if w.seen == nil {
		w.seen = make(map[int64]struct{}, native.WashSourceReplayWindow)
	}
	w.seen[id] = struct{}{}
	return true
}

package usdm

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// depthActivity decides when REST must read, and cancels only the redundant
// REST attempt when an accepted WS observation resumes. The coordinator owns
// acceptance and the source sequence.
type depthActivity struct {
	mu        sync.Mutex
	last      time.Time // Latest accepted push, or the feed's start.
	proven    time.Time // Latest ping whose pong keeps the current book.
	refreshed time.Time // Start of the latest successful REST read.
	cancel    context.CancelFunc
	wake      chan struct{}
}

func (a *depthActivity) accept() {
	a.mu.Lock()
	a.last = time.Now()
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// prove records that the link still keeps the current book. It only postpones
// REST, so a waiting timer needs no wake: it rechecks quietAt when it fires.
func (a *depthActivity) prove(sent time.Time) {
	a.mu.Lock()
	a.proven = sent
	a.mu.Unlock()
}

func (a *depthActivity) refresh(started time.Time) {
	a.mu.Lock()
	a.refreshed = started
	a.mu.Unlock()
}

func (a *depthActivity) quietAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dueLocked()
}

// dueLocked keeps the original schedule after the last push. While pongs keep
// the book, REST is a check due at quietVerifyAge; once they stop, the original
// schedule runs again from the last one.
func (a *depthActivity) dueLocked() time.Time {
	due := a.last.Add(snapshotInterval)
	if !a.proven.After(a.last) {
		return due
	}
	observed := a.last
	if a.refreshed.After(observed) {
		observed = a.refreshed
	}
	due = a.proven.Add(snapshotInterval)
	if check := observed.Add(quietVerifyAge); check.Before(due) {
		return check
	}
	return due
}

func (a *depthActivity) attempt(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Now().Before(a.dueLocked()) {
		return nil, nil, false
	}
	work, cancel := context.WithCancel(ctx)
	a.cancel = cancel
	return work, cancel, true
}

func (a *depthActivity) finished() {
	a.mu.Lock()
	a.cancel = nil
	a.mu.Unlock()
}

type depthFallback struct {
	book   *common.VenueBook
	waited time.Duration
}

// depthPush is one pushed book and the open time of the socket that carried it.
type depthPush struct {
	book   *common.VenueBook
	opened time.Time
}

func (f *Feed) reconnectDepth(ctx context.Context, updates chan depthPush, proofs chan depthProof) error {
	attempt := 0
	for ctx.Err() == nil {
		seen := false
		var firstFrame time.Time
		var reportErr error
		link := &depthLink{proofs: proofs}
		err := f.runFrames(ctx, link, func(work context.Context, data []byte, received time.Time) error {
			book, err := Decode(data, f.symbol, received)
			if err != nil {
				return sourceError(sourceStageWSDecode, err, 0)
			}
			if !seen && attempt > 0 {
				reportErr = f.notify(work, sourceEvent{
					kind:  sourceSocketReady,
					stage: sourceStageWSRead,
				})
				if reportErr != nil {
					return reportErr
				}
			}
			if !seen {
				firstFrame = received
			}
			seen = true
			offerLatest(updates, depthPush{
				book:   book,
				opened: link.opened,
			})
			return work.Err()
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if reportErr != nil {
			return reportErr
		}
		if seen && time.Since(firstFrame) >= 30*time.Second {
			attempt = 0
		}
		attempt++
		if err := f.notify(ctx, sourceEvent{
			kind:    sourceFailed,
			stage:   sourceStageWSRead,
			err:     err,
			attempt: attempt,
		}); err != nil {
			return err
		}
		// One reconnect owner per symbol, bounded backoff and jitter; no
		// application retry of any trading RPC is involved.
		delay := time.Duration(1<<uint(min(attempt, 5)-1))*250*time.Millisecond + time.Duration(rand.IntN(251))*time.Millisecond
		var failure *sourceFailure
		if errors.As(err, &failure) && !failure.retryUntil.IsZero() {
			delay = max(delay, time.Until(failure.retryUntil))
		}
		if err := native.Wait(ctx, delay); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (f *Feed) fallbackDepth(ctx context.Context, activity *depthActivity, updates chan depthFallback) error {
	next := activity.quietAt()
	// Start-to-start cadence keeps a slow but successful HTTP response from
	// consuming the next refresh interval as well as its own time. It is also
	// the floor between attempts while reads fail.
	var floor time.Time
	schedule := func() time.Time {
		if due := activity.quietAt(); due.After(floor) {
			return due
		}
		return floor
	}
	for ctx.Err() == nil {
		timer := time.NewTimer(max(0, time.Until(next)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-activity.wake:
			timer.Stop()
			next = schedule()
			continue
		case <-timer.C:
		}
		work, cancel, quiet := activity.attempt(ctx)
		if !quiet {
			next = schedule()
			continue
		}
		queued := time.Now()
		floor = queued.Add(snapshotInterval)
		book, err := f.snapshot(work)
		resumed := errors.Is(work.Err(), context.Canceled) && ctx.Err() == nil
		cancel()
		activity.finished()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !resumed {
			if err := f.notify(ctx, sourceEvent{
				kind:  sourceFailed,
				stage: sourceStageREST,
				err:   err,
			}); err != nil {
				return err
			}
		}
		if err == nil && !resumed {
			started := time.UnixMilli(book.SnapshotStartedAtMs)
			activity.refresh(started)
			offerLatest(updates, depthFallback{
				book:   book,
				waited: max(0, started.Sub(queued)),
			})
		}
		next = schedule()
	}
	return ctx.Err()
}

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

// depthActivity cancels only the redundant REST attempt when an accepted WS
// observation resumes. The coordinator owns acceptance and the source sequence.
type depthActivity struct {
	mu     sync.Mutex
	last   time.Time
	cancel context.CancelFunc
	wake   chan struct{}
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

func (a *depthActivity) quietAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.last.Add(snapshotInterval)
}

func (a *depthActivity) attempt(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Now().Before(a.last.Add(snapshotInterval)) {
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

func (f *Feed) reconnectDepth(ctx context.Context, updates chan *common.VenueBook) error {
	attempt := 0
	for ctx.Err() == nil {
		seen := false
		var firstFrame time.Time
		var reportErr error
		err := f.runFrames(ctx, func(work context.Context, data []byte, received time.Time) error {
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
			select {
			case updates <- book:
			default:
				select {
				case <-updates:
				default:
				}
				select {
				case updates <- book:
				default:
				}
			}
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
	for ctx.Err() == nil {
		timer := time.NewTimer(max(0, time.Until(next)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-activity.wake:
			timer.Stop()
			next = activity.quietAt()
			continue
		case <-timer.C:
		}
		work, cancel, quiet := activity.attempt(ctx)
		if !quiet {
			next = activity.quietAt()
			continue
		}
		queued := time.Now()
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
			update := depthFallback{
				book:   book,
				waited: max(0, time.UnixMilli(book.SnapshotStartedAtMs).Sub(queued)),
			}
			select {
			case updates <- update:
			default:
				select {
				case <-updates:
				default:
				}
				select {
				case updates <- update:
				default:
				}
			}
		}
		// Start-to-start cadence keeps a slow but successful HTTP response
		// from consuming the next refresh interval as well as its own time.
		next = queued.Add(snapshotInterval)
		if resumed {
			next = activity.quietAt()
		}
	}
	return ctx.Err()
}

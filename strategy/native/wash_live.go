package native

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/hmlax/muskdeer/deer"
	"github.com/hmlax/muskdeer/deer/logging"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	values "github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
)

// washControlInterval is how often one read refreshes every WashTrade
// instance's live values; execution refreshes its own copy at the same pace.
const washControlInterval = 500 * time.Millisecond

// errWashRestructure ends a subscription whose sampling structure (following
// each trade, or a sampling interval) changed live; the worker resubscribes
// at once with the new structure. It is not a failure.
var errWashRestructure = errors.New("wash sampling changed")

// washLive holds one WashTrade instance's current settings. A control loop
// refreshes it beside the event path; events read only this memory.
type washLive struct {
	startup *venueconfig.RuntimeConfig
	current atomic.Pointer[venueconfig.RuntimeConfig]
}

func newWashLive(cfg *venueconfig.RuntimeConfig) *washLive {
	live := &washLive{startup: cfg}
	live.current.Store(cfg)
	return live
}

func (l *washLive) settings() *venueconfig.RuntimeConfig { return l.current.Load() }

// washSampling identifies the subscription structure: following every trade,
// or sampling at one interval.
func washSampling(cfg *venueconfig.RuntimeConfig) (bool, time.Duration) {
	return values.WashFollowsSource(cfg.Venue), cfg.Venue.GetSyntheticTape().GetInterval().AsDuration()
}

// washControls refreshes every WashTrade instance of this process with one
// database read per interval. A failed or partial read keeps the last values:
// strategy is not the authority, execution re-checks every request against
// its own current copy.
type washControls struct {
	db        *gorm.DB
	instances map[int64]*washLive
}

func (c *washControls) add(cfg *venueconfig.RuntimeConfig) *washLive {
	live := newWashLive(cfg)
	c.instances[cfg.InstanceID] = live
	return live
}

func (c *washControls) worker(logger *logging.Logger) deer.Worker {
	return deer.Worker{
		Name: values.SyntheticWorker + "controls",
		Run: func(ctx context.Context) error {
			failed := false
			for ctx.Err() == nil {
				op, cancel := context.WithTimeout(ctx, time.Second)
				err := c.refresh(op)
				cancel()
				if err != nil && !failed && ctx.Err() == nil {
					if e := logger.LogAttrs(ctx, slog.LevelWarn, values.StateRecovering, slog.String("component", "wash_control")); e != nil {
						return e
					}
				}
				failed = err != nil
				if err := values.Wait(ctx, washControlInterval); err != nil {
					return nil
				}
			}
			return nil
		},
	}
}

func (c *washControls) refresh(ctx context.Context) error {
	revisions := make(map[int64]int64, len(c.instances))
	for id, live := range c.instances {
		revisions[id] = live.startup.Revision
	}
	current, err := instanceconfig.CurrentParametersFor(ctx, c.db, revisions)
	if err != nil {
		return err
	}
	for id, parameters := range current {
		live := c.instances[id]
		if settings, err := instanceconfig.LiveSettings(live.startup, parameters); err == nil {
			live.current.Store(settings)
		}
	}
	return nil
}

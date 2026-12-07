package venue

import (
	"context"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// liveControlInterval is how often one read refreshes every instance's
// current parameters; strategy refreshes its own copies at the same pace.
const liveControlInterval = 500 * time.Millisecond

// settings returns the instance's current settings: those loaded at startup
// with the values edited while running applied (execution timing, the maker,
// grid and long-grid sections, the WashTrade cap, fraction and interval).
// Identity, revision, profiles and every fixed value stay those loaded.
// Read it once per decision so one decision never mixes two edits.
func (r *Runtime) settings() *venueconfig.RuntimeConfig {
	if live := r.live.Load(); live != nil {
		return live
	}
	return r.cfg
}

// watchControls is the control-plane loop beside all instance work. Each pass
// reads every instance's current parameters once and, separately, the
// WashTrade enable/revision flags, so edits made while running apply within
// about one interval without a restart. A failed read keeps the last values.
func (r *Instances) watchControls(ctx context.Context) error {
	if len(r.ordered) == 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	var washes []*Runtime
	for _, child := range r.ordered {
		if child.cfg.Template == domain.StrategyTemplateWashTrade {
			washes = append(washes, child)
		}
	}
	db, logger := r.ordered[0].db, r.ordered[0].logger
	washFailed, liveFailed := false, false
	for ctx.Err() == nil {
		op, cancel := context.WithTimeout(ctx, min(r.timeout, time.Second))
		var washErr error
		if len(washes) > 0 {
			washErr = refreshWashControls(op, db, washes)
		}
		liveErr := refreshLiveSettings(op, db, r.ordered)
		cancel()
		r.followOperationTimeouts()
		if washErr != nil && !washFailed && ctx.Err() == nil {
			if err := logger.LogAttrs(ctx, slog.LevelWarn, native.StateRecovering, slog.String("component", "wash_control")); err != nil {
				return err
			}
		}
		if liveErr != nil && !liveFailed && ctx.Err() == nil {
			if err := logger.LogAttrs(ctx, slog.LevelWarn, native.StateRecovering, slog.String("component", "live_settings")); err != nil {
				return err
			}
		}
		washFailed, liveFailed = washErr != nil, liveErr != nil
		if err := native.Wait(ctx, liveControlInterval); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// refreshLiveSettings applies the current parameters of every listed instance
// that still runs at its loaded revision. A stopped or re-revisioned instance
// keeps its values: it is stopping, or a restart loads the next revision.
func refreshLiveSettings(ctx context.Context, db *gorm.DB, children []*Runtime) error {
	revisions := make(map[int64]int64, len(children))
	for _, child := range children {
		revisions[child.cfg.InstanceID] = child.cfg.Revision
	}
	current, err := instanceconfig.CurrentParametersFor(ctx, db, revisions)
	if err != nil {
		return err
	}
	for _, child := range children {
		parameters := current[child.cfg.InstanceID]
		if parameters == nil {
			continue
		}
		settings, err := instanceconfig.LiveSettings(child.cfg, parameters)
		if err != nil {
			continue // Only a new revision can restructure an instance.
		}
		child.live.Store(settings)
	}
	return nil
}

// followOperationTimeouts bounds the shared SDK session by the longest current
// operation timeout (at least one second, as at startup). Every call is also
// bounded by its own instance's timeout; this only keeps a live increase from
// being cut short by the value the session was dialed with.
func (r *Instances) followOperationTimeouts() {
	session := r.client.Load()
	if session == nil {
		return
	}
	setter, ok := session.Client.(gateway.OperationTimeoutSetter)
	if !ok {
		return
	}
	timeout := time.Second
	for _, child := range r.ordered {
		timeout = max(timeout, child.settings().OperationTimeout)
	}
	setter.SetOperationTimeout(timeout)
}

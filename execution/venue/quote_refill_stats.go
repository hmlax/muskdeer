package venue

import (
	"context"
	"log/slog"
	"slices"
	"time"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// Bounded labels for the same-round refill decision. They are diagnostics
// only: no label changes what a round sends, retires or reports as failed.
const (
	refillComplete         = "complete"          // Nothing was missing after retirement.
	refillNothingRetired   = "nothing_retired"   // Pending, but no acknowledged cancellation.
	refillRetirementFailed = "retirement_failed" // The round failed before the refill.
	refillSameUnblocked    = "same_unblocked"    // Same target; no retired order blocked it.
	refillSameFill         = "same_fill"         // Same target refilled.
	refillNewestSource     = "newest_source"     // Fresh source book unavailable.
	refillNewestAuthority  = "newest_authority"  // Newest target failed authority checks.
	refillNewestTargets    = "newest_targets"    // Newest target failed target validation.
	refillNewestRetention  = "newest_retention"  // Resting levels could not be computed.
	refillNewestUnblocked  = "newest_unblocked"  // No newest target was blocked by a retired order.
	refillNewestFill       = "newest_fill"       // Newest target placed more than a clamp.
	refillNewestNone       = "newest_none"       // Newest target placed nothing.
	// The newest side placed only a clamp: an own order still blocks its best
	// price. this_round means that order sits at a price of the target this
	// round first filled; older means it predates this round's target.
	refillNewestClampThisRound = "newest_clamp_this_round"
	refillNewestClampOlder     = "newest_clamp_older"
	refillError                = "error" // The refill's own sends failed.

	quoteRefillStatsMessage  = "QUOTE_REFILL_STATS"
	quoteRefillStatsInterval = 30 * time.Second
)

// quoteRefillStats counts refill outcomes between reports. Only the maker's
// single round writer touches it.
type quoteRefillStats struct {
	since   time.Time
	all     map[string]int
	clamped map[string]int // Rounds whose first fill already used a clamp.
}

func (r *Runtime) noteQuoteRefill(clamped bool, outcome string, err error) {
	if err != nil {
		outcome = refillError
	}
	if r.refillStats == nil {
		r.refillStats = &quoteRefillStats{since: time.Now(), all: make(map[string]int), clamped: make(map[string]int)}
	}
	r.refillStats.all[outcome]++
	if clamped {
		r.refillStats.clamped[outcome]++
	}
}

// reportQuoteRefill logs and resets the counts at most once per interval.
func (r *Runtime) reportQuoteRefill(ctx context.Context, symbol string) error {
	stats := r.refillStats
	if stats == nil || time.Since(stats.since) < quoteRefillStatsInterval {
		return nil
	}
	r.refillStats = nil
	group := func(counts map[string]int) []any {
		keys := make([]string, 0, len(counts))
		for key := range counts {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		attrs := make([]any, 0, len(keys))
		for _, key := range keys {
			attrs = append(attrs, slog.Int(key, counts[key]))
		}
		return attrs
	}
	return r.logger.LogAttrs(ctx, slog.LevelInfo, quoteRefillStatsMessage, slog.String("symbol", symbol),
		slog.Int64("window_ms", time.Since(stats.since).Milliseconds()),
		slog.Group("all", group(stats.all)...), slog.Group("first_fill_clamped", group(stats.clamped)...))
}

func quoteTargetKeys(targets []*commonv1.VenueTarget) map[string]bool {
	keys := make(map[string]bool, len(targets))
	for _, target := range targets {
		if price, err := native.Value(target.Price, false, false); err == nil {
			keys[target.Side+"/"+price.String()] = true
		}
	}
	return keys
}

// newestRefillResult labels a newest-target refill that placed placed orders.
// A lone clamp names whether its blocker sits at a price of the target this
// round first filled (earlier) or predates it.
func (cycle *quoteCycle) newestRefillResult(placed uint32, earlier map[string]bool) string {
	if placed == 0 {
		return refillNewestNone
	}
	if placed > 1 || len(cycle.touchClamps) == 0 {
		return refillNewestFill
	}
	tick, err := native.Value(cycle.profile.GetPriceTick(), false, false)
	if err != nil {
		return refillNewestClampOlder
	}
	for side, clamp := range cycle.touchClamps {
		blocker, opposite := clamp.Add(tick), domain.SideSell
		if side == domain.SideSell {
			blocker, opposite = clamp.Sub(tick), domain.SideBuy
		}
		if earlier[string(opposite)+"/"+blocker.String()] {
			return refillNewestClampThisRound
		}
	}
	return refillNewestClampOlder
}

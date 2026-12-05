package venue

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// QUOTE_SEND_STATS splits each direct maker cancel and BatchPlace call into
// the wait for this process's send pool, the wait for an SDK stream (gRPC
// NewStream, including any per-connection stream limit), and the server round
// trip after the body was sent, plus the deadline left at that point. These
// are diagnostics only: nothing here changes admission, deadlines, retries or
// how an outcome is reported.
const (
	quoteSendStatsMessage = "QUOTE_SEND_STATS"
	quoteSendSampleLimit  = 4096
)

type quoteDurations struct {
	values  []time.Duration
	dropped int
}

func (d *quoteDurations) add(value time.Duration) {
	if len(d.values) < quoteSendSampleLimit {
		d.values = append(d.values, value)
		return
	}
	d.dropped++
}

// Quantiles are in per mille so no binary floating point is involved.
const (
	quoteMinimum = 0
	quoteP10     = 100
	quoteP50     = 500
	quoteP90     = 900
	quoteP99     = 990
	quoteMaximum = 1000
)

var quoteQuantileLabels = map[int]string{quoteMinimum: "min", quoteP10: "p10", quoteP50: "p50", quoteP90: "p90", quoteP99: "p99", quoteMaximum: "max"}

// attrs reports quantiles in whole microseconds; low quantiles matter for
// the deadline left, high ones for waits.
func (d *quoteDurations) attrs(perMille ...int) []any {
	if len(d.values) == 0 {
		return nil
	}
	sorted := slices.Clone(d.values)
	slices.Sort(sorted)
	attrs := []any{slog.Int("n", len(sorted))}
	for _, q := range perMille {
		attrs = append(attrs, slog.Int64(quoteQuantileLabels[q], sorted[q*(len(sorted)-1)/1000].Microseconds()))
	}
	if d.dropped > 0 {
		attrs = append(attrs, slog.Int("dropped", d.dropped))
	}
	return attrs
}

type quoteSendOperation struct {
	calls, orders int
	outcomes      map[string]int
	pool          quoteDurations // Process send pool wait, per wave.
	stream        quoteDurations // SDK entry until the body could be sent.
	server        quoteDurations // Body sent until the call returned.
	left          quoteDurations // Deadline left when the body was sent.
}

// quoteSendStats is shared by the round writer and its concurrent cancel
// owners, so it carries its own lock.
type quoteSendStats struct {
	mu         sync.Mutex
	since      time.Time
	operations map[string]*quoteSendOperation
}

func (s *quoteSendStats) operation(name string) *quoteSendOperation {
	if s.operations == nil {
		s.operations, s.since = make(map[string]*quoteSendOperation), time.Now()
	}
	operation := s.operations[name]
	if operation == nil {
		operation = &quoteSendOperation{outcomes: make(map[string]int)}
		s.operations[name] = operation
	}
	return operation
}

func (r *Runtime) noteQuotePoolWait(name string, wait time.Duration) {
	r.sendStats.mu.Lock()
	defer r.sendStats.mu.Unlock()
	r.sendStats.operation(name).pool.add(wait)
}

// noteQuoteCall records one SDK call carrying orders. An unobserved call
// (rejected before the adapter) still counts its outcome.
func (r *Runtime) noteQuoteCall(name string, orders int, err error, call gateway.WashCallObservation, observed bool) {
	label := quoteSendOutcome(err)
	if err != nil && observed && call.TransportEntered {
		label += "@" + call.Phase // A bounded set of transport phases.
	}
	r.sendStats.mu.Lock()
	defer r.sendStats.mu.Unlock()
	operation := r.sendStats.operation(name)
	operation.calls++
	operation.orders += orders
	operation.outcomes[label]++
	if !observed || call.BodyStartedAtUnixNano == 0 {
		return
	}
	body := time.Unix(0, call.BodyStartedAtUnixNano)
	operation.stream.add(body.Sub(call.StartedAt))
	operation.server.add(call.CompletedAt.Sub(body))
	if call.BodyDeadlineSet {
		operation.left.add(call.BodyDeadlineRemaining)
	}
}

func quoteSendOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, gateway.ErrNotDispatched):
		return "not_sent"
	case errors.Is(err, domain.ErrOutcomeUnknown):
		return "unknown"
	case errors.Is(err, gateway.ErrQuoteRejected):
		return "rejected"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "context_end"
	default:
		return "error"
	}
}

// reportQuoteSends logs and resets the statistics at most once per interval.
func (r *Runtime) reportQuoteSends(ctx context.Context, symbol string) error {
	r.sendStats.mu.Lock()
	operations, since := r.sendStats.operations, r.sendStats.since
	if operations == nil || time.Since(since) < quoteRefillStatsInterval {
		r.sendStats.mu.Unlock()
		return nil
	}
	r.sendStats.operations = nil
	r.sendStats.mu.Unlock()
	names := make([]string, 0, len(operations))
	for name := range operations {
		names = append(names, name)
	}
	slices.Sort(names)
	attrs := []slog.Attr{slog.String("symbol", symbol), slog.Int64("window_ms", time.Since(since).Milliseconds())}
	for _, name := range names {
		operation := operations[name]
		outcomes := make([]string, 0, len(operation.outcomes))
		for outcome := range operation.outcomes {
			outcomes = append(outcomes, outcome)
		}
		slices.Sort(outcomes)
		counts := make([]any, 0, len(outcomes))
		for _, outcome := range outcomes {
			counts = append(counts, slog.Int(outcome, operation.outcomes[outcome]))
		}
		attrs = append(attrs, slog.Group(name,
			slog.Int("calls", operation.calls), slog.Int("orders", operation.orders), slog.Group("outcomes", counts...),
			slog.Group("pool_wait_us", operation.pool.attrs(quoteP50, quoteP90, quoteP99, quoteMaximum)...),
			slog.Group("stream_us", operation.stream.attrs(quoteP50, quoteP90, quoteP99, quoteMaximum)...),
			slog.Group("server_us", operation.server.attrs(quoteP50, quoteP90, quoteP99, quoteMaximum)...),
			slog.Group("left_at_body_us", operation.left.attrs(quoteMinimum, quoteP10, quoteP50)...)))
	}
	return r.logger.LogAttrs(ctx, slog.LevelInfo, quoteSendStatsMessage, attrs...)
}

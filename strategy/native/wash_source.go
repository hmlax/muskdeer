package native

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/hmlax/muskdeer/deer/logging"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	values "github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/deer/trading/washflow"
)

const washSourceStatsMessage = "WASH_SOURCE_STATS"

type washSourceStats struct {
	received  int64
	duplicate int64
	invalid   int64
	tooSmall  int64
	submitted int64
	published int64
	unknown   int64
	failed    int64
	last      int64
}

type washSourceJob struct {
	input  *pb.WashTradeRequest
	timing washflow.Timing
}

func followWashSource(ctx context.Context, live *washLive, symbol string, updates <-chan *washObservation, failure <-chan error, send func(context.Context, *pb.WashTradeRequest) error, logger *logging.Logger) error {
	work, cancel := context.WithCancel(ctx)
	jobs := make(chan *washSourceJob)
	completed := make(chan error, values.WashSourceConcurrency)
	var joined sync.WaitGroup
	for range values.WashSourceConcurrency {
		joined.Go(func() {
			for {
				select {
				case <-work.Done():
					return
				case job := <-jobs:
					// At most four results can remain after the coordinator stops.
					completed <- dispatchWashSource(work, live.settings(), job, send)
				}
			}
		})
	}
	defer func() { cancel(); joined.Wait() }()
	stats := &washSourceStats{}
	inflight := 0
	var sourceErr error
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	// A live change to sampling stops new admissions; sent requests drain
	// under their own deadlines before the worker resubscribes.
	sampling := time.NewTicker(washControlInterval)
	defer sampling.Stop()
	for {
		if sourceErr != nil && inflight == 0 {
			return sourceErr
		}
		incoming := updates
		if inflight == values.WashSourceConcurrency || sourceErr != nil {
			incoming = nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failure:
			// An input-stream failure stops new admissions but does not cancel
			// requests already sent. Their original deadlines still bound drain.
			sourceErr = err
			failure = nil
		case err := <-completed:
			inflight--
			recordWashSourceResult(stats, err)
		case <-sampling.C:
			if follow, _ := washSampling(live.settings()); !follow && sourceErr == nil {
				sourceErr, failure = errWashRestructure, nil
			}
		case observation := <-incoming:
			job := prepareWashSource(ctx, live.settings(), symbol, observation, stats)
			if job == nil {
				continue
			}
			select {
			case jobs <- job:
				inflight++
				stats.submitted++
			case <-ctx.Done():
				return ctx.Err()
			}
		case <-ticker.C:
			if err := logger.LogAttrs(ctx, slog.LevelInfo, washSourceStatsMessage,
				slog.String("symbol", symbol), slog.Int64("received", stats.received),
				slog.Int64("duplicate", stats.duplicate), slog.Int64("invalid", stats.invalid),
				slog.Int64("too_small", stats.tooSmall), slog.Int64("submitted", stats.submitted),
				slog.Int64("published", stats.published), slog.Int64("unknown", stats.unknown), slog.Int64("failed", stats.failed)); err != nil {
				return err
			}
		}
	}
}

// Each source identity is consumed once before calling the SDK. A lost reply
// never retries it; later events retain their own original freshness deadline.
func publishWashSource(ctx context.Context, live *washLive, symbol string, observation *washObservation, send func(context.Context, *pb.WashTradeRequest) error, stats *washSourceStats) {
	cfg := live.settings()
	job := prepareWashSource(ctx, cfg, symbol, observation, stats)
	if job == nil {
		return
	}
	stats.submitted++
	recordWashSourceResult(stats, dispatchWashSource(ctx, cfg, job, send))
}

// Only the coordinator mutates source counters and the high-water identity.
// Validation and initial calculation stay in source order, before dispatch.
func prepareWashSource(ctx context.Context, cfg *venueconfig.RuntimeConfig, symbol string, observation *washObservation, stats *washSourceStats) *washSourceJob {
	dequeued := time.Now()
	stats.received++
	trade := observation.trade
	id, err := values.TradeSequence(trade)
	if err != nil {
		stats.invalid++
		return nil
	}
	if id <= stats.last {
		stats.duplicate++
		return nil
	}
	if values.ValidateTrade(trade, symbol, time.Now()) != nil || trade.GetPublisher().GetAccountId() != values.TradeKey(symbol) {
		stats.invalid++
		return nil
	}
	stats.last = id
	input := &pb.WashTradeRequest{
		StrategyInstanceId: cfg.InstanceID,
		StrategyRevision:   cfg.Revision,
		Symbol:             symbol,
		Source:             &pb.WashTradeRequest_Trade{Trade: trade},
	}
	target, err := values.WashTarget(cfg.Venue, input)
	if err != nil {
		stats.tooSmall++
		return nil
	}
	input.Side, input.Price, input.Quantity = target.Side, target.Price, target.Quantity
	if ctx.Err() != nil || time.Now().UnixMilli() >= trade.ValidUntilMs {
		stats.invalid++
		return nil
	}
	return &washSourceJob{
		input: input,
		timing: washflow.Timing{
			Received: observation.receivedAt,
			Dequeued: dequeued,
			Prepared: time.Now(),
		},
	}
}

func dispatchWashSource(ctx context.Context, cfg *venueconfig.RuntimeConfig, job *washSourceJob, send func(context.Context, *pb.WashTradeRequest) error) error {
	deadline := job.timing.Prepared.Add(cfg.OperationTimeout)
	if sourceDeadline := time.UnixMilli(job.input.GetTrade().ValidUntilMs); sourceDeadline.Before(deadline) {
		deadline = sourceDeadline
	}
	op, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := op.Err(); err != nil {
		return err
	}
	return send(washflow.With(op, job.timing), job.input)
}

func recordWashSourceResult(stats *washSourceStats, err error) {
	switch {
	case errors.Is(err, domain.ErrBelowMarketMinimum):
		stats.submitted--
		stats.tooSmall++
	case err == nil:
		stats.published++
	case errors.Is(err, domain.ErrOutcomeUnknown):
		stats.unknown++
	default:
		stats.failed++
	}
}

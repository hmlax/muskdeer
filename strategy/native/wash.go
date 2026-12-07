package native

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hmlax/muskdeer/deer"
	"github.com/hmlax/muskdeer/deer/logging"
	config "github.com/hmlax/muskdeer/deer/pb/common/config/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	market "github.com/hmlax/muskdeer/deer/pb/market/venue/v1"
	"github.com/hmlax/muskdeer/deer/rpcclient"
	"github.com/hmlax/muskdeer/deer/rpcsecurity"
	"github.com/hmlax/muskdeer/deer/tracing"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	values "github.com/hmlax/muskdeer/deer/trading/native"
)

type washObservation struct {
	book       *common.VenueBook
	trade      *common.VenueTrade
	receivedAt time.Time
}

func washWorkers(live *washLive, factory *rpcclient.Factory, logger *logging.Logger) []deer.Worker {
	cfg := live.startup
	if !cfg.Venue.GetSyntheticTape().GetEnabled() {
		return nil
	}
	var workers []deer.Worker
	for _, profile := range cfg.Venue.SyntheticTape.Profiles {
		workers = append(workers, deer.Worker{
			Name: values.SyntheticWorker + values.WorkerSymbol(profile.Symbol),
			Run: func(ctx context.Context) error {
				sender := &washSender{live: live}
				for ctx.Err() == nil {
					err := factory.Subscribe(ctx, rpcclient.Target{Service: rpcsecurity.ServiceMarket}, func(work context.Context, conn grpc.ClientConnInterface) error {
						return subscribeWash(work, live, profile.Symbol, market.NewMarketClient(conn), func(send context.Context, input *execution.WashTradeRequest) error {
							send, span := factory.StartOperation(send, "strategy.washtrade")
							span.SetAttributes(attribute.String("market.symbol", profile.Symbol), attribute.Int64("strategy.instance_id", cfg.InstanceID))
							defer span.End()
							client, err := factory.Client(rpcclient.Target{Service: rpcsecurity.ServiceExecution})
							if err != nil {
								tracing.RecordError(send, err)
								return err
							}
							reply, err := sender.send(send, execution.NewExecutionClient(client), input)
							if err != nil {
								tracing.RecordError(send, err)
								return err
							}
							if reply.GetState() == values.SyntheticSkippedMinimum {
								return domain.ErrBelowMarketMinimum
							}
							if reply.GetState() == values.SyntheticUnknown {
								tracing.RecordError(send, domain.ErrOutcomeUnknown)
								return domain.ErrOutcomeUnknown
							}
							if reply.GetState() != values.SyntheticPublished && reply.GetState() != values.SyntheticUnknown {
								tracing.RecordError(send, values.ErrInvalid)
								return values.ErrInvalid
							}
							return nil
						}, logger)
					})
					if errors.Is(err, errWashRestructure) {
						continue // A live sampling change resubscribes at once.
					}
					if err != nil && ctx.Err() == nil {
						if err := logger.LogAttrs(ctx, slog.LevelWarn, values.StateRecovering, slog.String("symbol", profile.Symbol)); err != nil {
							return err
						}
					}
					if err := values.Wait(ctx, max(live.settings().Venue.SyntheticTape.Interval.AsDuration(), 100*time.Millisecond)); err != nil {
						return err
					}
				}
				return ctx.Err()
			},
		})
	}
	return workers
}

// Only this subscription scope owns the receiver goroutine. The one-frame
// buffer coalesces source bursts while SDK publication is in progress. The
// mode is fixed for the revision; the sampling structure is taken from the
// current settings and a live change ends the subscription with
// errWashRestructure so the worker resubscribes with the new structure.
func subscribeWash(ctx context.Context, live *washLive, symbol string, client market.MarketClient, send func(context.Context, *execution.WashTradeRequest) error, logger *logging.Logger) error {
	cfg := live.settings()
	follow, interval := washSampling(cfg)
	if interval == 0 && (!follow || cfg.InstanceID <= 0) {
		return values.ErrInvalid
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	var receive func() (*washObservation, error)
	if cfg.Venue.SyntheticTape.Mode == config.SyntheticTapeMode_SYNTHETIC_TAPE_MODE_AGG_TRADE {
		stream, err := client.SubscribeTrades(work, &market.TradeRequest{Symbol: symbol})
		if err != nil {
			return err
		}
		receive = func() (*washObservation, error) { v, err := stream.Recv(); return &washObservation{trade: v}, err }
	} else {
		stream, err := client.SubscribeBooks(work, &market.BookRequest{Symbol: symbol})
		if err != nil {
			return err
		}
		receive = func() (*washObservation, error) { v, err := stream.Recv(); return &washObservation{book: v}, err }
	}
	capacity := 1
	if follow {
		capacity = values.WashSourceQueueCapacity
	}
	updates := make(chan *washObservation, capacity)
	failure := make(chan error, 1)
	var joined sync.WaitGroup
	joined.Go(func() { receiveWash(work, receive, updates, failure, follow) })
	defer func() { cancel(); joined.Wait() }()
	if follow {
		return followWashSource(work, live, symbol, updates, failure, send, logger)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var last int64
	side := domain.SideBuy
	for {
		select {
		case <-work.Done():
			return work.Err()
		case err := <-failure:
			if errors.Is(err, io.EOF) {
				return io.EOF
			}
			return err
		case <-ticker.C:
			cfg = live.settings()
			if now, every := washSampling(cfg); now != follow || every != interval {
				return errWashRestructure
			}
			select {
			case observation := <-updates:
				sourceID := observation.book.GetSequence()
				if observation.trade != nil {
					var err error
					sourceID, err = values.TradeSequence(observation.trade)
					if err != nil {
						continue
					}
				}
				if sourceID <= last {
					continue
				}
				last = sourceID
				input := &execution.WashTradeRequest{
					StrategyInstanceId: cfg.InstanceID,
					StrategyRevision:   cfg.Revision,
					Symbol:             symbol,
					Side:               string(side),
				}
				if observation.trade != nil {
					input.Source = &execution.WashTradeRequest_Trade{Trade: observation.trade}
				} else {
					input.Source = &execution.WashTradeRequest_Book{Book: observation.book}
				}
				target, err := values.WashTarget(cfg.Venue, input)
				if err != nil {
					continue
				}
				input.Side, input.Price, input.Quantity = target.Side, target.Price, target.Quantity
				op, end := context.WithTimeout(work, cfg.OperationTimeout)
				err = send(op, input)
				end()
				if side == domain.SideBuy {
					side = domain.SideSell
				} else {
					side = domain.SideBuy
				}
				if err != nil && !errors.Is(err, domain.ErrBelowMarketMinimum) && work.Err() == nil && status.Code(err) != codes.FailedPrecondition && status.Code(err) != codes.ResourceExhausted {
					if err := logger.LogAttrs(work, slog.LevelWarn, values.StateRecovering, slog.String("symbol", symbol)); err != nil {
						return err
					}
				}
			default:
			}
		}
	}
}

func receiveWash(ctx context.Context, receive func() (*washObservation, error), updates chan *washObservation, failure chan<- error, follow bool) {
	for {
		observation, err := receive()
		if err != nil {
			failure <- err
			return
		}
		observation.receivedAt = time.Now()
		if follow {
			select {
			case updates <- observation:
			case <-ctx.Done():
				return
			}
			continue
		}
		select {
		case updates <- observation:
		default:
			select {
			case <-updates:
			default:
			}
			select {
			case updates <- observation:
			case <-ctx.Done():
				return
			}
		}
	}
}

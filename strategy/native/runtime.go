package native

import (
	"context"
	"crypto/rand"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"gorm.io/gorm"

	"github.com/hmlax/muskdeer/deer"
	"github.com/hmlax/muskdeer/deer/logging"
	configv1 "github.com/hmlax/muskdeer/deer/pb/common/config/v1"
	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	executionvenuev1 "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	marketvenuev1 "github.com/hmlax/muskdeer/deer/pb/market/venue/v1"
	portfoliovenuev1 "github.com/hmlax/muskdeer/deer/pb/portfolio/venue/v1"
	"github.com/hmlax/muskdeer/deer/rpcclient"
	"github.com/hmlax/muskdeer/deer/rpcsecurity"
	"github.com/hmlax/muskdeer/deer/tracing"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	values "github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/repository"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
)

// Workers describes one fenced, bounded maker actor per configured fund.
func Workers(ctx context.Context, db *gorm.DB, owner string, input *configv1.BusinessRuntime, factory *rpcclient.Factory, logger *logging.Logger) ([]deer.Worker, error) {
	cfg, err := venueconfig.LoadRuntime(ctx, db, input, nil)
	if err != nil {
		return nil, err
	}
	return configuredWorkers(db, owner, cfg, factory, logger)
}

// InstanceWorkers dispatches independent immutable instance parameters.
// WashTrade instances share one control loop that refreshes their live
// values; other strategies read theirs on each of their own control reads.
func InstanceWorkers(db *gorm.DB, owner string, instances []*instanceconfig.Instance, factory *rpcclient.Factory, logger *logging.Logger) ([]deer.Worker, error) {
	var result []deer.Worker
	controls := &washControls{db: db, instances: make(map[int64]*washLive)}
	for _, instance := range instances {
		if instance == nil || instance.ID <= 0 {
			return nil, instanceconfig.ErrInvalid
		}
		settings, err := instance.Settings()
		if err != nil {
			return nil, err
		}
		var workers []deer.Worker
		if settings.Template == domain.StrategyTemplateWashTrade {
			workers = washWorkers(controls.add(settings), factory, logger)
		} else if workers, err = configuredWorkers(db, owner, settings, factory, logger); err != nil {
			return nil, err
		}
		for _, worker := range workers {
			worker.Name += "." + strconv.FormatInt(instance.ID, 10)
			result = append(result, worker)
		}
	}
	if len(controls.instances) > 0 {
		result = append(result, controls.worker(logger))
	}
	return result, nil
}

func configuredWorkers(db *gorm.DB, owner string, cfg *venueconfig.RuntimeConfig, factory *rpcclient.Factory, logger *logging.Logger) ([]deer.Worker, error) {
	var leases domain.LeaseRepository
	if cfg.InstanceID == 0 {
		var err error
		leases, err = repository.NewLeases(db)
		if err != nil {
			return nil, err
		}
	}
	var workers []deer.Worker
	for _, profile := range cfg.Venue.Profiles {
		if cfg.Template == domain.StrategyTemplateWashTrade {
			continue
		}
		// This metadata is owned by this worker and has no account state.
		rules := &targetRules{}
		workers = append(workers, deer.Worker{
			Name: "strategy.native." + values.WorkerSymbol(strings.ToLower(profile.Symbol)),
			Run: func(ctx context.Context) error {
				if directMakerWorker(cfg) {
					return runDirectMaker(ctx, db, factory, cfg, profile, rules, logger)
				}
				failed := false
				// current carries the instance's live values from its last
				// control read; the next tick and wait use them.
				current := cfg
				for ctx.Err() == nil {
					op, cancel := context.WithTimeout(ctx, current.OperationTimeout)
					next, err := tick(op, db, leases, factory, owner, cfg, profile, rules)
					cancel()
					if next != nil {
						current = next
					}
					if err != nil && !failed && ctx.Err() == nil {
						if e := logger.LogAttrs(ctx, slog.LevelWarn, values.StateRecovering, slog.String("symbol", profile.Symbol)); e != nil {
							return e
						}
					}
					failed = err != nil
					if err := values.Wait(ctx, current.PollInterval); err != nil {
						return err
					}
				}
				return ctx.Err()
			},
		})
	}
	return append(workers, syntheticWorkers(db, owner, cfg, factory, logger, leases)...), nil
}

// tick runs one control read and proposal. It returns the instance's current
// settings (its startup settings with live values applied) so the caller's
// next tick and wait use them; nil keeps the caller's previous values.
func tick(ctx context.Context, db *gorm.DB, leases domain.LeaseRepository, factory *rpcclient.Factory, owner string, startup *venueconfig.RuntimeConfig, profile *commonv1.VenueProfilePolicy, rules *targetRules) (current *venueconfig.RuntimeConfig, result error) {
	ctx, span := factory.StartOperation(ctx, "strategy.quote")
	span.SetAttributes(attribute.String("market.symbol", profile.Symbol))
	defer func() { tracing.RecordError(ctx, result); span.End() }()
	cfg := startup
	if startup.InstanceID > 0 {
		// Running processes read every live value on each control read; an
		// edit that keeps the revision applies from this tick on.
		parameters, err := instanceconfig.CurrentParameters(ctx, db, startup.InstanceID, startup.Revision)
		if err != nil || parameters == nil {
			return nil, err
		}
		if cfg, err = instanceconfig.LiveSettings(startup, parameters); err != nil {
			return nil, err
		}
		current = cfg
	}
	if cfg.InstanceID > 0 {
		account, err := venueconfig.CurrentProfile(ctx, db, profile)
		if err != nil {
			return current, err
		}
		profile = account
	}
	descriptor := &commonv1.VenueAuthority{AccountId: values.StrategyKey(profile.UserId, profile.FundId)}
	if cfg.InstanceID == 0 {
		token, err := values.KeepLease(ctx, leases, domain.LeaseKey{
			Kind:      domain.LeaseKindExecution,
			AccountID: values.StrategyKey(profile.UserId, profile.FundId),
		}, owner, cfg.Venue.LeaseTtl.AsDuration())
		if err != nil {
			return current, err
		}
		descriptor = values.Authority(token)
	}
	market, err := factory.Client(rpcclient.Target{Service: rpcsecurity.ServiceMarket})
	if err != nil {
		return current, err
	}
	if cfg.LongGrid != nil {
		book, err := marketvenuev1.NewMarketClient(market).GetBook(ctx, &marketvenuev1.BookRequest{Symbol: profile.Symbol})
		if err != nil {
			return current, err
		}
		conn, err := factory.Client(rpcclient.Target{Service: rpcsecurity.ServiceExecution})
		if err != nil {
			return current, err
		}
		_, err = executionvenuev1.NewExecutionClient(conn).EvaluateLongGrid(ctx, &executionvenuev1.LongGridRequest{
			StrategyInstanceId: cfg.InstanceID,
			StrategyRevision:   cfg.Revision,
			Book:               book,
		})
		return current, err
	}
	portfolio, err := factory.Client(rpcclient.Target{Service: rpcsecurity.ServicePortfolio})
	if err != nil {
		return current, err
	}
	snapshot, readErr := portfoliovenuev1.NewPortfolioClient(portfolio).GetSnapshot(ctx, values.Scope(profile))
	// Select source prices after the account-cache RPC, so that waiting for
	// portfolio cannot consume the source frame before producing a proposal.
	book, err := marketvenuev1.NewMarketClient(market).GetBook(ctx, &marketvenuev1.BookRequest{Symbol: profile.Symbol})
	if err != nil {
		return current, err
	}
	targets, err := rules.targets(ctx, cfg, profile, book, snapshot, readErr)
	if err != nil {
		return current, err
	}
	var instance string
	if cfg.InstanceID == 0 {
		instance, err = repository.NativeExecutionInstance(ctx, db, values.ScopeKey(profile.UserId, profile.FundId))
		if err != nil {
			return current, err
		}
	}
	execution, err := factory.Client(rpcclient.Target{
		Service:    rpcsecurity.ServiceExecution,
		InstanceID: instance,
	})
	if err != nil {
		return current, err
	}
	plan := &executionvenuev1.QuotePlan{
		Scope:              values.Scope(profile),
		Book:               book,
		Strategy:           descriptor,
		Targets:            targets,
		RequestId:          rand.Text(),
		StrategyInstanceId: cfg.InstanceID,
		StrategyRevision:   cfg.Revision,
		ProposedAtUnixNano: time.Now().UnixNano(),
	}
	span.SetAttributes(attribute.String("quote.target.id", plan.RequestId), attribute.Int64("market.source.sequence", book.Sequence))
	_, err = executionvenuev1.NewExecutionClient(execution).Reconcile(ctx, plan)
	return current, err
}

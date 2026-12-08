package venue

import (
	"context"
	"crypto/rand"
	"time"

	"github.com/shopspring/decimal"
	"google.golang.org/protobuf/proto"

	commonmodelv1 "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	model "github.com/hmlax/muskdeer/deer/pb/strategy/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/strategyregistry"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

func (r *Runtime) directMaker() bool {
	return r.cfg.InstanceID > 0 && r.cfg.Template == domain.StrategyTemplateMarketMaker
}

// fullReplacementFraction retires every safe obsolete level per round; the
// depth floor still keeps the configured levels visible until replaced.
var fullReplacementFraction = decimal.NewFromInt(1)

func (r *Runtime) quoteReplacementFraction() decimal.Decimal {
	return r.replacementFraction(r.directMaker())
}

// cycleReplacementFraction follows the round's own mode, so a cycle built
// without full replacement keeps the configured rolling fraction.
func (r *Runtime) cycleReplacementFraction(cycle *quoteCycle) decimal.Decimal {
	return r.replacementFraction(cycle.fullReplacement)
}

func (r *Runtime) replacementFraction(full bool) decimal.Decimal {
	if full {
		return fullReplacementFraction
	}
	return r.cfg.ReplacementFraction
}

// quoteSettings reads the round's account policy and the instance's current
// bridge slots. A missing or disabled policy refuses new risk.
func (r *Runtime) quoteSettings(ctx context.Context, account string) (*commonmodelv1.TradingAccountPolicy, uint32, error) {
	budget, err := r.store.Budget(ctx, account)
	if err != nil || !budget.Enabled {
		return nil, 0, ErrRiskLimit
	}
	bridgeSlots, err := r.liveBridgeSlots(ctx)
	if err != nil {
		return nil, 0, quoteFailed(quoteStepObservation, err)
	}
	return budget, bridgeSlots, nil
}

// liveBridgeSlots reads the instance's current bridge slots once per round.
// A maker-only admin edit keeps the revision and applies here without a
// restart. A stopped or replaced instance keeps the loaded value: the
// per-wave configuration check refuses its sends anyway.
func (r *Runtime) liveBridgeSlots(ctx context.Context) (uint32, error) {
	if !r.directMaker() || r.db == nil {
		return r.cfg.BridgeSlots, nil
	}
	maker, err := instanceconfig.CurrentMaker(ctx, r.db, r.cfg.InstanceID, r.cfg.Revision)
	if err != nil || maker == nil {
		return r.cfg.BridgeSlots, err
	}
	return maker.BridgeSlots, nil
}

func (r *Runtime) quoteCutover(configured bool) bool {
	return configured || r.directMaker() && r.cutover.Load()
}

func (r *Runtime) submitDirectQuote(ctx context.Context, cycle *quoteCycle, target *common.VenueTarget) error {
	request, err := r.prepareDirectQuote(ctx, cycle, target)
	if err != nil {
		return err
	}
	receipt, err := r.sendDirectQuote(ctx, cycle, request)
	if err != nil {
		return err
	}
	cycle.result.Placed++
	cycle.admitted = append(cycle.admitted, target)
	cycle.placed = append(cycle.placed, quotePlacement{request: request, receipt: receipt})
	return nil
}

func (r *Runtime) prepareDirectQuote(ctx context.Context, cycle *quoteCycle, target *common.VenueTarget) (gateway.QuoteRequest, error) {
	if !validStoreContext(ctx) {
		return gateway.QuoteRequest{}, ErrInvalidConfig
	}
	price, e1 := native.Value(target.GetPrice(), false, false)
	quantity, e2 := native.Value(target.GetQuantity(), false, false)
	if e1 != nil || e2 != nil || cycle.authority.InstanceID != r.cfg.InstanceID || cycle.authority.Revision != r.cfg.Revision {
		return gateway.QuoteRequest{}, ErrInvalidSubmit
	}
	request := gateway.QuoteRequest{
		Scope: Scope{
			UserID: cycle.profile.UserId,
			FundID: cycle.profile.FundId,
			Symbol: cycle.profile.Symbol,
		},
		ClientID: native.InstanceClientPrefix(cycle.profile) + rand.Text(),
		Side:     domain.Side(target.Side),
		Price:    price,
		Quantity: quantity,
		Leverage: cycle.profile.Leverage,
	}
	if err := r.checkDirectQuoteBudget(ctx, cycle, request); err != nil {
		return gateway.QuoteRequest{}, err
	}
	return request, nil
}

// sendDirectQuote returns the receipt only alongside a nil error.
func (r *Runtime) sendDirectQuote(ctx context.Context, cycle *quoteCycle, request gateway.QuoteRequest) (*gateway.SubmitResult, error) {
	client, ok := r.client.Load().Client.(gateway.QuoteClient)
	if !ok {
		return nil, ErrInvalidConfig
	}
	bounded, release, err := r.admitDirectQuote(ctx, cycle, request)
	if err != nil {
		return nil, err
	}
	defer release()
	if batch, ok := client.(gateway.QuoteBatchClient); ok {
		outcome := r.dispatchQuoteBatch(bounded, cycle, batch, []gateway.QuoteRequest{request})[0]
		return outcome.Result, outcome.Err
	}
	markQuoteObservationDirty(bounded)
	started := time.Now()
	response, err := client.SubmitQuote(bounded, request)
	r.publishQuoteFlow(bounded, cycle, request, response, started, time.Now(), err)
	if err != nil {
		return nil, err
	}
	return response, nil
}

// admitDirectQuote preserves the per-order admission and freshness checks for
// both a single replacement and each member of a grouped SDK batch. Its caller
// owns cleanup until all accepted SDK calls have joined.
func (r *Runtime) admitDirectQuote(ctx context.Context, cycle *quoteCycle, request gateway.QuoteRequest) (context.Context, func(), error) {
	var cleanups []func()
	release := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	ready := false
	defer func() {
		if !ready {
			release()
		}
	}()
	// Admission waits consume the original observation window. They cannot
	// authorize a stale send or extend either freshness deadline.
	until := time.UnixMilli(min(cycle.authority.Book.GetValidUntilMs(), cycle.snapshot.GetValidUntilMs())).Add(-50 * time.Millisecond)
	admit, stop := context.WithDeadline(ctx, until.Add(-minimumLiveSDKWindow))
	defer stop()
	urgent := cycle.needsQuoteDepth() || cycle.needsQuoteTouch(request)
	// Keep a process-wide budget for optional full-safe size refreshes. A
	// burst of quantity changes must not occupy every transport/SDK owner
	// while another fund needs a replacement at its new best price.
	finishAdmission := r.traceQuoteAdmission(ctx, quoteOperationPlace)
	if !urgent && r.quoteRefreshSlots != nil {
		select {
		case r.quoteRefreshSlots <- struct{}{}:
			cleanups = append(cleanups, func() { <-r.quoteRefreshSlots })
		default:
			finishAdmission(errQuoteRefreshBusy)
			return nil, nil, errQuoteRefreshBusy
		}
	}
	if r.quoteBudget != nil {
		if quoteSendPermitFrom(ctx) == nil {
			permit, err := r.quoteBudget.acquire(admit)
			if err != nil {
				finishAdmission(err)
				return nil, nil, err
			}
			cleanups = append(cleanups, permit.release)
			ctx = withQuoteSendPermit(ctx, permit)
		} else if _, _, err := r.reserveQuoteSend(ctx); err != nil {
			finishAdmission(err)
			return nil, nil, err
		}
	} else if r.quoteSlots != nil {
		if urgent {
			select {
			case r.quoteSlots <- struct{}{}:
			case <-admit.Done():
				finishAdmission(admit.Err())
				return nil, nil, admit.Err()
			}
		} else {
			select {
			case r.quoteSlots <- struct{}{}:
			default:
				finishAdmission(errQuoteRefreshBusy)
				return nil, nil, errQuoteRefreshBusy
			}
		}
		cleanups = append(cleanups, func() { <-r.quoteSlots })
	}
	finishAdmission(nil)
	if !quoteConfigCheckedFrom(ctx) {
		if err := r.checkDirectQuoteConfig(ctx, cycle.profile); err != nil {
			return nil, nil, err
		}
	}
	// A wave-checked sibling admitted after cancellation never reaches the SDK.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if deadline, ok := ctx.Deadline(); !ok || min(time.Until(deadline), time.Until(until)) < minimumLiveSDKWindow {
		return nil, nil, native.ErrInvalid
	}
	bounded, cancel := context.WithTimeout(ctx, min(time.Until(until), maximumOperationTimeout))
	cleanups = append(cleanups, cancel)
	ready = true
	return bounded, release, nil
}

type quoteConfigCheckedKey struct{}

// withQuoteConfigChecked marks a wave whose current configuration was read
// immediately before its siblings are dispatched together.
func withQuoteConfigChecked(ctx context.Context) context.Context {
	return context.WithValue(ctx, quoteConfigCheckedKey{}, true)
}

func quoteConfigCheckedFrom(ctx context.Context) bool {
	checked, _ := ctx.Value(quoteConfigCheckedKey{}).(bool)
	return checked
}

// Read current configuration only. No order transaction, lease or journal is
// created or held across the external operation.
func (r *Runtime) checkDirectQuoteConfig(ctx context.Context, profile *common.VenueProfilePolicy) error {
	if r.catalog != nil {
		return r.checkCatalogConfig(ctx, profile, true)
	}
	var active int64
	err := r.db.WithContext(ctx).Model(&model.StrategyInstance{}).
		Joins("JOIN strategy_templates AS template ON template.id = strategy_instances.template_id AND template.revision = strategy_instances.template_revision AND template.enabled AND template.delete_at IS NULL").
		Joins("JOIN instruments AS instrument ON instrument.id = strategy_instances.instrument_id AND instrument.delete_at IS NULL").
		Where("strategy_instances.id = ? AND strategy_instances.revision = ? AND strategy_instances.desired_running AND strategy_instances.delete_at IS NULL", r.cfg.InstanceID, r.cfg.Revision).
		Where("strategy_instances.account_id = ? AND strategy_instances.market_data_source = ? AND strategy_instances.template = ? AND strategy_instances.implementation = ?", AccountID(profile.UserId, profile.FundId), native.Source, domain.StrategyTemplateMarketMaker, strategyregistry.ImplementationMaker).
		Where("template.strategy_type = strategy_instances.template AND template.implementation = strategy_instances.implementation AND instrument.symbol = ? AND instrument.status = ?", profile.Symbol, domain.InstrumentStatusTrading).
		Count(&active).Error
	if err != nil {
		return err
	}
	if active != 1 {
		return native.ErrInvalid
	}
	return nil
}

func (r *Runtime) checkDirectQuoteBudget(ctx context.Context, cycle *quoteCycle, request gateway.QuoteRequest) error {
	budget := cycle.budget
	if budget == nil {
		var err error
		if budget, err = r.store.Budget(ctx, AccountID(request.Scope.UserID, request.Scope.FundID)); err != nil {
			return err
		}
	}
	if !budget.Enabled || cycle.snapshot.GetMarket() == nil || budget.UserId != request.Scope.UserID || budget.FundId != request.Scope.FundID || budget.Symbol != request.Scope.Symbol ||
		cycle.snapshot.GetScope().GetUserId() != request.Scope.UserID || cycle.snapshot.GetScope().GetFundId() != request.Scope.FundID || cycle.snapshot.GetScope().GetSymbol() != request.Scope.Symbol {
		return ErrRiskLimit
	}
	gross, err := snapshotGross(cycle.snapshot, cycle.authority.Book)
	if err != nil {
		return err
	}
	added := request.Price.Mul(request.Quantity)
	for _, sent := range cycle.admitted {
		price, e1 := native.Value(sent.Price, false, false)
		quantity, e2 := native.Value(sent.Quantity, false, false)
		if e1 != nil || e2 != nil {
			return ErrInvalidSubmit
		}
		added = added.Add(price.Mul(quantity))
	}
	maximum, err := domain.ParseLedgerDecimal(budget.MaximumNotional, false, false)
	if err != nil || gross.Add(added).GreaterThan(maximum) {
		return ErrRiskLimit
	}
	live := proto.CloneOf(budget)
	live.AvailableQuote = cycle.snapshot.Available
	live.WorstFeeRate = cycle.snapshot.GetMarket().GetWorstFeeRate()
	return checkLiveBudget(live, SubmitRequest{
		Price:    request.Price,
		Quantity: request.Quantity,
		Leverage: request.Leverage,
	}, added)
}

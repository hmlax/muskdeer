package venue

import (
	"context"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	commonmodelv1 "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	executionmodelv1 "github.com/hmlax/muskdeer/deer/pb/execution/model/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/repository"
)

const minimumLiveSDKWindow = 500 * time.Millisecond

// LiveAuthority binds one source observation and the current strategy owner.
type LiveAuthority struct {
	Strategy   *commonv1.VenueAuthority
	Book       *commonv1.VenueBook
	InstanceID int64
	Revision   int64
}

// PrepareLive admits only current selected-source plans and margin obligations.
func (s *Store) PrepareLive(ctx context.Context, execution domain.LeaseToken, request SubmitRequest, authority LiveAuthority) (Prepared, error) {
	if authority.Strategy.GetAccountId() != native.StrategyKey(request.UserID, request.FundID) ||
		authority.Book.GetSymbol() != request.Symbol || authority.Book.GetSource() != native.Source || authority.Book.GetSegment() != native.Segment ||
		authority.Book.GetPublisher().GetAccountId() != native.MarketKey(request.Symbol) {
		return Prepared{}, ErrInvalidSubmit
	}
	if s.matching {
		return s.prepareMatching(ctx, request, authority)
	}
	return s.prepare(ctx, execution, request, &authority)
}

func setLiveAuthority(ctx context.Context, row *executionmodelv1.VenueOrderIntent, authority *LiveAuthority, now int64) {
	deadline, _ := ctx.Deadline()
	if authority.InstanceID != 0 {
		row.StrategyInstanceId = &authority.InstanceID
		row.StrategyRevision = &authority.Revision
	}
	row.ExpiresAt = now + min(time.Until(deadline), maximumOperationTimeout).Milliseconds()
	row.StrategyAccountId = authority.Strategy.AccountId
	row.StrategyOwnerId = authority.Strategy.OwnerId
	row.StrategyEpoch = authority.Strategy.Epoch
	row.SourceAccountId = authority.Book.Publisher.AccountId
	row.SourceOwnerId = authority.Book.Publisher.OwnerId
	row.SourceEpoch = authority.Book.Publisher.Epoch
	row.SourceUntil = authority.Book.ValidUntilMs
}

func checkLiveAuthority(ctx context.Context, tx *gorm.DB, row *executionmodelv1.VenueOrderIntent, now int64) (time.Duration, error) {
	if row.StrategyEpoch == 0 && row.SourceEpoch == 0 {
		return maximumOperationTimeout, nil // The original transport-only seam.
	}
	if err := lockCurrentInstance(ctx, tx, row.GetStrategyInstanceId(), row.GetStrategyRevision(), row.AccountId, row.Symbol, native.Source, domain.StrategyTemplateMarketMaker, domain.StrategyTemplateGrid); err != nil {
		return 0, err
	}
	remaining := time.Duration(min(row.ExpiresAt, row.SourceUntil)-now)*time.Millisecond - 50*time.Millisecond
	if remaining <= 0 || row.StrategyAccountId != native.StrategyKey(row.UserId, row.FundId) || row.SourceAccountId != native.MarketKey(row.Symbol) {
		return 0, domain.ErrLeaseLost
	}
	for _, token := range []*commonv1.VenueAuthority{
		{
			AccountId:   row.StrategyAccountId,
			OwnerId:     row.StrategyOwnerId,
			Epoch:       row.StrategyEpoch,
			ExpiresAtMs: row.ExpiresAt,
		},
		{
			AccountId:   row.SourceAccountId,
			OwnerId:     row.SourceOwnerId,
			Epoch:       row.SourceEpoch,
			ExpiresAtMs: min(row.ExpiresAt, row.SourceUntil),
		},
	} {
		left, err := repository.LockNativeAuthority(ctx, tx, token)
		if err != nil {
			return 0, err
		}
		remaining = min(remaining, left)
	}
	return remaining, nil
}

// errQuoteMargin refuses an order whose margin and worst-case fee, together
// with the round's earlier siblings, exceed the live available balance. It is
// still a risk-limit refusal (errors.Is ErrRiskLimit, reported as RISK_LIMIT);
// a direct maker can cure it by retiring stale quotes, so it is told apart
// from the account and per-order limits, which retiring cannot satisfy.
var errQuoteMargin error = quoteMarginRefusal{}

type quoteMarginRefusal struct{}

func (quoteMarginRefusal) Error() string { return messageRiskLimit + ": available margin" }
func (quoteMarginRefusal) Unwrap() error { return ErrRiskLimit }

func checkLiveBudget(budget *commonmodelv1.TradingAccountPolicy, request SubmitRequest, total decimal.Decimal) error {
	available, e1 := domain.ParseLedgerDecimal(budget.AvailableQuote, false, true)
	limit, e2 := domain.ParseLedgerDecimal(budget.MaximumOrderNotional, false, false)
	fee, e3 := domain.ParseLedgerDecimal(budget.WorstFeeRate, false, true)
	if e1 != nil || e2 != nil || e3 != nil || budget.Leverage != request.Leverage || request.Price.Mul(request.Quantity).GreaterThan(limit) {
		return ErrRiskLimit
	}
	cost, ok := domain.QuoteMarginCost(total, request.Leverage, fee)
	if !ok {
		return ErrRiskLimit
	}
	if cost.GreaterThan(available) {
		return errQuoteMargin
	}
	return nil
}

func checkPersistedLiveBudget(ctx context.Context, db *gorm.DB, budget *commonmodelv1.TradingAccountPolicy, row *executionmodelv1.VenueOrderIntent) error {
	maximum, observed, _, err := budgetAmounts(budget)
	if err != nil {
		return err
	}
	reserved, err := admissionReservation(ctx, db, budget, row.GetStrategyInstanceId())
	if err != nil {
		return err
	}
	if observed.Add(reserved).GreaterThan(maximum) {
		return ErrRiskLimit
	}
	if row.SourceEpoch == 0 {
		return nil
	}
	price, e1 := domain.ParseLedgerDecimal(row.Price, false, false)
	quantity, e2 := domain.ParseLedgerDecimal(row.Quantity, false, false)
	if e1 != nil || e2 != nil || !budget.CutoverCompleted {
		return ErrRiskLimit
	}
	return checkLiveBudget(budget, SubmitRequest{
		Price:    price,
		Quantity: quantity,
		Leverage: row.Leverage,
	}, reserved)
}

func liveSubmissionWindow(ctx context.Context, row *executionmodelv1.VenueOrderIntent, remaining time.Duration) (time.Duration, error) {
	if row.SourceEpoch == 0 {
		return remaining, nil
	}
	deadline, bounded := ctx.Deadline()
	if !bounded {
		return 0, domain.ErrLeaseLost
	}
	remaining = min(remaining, time.Until(deadline))
	if remaining < minimumLiveSDKWindow {
		return 0, domain.ErrLeaseLost
	}
	return remaining, nil
}

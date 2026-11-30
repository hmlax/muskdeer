package venue

import (
	"context"
	"sync"

	"google.golang.org/protobuf/proto"

	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
)

// The fund gate protects this policy until the entire attempt, including
// failure protection, returns. It never survives into the next attempt.
type quoteAttemptPolicy struct {
	store   *Store
	account string
	once    sync.Once
	policy  *model.TradingAccountPolicy
	err     error
}

type quoteAttemptPolicyKey struct{}

func withQuoteAttemptPolicy(ctx context.Context, store *Store, account string) context.Context {
	return context.WithValue(ctx, quoteAttemptPolicyKey{}, &quoteAttemptPolicy{
		store:   store,
		account: account,
	})
}

func (s *Store) attemptBudget(ctx context.Context, account string) (*model.TradingAccountPolicy, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	policy, _ := ctx.Value(quoteAttemptPolicyKey{}).(*quoteAttemptPolicy)
	if policy == nil || policy.store != s || policy.account != account || !s.matching {
		return s.readBudget(ctx, account)
	}
	policy.once.Do(func() { policy.policy, policy.err = s.readBudget(ctx, account) })
	if policy.err != nil {
		return nil, policy.err
	}
	return proto.CloneOf(policy.policy), nil
}

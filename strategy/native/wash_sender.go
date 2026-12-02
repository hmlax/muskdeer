package native

import (
	"context"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	execution "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/rpcclient"
	values "github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/deer/trading/washflow"
)

// The source pipeline shares an expiring immutable view. A source worker owns
// each load and the other bounded workers can cancel their wait independently.
type washSender struct {
	cfg   *venueconfig.RuntimeConfig
	mu    sync.Mutex
	rules *execution.WashMarketRules
	load  *washRuleLoad
}

type washRuleLoad struct {
	done  chan struct{}
	rules *execution.WashMarketRules
	err   error
}

func (s *washSender) send(ctx context.Context, client execution.ExecutionClient, input *execution.WashTradeRequest) (*common.SyntheticTapeResult, error) {
	timing, measured := washflow.From(ctx)
	timing.RulesStart = time.Now()
	rules, err := s.currentRules(ctx, client, input.Symbol)
	if err != nil {
		return nil, err
	}
	timing.RulesDone = time.Now()
	target, err := values.WashTargetForMarket(s.cfg.Venue, input, rules.Market)
	if err != nil {
		return nil, err
	}
	outbound := proto.CloneOf(input)
	outbound.Side, outbound.Price, outbound.Quantity = target.Side, target.Price, target.Quantity
	if measured {
		timing.Calling = time.Now()
		ctx = rpcclient.WithCallTiming(washflow.Outgoing(ctx, timing))
	}
	reply, err := client.WashTrade(ctx, outbound)
	if err != nil || reply.GetState() == values.SyntheticSkippedMinimum {
		s.mu.Lock()
		if s.rules == rules {
			s.rules = nil
		}
		s.mu.Unlock()
	}
	return reply, err
}

func (s *washSender) currentRules(ctx context.Context, client execution.ExecutionClient, symbol string) (*execution.WashMarketRules, error) {
	s.mu.Lock()
	if s.rules != nil && s.rules.ValidUntilMs > time.Now().UnixMilli() {
		rules := s.rules
		s.mu.Unlock()
		return rules, nil
	}
	if pending := s.load; pending != nil {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-pending.done:
			if pending.err == nil && pending.rules.GetValidUntilMs() <= time.Now().UnixMilli() {
				return nil, values.ErrInvalid
			}
			return pending.rules, pending.err
		}
	}
	pending := &washRuleLoad{done: make(chan struct{})}
	s.load = pending
	s.mu.Unlock()
	rules, err := client.GetWashMarket(ctx, &execution.WashMarketRequest{
		StrategyInstanceId: s.cfg.InstanceID,
		StrategyRevision:   s.cfg.Revision,
		Symbol:             symbol,
	})
	if err == nil && (rules.GetMarket() == nil || rules.GetValidUntilMs() <= time.Now().UnixMilli()) {
		err = values.ErrInvalid
	}
	if err == nil {
		rules = proto.CloneOf(rules)
	}
	s.mu.Lock()
	pending.rules, pending.err = rules, err
	if err == nil {
		s.rules = rules
	}
	s.load = nil
	close(pending.done)
	s.mu.Unlock()
	return rules, err
}

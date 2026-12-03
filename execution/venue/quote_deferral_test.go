package venue

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// A newer target whose best ask (99.5) is crossed by the old best bids.
func crossedDeferralCycle(full bool) (*Runtime, *quoteCycle) {
	cycle := fullQuoteTouchCycle(20)
	cycle.fullReplacement = full
	cycle.plan = mailboxTestPlan(10)
	cycle.plan.Targets = cycle.targets
	cycle.snapshot.ValidUntilMs = time.Now().Add(native.SnapshotAge).UnixMilli()
	// Old ladder sits at the new target prices: best bid 99.9.
	for index, order := range cycle.snapshot.Orders {
		order.Price = cycle.targets[index].Price
	}
	next := proto.CloneOf(cycle.plan)
	next.Book.Sequence++
	next.Targets = []*common.VenueTarget{
		{Side: string(domain.SideBuy), Price: "99", Quantity: "0.1"},
		{Side: string(domain.SideSell), Price: "99.5", Quantity: "0.1"},
	}
	runtime := &Runtime{mailbox: newQuoteMailbox()}
	runtime.mailbox.offer(next)
	return runtime, cycle
}

// Full-replacement rounds cancel only the own orders that would cross the
// newer target, instead of failing the whole round into protection.
func TestFullReplacementDeferralCancelsCrossingOrdersWithoutFailingRound(t *testing.T) {
	t.Parallel()
	runtime, cycle := crossedDeferralCycle(true)
	deferral, err := runtime.quoteRetirementDeferral(cycle)
	if err != nil || deferral == nil || deferral.next == nil {
		t.Fatalf("deferral=%v err=%v, want a deferral to the newer target", deferral, err)
	}
	// Bids 99.9..99.5 (5 orders) cross the newer best ask 99.5.
	if len(deferral.unsafe) != 5 {
		t.Fatalf("unsafe=%d, want the 5 bids at or above the newer best ask", len(deferral.unsafe))
	}
	for _, order := range deferral.unsafe {
		if order.Side != string(domain.SideBuy) {
			t.Fatalf("sell %s marked unsafe", order.Price)
		}
	}
	cycle.cancelling = map[string]bool{deferral.unsafe[0].OrderId: true}
	again, err := runtime.quoteRetirementDeferral(cycle)
	if err != nil || len(again.unsafe) != 4 {
		t.Fatalf("an order already being cancelled is cancelled again: unsafe=%d err=%v", len(again.unsafe), err)
	}
}

func TestRollingDeferralStillFailsIntoProtectionOnCrossingOrders(t *testing.T) {
	t.Parallel()
	runtime, cycle := crossedDeferralCycle(false)
	if _, err := runtime.quoteRetirementDeferral(cycle); err == nil {
		t.Fatal("rolling round kept a crossing order without protection")
	}
}

func TestDeferralStillRejectsExpiredSnapshot(t *testing.T) {
	t.Parallel()
	runtime, cycle := crossedDeferralCycle(true)
	cycle.snapshot.ValidUntilMs = time.Now().Add(-time.Second).UnixMilli()
	if _, err := runtime.quoteRetirementDeferral(cycle); err == nil {
		t.Fatal("expired snapshot authorised deferred retirement")
	}
}

func TestMergeRetirementsAddsUnsafeOnceAndSkipsDone(t *testing.T) {
	t.Parallel()
	a := &common.VenueOrder{OrderId: "a"}
	b := &common.VenueOrder{OrderId: "b"}
	c := &common.VenueOrder{OrderId: "c"}
	got := mergeRetirements([]*common.VenueOrder{a}, []*common.VenueOrder{a, b, c}, map[string]bool{c.OrderId: true})
	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("merge=%v, want [a b]", got)
	}
}

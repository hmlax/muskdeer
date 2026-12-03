package venue

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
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

// A price move past the whole ladder must not drain a side: crossing orders
// retire, deepest crossing first, down to a small visible floor so the other
// side is unblocked quickly while this side never empties.
func TestDeferredCrossingRetirementKeepsNewerTargetDepth(t *testing.T) {
	t.Parallel()
	cycle := fullQuoteTouchCycle(20)
	cycle.fullReplacement = true
	var unsafe []*common.VenueOrder
	for index := range 36 {
		order := &common.VenueOrder{
			OrderId:          "bid" + strconv.Itoa(index),
			ClientId:         native.InstanceClientPrefix(cycle.profile) + "bid" + strconv.Itoa(index),
			Side:             string(domain.SideBuy),
			Price:            decimal.NewFromInt(200).Add(decimal.NewFromInt(int64(index)).Shift(-1)).String(),
			Quantity:         "0.1",
			ExecutedQuantity: "0",
			Status:           native.StatusOpen,
		}
		unsafe = append(unsafe, order)
	}
	// Every own bid crosses the newer ask; only the old sells stay safe.
	cycle.snapshot.Orders = append(cycle.snapshot.Orders[20:], unsafe...)
	next := make(map[string]*SubmitRequest)
	for level := range 20 {
		price := decimal.NewFromInt(150).Sub(decimal.NewFromInt(int64(level)))
		next["BUY/"+price.String()] = &SubmitRequest{Side: domain.SideBuy, Price: price}
		ask := decimal.NewFromInt(151).Add(decimal.NewFromInt(int64(level)))
		next["SELL/"+ask.String()] = &SubmitRequest{Side: domain.SideSell, Price: ask}
	}
	got := limitCrossingRetirements(cycle, nil, unsafe, nil, next)
	if len(got) != 31 {
		t.Fatalf("retired %d of 36 crossing bids, want 31 so 5 levels stay visible", len(got))
	}
	for _, order := range got {
		if decimal.RequireFromString(order.Price).LessThan(decimal.RequireFromString("200.5")) {
			t.Fatalf("retired %s before deeper crossing bids", order.Price)
		}
	}
	// Orders already selected or attempted count against the same floor.
	done := map[string]bool{"bid35": true, "bid34": true}
	if got := limitCrossingRetirements(cycle, nil, unsafe, done, next); len(got) != 29 {
		t.Fatalf("retired %d with 2 already cancelling, want 29", len(got))
	}
	// A newer target with fewer levels than the floor keeps only its depth.
	shallow := map[string]*SubmitRequest{"BUY/150": {Side: domain.SideBuy, Price: decimal.NewFromInt(150)}, "BUY/149": {Side: domain.SideBuy, Price: decimal.NewFromInt(149)}}
	if got := limitCrossingRetirements(cycle, nil, unsafe, nil, shallow); len(got) != 34 {
		t.Fatalf("retired %d with a 2-level newer target, want 34", len(got))
	}
	// A side the newer target removes may drain completely.
	for key := range next {
		if strings.HasPrefix(key, "BUY/") {
			delete(next, key)
		}
	}
	if got := limitCrossingRetirements(cycle, nil, unsafe, nil, next); len(got) != 36 {
		t.Fatalf("retired %d crossing bids for a removed side, want all 36", len(got))
	}
}

// Full replacement has room for a whole new ladder, so the room step leaves
// old orders in place until that larger capacity is actually reached.
func TestFullReplacementRoomWaitsForFullCapacity(t *testing.T) {
	t.Parallel()
	for _, count := range []int{21, 40} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			t.Parallel()
			cycle := fullQuoteTouchCycle(20)
			cycle.fullReplacement = true
			buys := cycle.snapshot.Orders[:20]
			for _, order := range buys {
				order.Price = "101"
			}
			for index := 20; index < count; index++ {
				extra := proto.CloneOf(buys[0])
				extra.OrderId = "extra" + strconv.Itoa(index)
				cycle.snapshot.Orders = append(cycle.snapshot.Orders, extra)
			}
			orders, err := quoteRoomRetirements(cycle, fullReplacementWanted(cycle))
			want := 0
			if count == 40 {
				want = 39
			}
			if err != nil || len(orders) != want {
				t.Fatalf("room with %d unsafe buys retired %d err=%v, want %d", count, len(orders), err, want)
			}
		})
	}
}

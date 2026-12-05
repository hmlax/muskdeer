package venue

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	sdk "gitlab.com/himalaya/lukla-go"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

func waveRuntime(limit int) *Runtime {
	return &Runtime{
		cfg:         &venueconfig.RuntimeConfig{OperationTimeout: time.Second},
		quoteBudget: newQuoteSendBudget(limit),
	}
}

func budgetState(b *quoteSendBudget) (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.active, len(b.waiting)
}

// On dw most waves went out with one order: a wave took one permit and could
// borrow more only while nobody queued. A wave now reserves its whole width
// in FIFO order, so it keeps all of it even when other funds are waiting.
func TestQueuedWaveReservesItsWholeWidth(t *testing.T) {
	runtime := waveRuntime(16)
	held, err := runtime.quoteBudget.acquireN(t.Context(), 12)
	if err != nil {
		t.Fatal(err)
	}
	type grant struct {
		width   int
		release func()
		err     error
	}
	wave := make(chan grant, 1)
	go func() {
		_, width, release, err := runtime.reserveQuoteWave(t.Context(), maximumQuoteWave, quoteOperationPlace, time.Now().Add(time.Second))
		wave <- grant{width, release, err}
	}()
	waitQuoteOwners(t, runtime.quoteBudget, 1)
	// A later single-order owner queues behind the wave instead of taking
	// the four free permits ahead of it.
	single := make(chan grant, 1)
	go func() {
		_, width, release, err := runtime.reserveQuoteWave(t.Context(), 1, quoteOperationPlace, time.Now().Add(time.Second))
		single <- grant{width, release, err}
	}()
	waitQuoteOwners(t, runtime.quoteBudget, 2)
	if active, _ := budgetState(runtime.quoteBudget); active != 12 {
		t.Fatalf("queued owners took %d permits before their turn", active-12)
	}
	held.release()
	first := <-wave
	if first.err != nil || first.width != maximumQuoteWave {
		t.Fatalf("queued wave got width %d err %v, want the whole wave of %d", first.width, first.err, maximumQuoteWave)
	}
	second := <-single
	if second.err != nil || second.width != 1 {
		t.Fatalf("next owner width %d err %v", second.width, second.err)
	}
	if active, waiting := budgetState(runtime.quoteBudget); active != 9 || waiting != 0 {
		t.Fatalf("active=%d waiting=%d, want 9 granted and nobody waiting", active, waiting)
	}
	first.release()
	second.release()
	if active, _ := budgetState(runtime.quoteBudget); active != 0 {
		t.Fatalf("wave leaked %d permits", active)
	}
}

func TestWaveWidthNeverExceedsTheProcessBound(t *testing.T) {
	runtime := waveRuntime(3)
	_, width, release, err := runtime.reserveQuoteWave(t.Context(), maximumQuoteWave, quoteOperationPlace, time.Now().Add(time.Second))
	if err != nil || width != 3 {
		t.Fatalf("width %d err %v, want the whole bound of 3", width, err)
	}
	release()
	release() // Idempotent cleanup.
	if active, _ := budgetState(runtime.quoteBudget); active != 0 {
		t.Fatalf("leaked %d permits", active)
	}
}

func TestExpiredQueuedWaveReturnsNothingAndUnblocksPeers(t *testing.T) {
	runtime := waveRuntime(8)
	held, err := runtime.quoteBudget.acquireN(t.Context(), 6)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	wave := make(chan error, 1)
	go func() {
		_, _, release, err := runtime.reserveQuoteWave(ctx, maximumQuoteWave, quoteOperationPlace, time.Now().Add(time.Second))
		if release != nil {
			release()
		}
		wave <- err
	}()
	waitQuoteOwners(t, runtime.quoteBudget, 1)
	peer := make(chan error, 1)
	go func() {
		_, width, release, err := runtime.reserveQuoteWave(t.Context(), 2, quoteOperationPlace, time.Now().Add(time.Second))
		if err == nil && width != 2 {
			err = errors.New("peer did not get its width")
		}
		if release != nil {
			release()
		}
		peer <- err
	}()
	waitQuoteOwners(t, runtime.quoteBudget, 2)
	cancel()
	if err := <-wave; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wave: %v", err)
	}
	// The head left; the two free permits now go to the waiting peer.
	select {
	case err := <-peer:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("a cancelled head kept blocking a peer that fits")
	}
	held.release()
	if active, waiting := budgetState(runtime.quoteBudget); active != 0 || waiting != 0 {
		t.Fatalf("active=%d waiting=%d after cleanup", active, waiting)
	}
}

func batchRequests(spec string) []gateway.QuoteRequest {
	var requests []gateway.QuoteRequest
	for _, c := range spec {
		request := gateway.QuoteRequest{Scope: Scope{UserID: 1, FundID: 1, Symbol: "BTCUSDT"}, Side: domain.SideBuy, Leverage: 10}
		switch c {
		case 'S':
			request.Side = domain.SideSell
		case 'L':
			request.Leverage = 5
		}
		requests = append(requests, request)
	}
	return requests
}

func TestQuoteBatchPrefixCountsOneSlotPerBatchCall(t *testing.T) {
	for _, tc := range []struct {
		spec              string
		orders, calls     int
		wantWidth, wantRP int
	}{
		{"BBBBSSSS", 8, 128, 8, 2},
		{"BBSSB", 8, 2, 5, 2},
		{"BBSSB", 8, 1, 2, 1},
		{"BLBS", 8, 128, 4, 3}, // A different leverage is its own call.
		{"BBBBBBBBBB", 8, 128, 8, 1},
	} {
		width, calls := quoteBatchPrefix(batchRequests(tc.spec), tc.orders, tc.calls)
		if width != tc.wantWidth || calls != tc.wantRP {
			t.Fatalf("%s orders=%d calls=%d: width %d calls %d, want %d/%d", tc.spec, tc.orders, tc.calls, width, calls, tc.wantWidth, tc.wantRP)
		}
	}
}

// A full two-sided wave is two BatchPlace calls and needs two slots, not
// eight: it starts while only two are free.
func TestBatchWaveReservesOneSlotPerCall(t *testing.T) {
	runtime := waveRuntime(16)
	held, err := runtime.quoteBudget.acquireN(t.Context(), 14)
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, width, release, err := runtime.reserveQuoteBatchWave(ctx, batchRequests("BBBBSSSS"), quoteOperationPlace, time.Now().Add(time.Second))
	if err != nil || width != 8 {
		t.Fatalf("width %d err %v, want the whole wave of 8 on two free slots", width, err)
	}
	if active, _ := budgetState(runtime.quoteBudget); active != 16 {
		t.Fatalf("active=%d, want 14 held + 2 calls", active)
	}
	release()
	if active, _ := budgetState(runtime.quoteBudget); active != 14 {
		t.Fatalf("wave leaked: active=%d", active)
	}
}

// A batching wave carries a whole two-sided ladder on one slot per side, up to
// the upstream per-call limit; the rest waits for the next wave.
func TestBatchWaveCarriesWholeLadderUpToCallLimit(t *testing.T) {
	if maximumQuoteBatchWave != sdk.MaxBatchPlaceOrders {
		t.Fatalf("batch wave %d does not match the BatchPlace limit %d", maximumQuoteBatchWave, sdk.MaxBatchPlaceOrders)
	}
	for _, tc := range []struct {
		buys, sells, want int
	}{
		{20, 20, 40},
		{40, 40, maximumQuoteBatchWave},
		{maximumQuoteBatchWave + 1, 0, maximumQuoteBatchWave},
	} {
		runtime := waveRuntime(maximumConcurrentQuoteSends)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		spec := strings.Repeat("B", tc.buys) + strings.Repeat("S", tc.sells)
		_, width, release, err := runtime.reserveQuoteBatchWave(ctx, batchRequests(spec), quoteOperationPlace, time.Now().Add(time.Second))
		cancel()
		if err != nil || width != tc.want {
			t.Fatalf("%d/%d: width %d err %v, want %d", tc.buys, tc.sells, width, err, tc.want)
		}
		calls := 1
		if tc.sells > 0 {
			calls = 2
		}
		if active, _ := budgetState(runtime.quoteBudget); active != calls {
			t.Fatalf("%d/%d: active=%d, want one slot per call (%d)", tc.buys, tc.sells, active, calls)
		}
		release()
	}
}

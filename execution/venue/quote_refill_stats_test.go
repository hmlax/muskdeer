package venue

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/hmlax/muskdeer/deer/logging"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
)

func TestQuoteRefillStatsReportOncePerIntervalAndReset(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	logger, err := logging.New(t.Context(), nil, logging.Identity{Service: "execution", Instance: "refill-stats-test"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	})
	runtime := &Runtime{logger: logger}
	runtime.noteQuoteRefill(false, refillComplete, nil)
	runtime.noteQuoteRefill(true, refillNewestFill, nil)
	runtime.noteQuoteRefill(true, refillNewestFill, errors.New("send failed"))
	if err := runtime.reportQuoteRefill(t.Context(), "BTCUSDT"); err != nil || out.Len() != 0 {
		t.Fatalf("reported before the interval: err=%v out=%q", err, out.String())
	}
	runtime.refillStats.since = time.Now().Add(-quoteRefillStatsInterval)
	if err := runtime.reportQuoteRefill(t.Context(), "BTCUSDT"); err != nil {
		t.Fatal(err)
	}
	var record struct {
		Msg     string         `json:"msg"`
		Symbol  string         `json:"symbol"`
		All     map[string]int `json:"all"`
		Clamped map[string]int `json:"first_fill_clamped"`
	}
	if err := json.Unmarshal(out.Bytes(), &record); err != nil {
		t.Fatalf("%v: %q", err, out.String())
	}
	if record.Msg != quoteRefillStatsMessage || record.Symbol != "BTCUSDT" ||
		record.All[refillComplete] != 1 || record.All[refillNewestFill] != 1 || record.All[refillError] != 1 ||
		record.Clamped[refillNewestFill] != 1 || record.Clamped[refillError] != 1 || record.Clamped[refillComplete] != 0 {
		t.Fatalf("record = %+v", record)
	}
	if runtime.refillStats != nil {
		t.Fatal("counts were not reset after the report")
	}
}

func TestNewestRefillResultNamesTheClampBlocker(t *testing.T) {
	t.Parallel()
	cycle := &quoteCycle{profile: &common.VenueProfilePolicy{PriceTick: "0.1"}}
	earlier := quoteTargetKeys([]*common.VenueTarget{{Side: string(domain.SideBuy), Price: "98.20"}})
	if got := cycle.newestRefillResult(0, earlier); got != refillNewestNone {
		t.Fatalf("nothing placed = %s", got)
	}
	if got := cycle.newestRefillResult(3, earlier); got != refillNewestFill {
		t.Fatalf("ladder placed = %s", got)
	}
	cycle.touchClamps = map[domain.Side]decimal.Decimal{domain.SideSell: decimal.RequireFromString("98.3")}
	if got := cycle.newestRefillResult(1, earlier); got != refillNewestClampThisRound {
		t.Fatalf("clamp above this round's bid = %s", got)
	}
	cycle.touchClamps = map[domain.Side]decimal.Decimal{domain.SideSell: decimal.RequireFromString("98.5")}
	if got := cycle.newestRefillResult(1, earlier); got != refillNewestClampOlder {
		t.Fatalf("clamp above an older bid = %s", got)
	}
}

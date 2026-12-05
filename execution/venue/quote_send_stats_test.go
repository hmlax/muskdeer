package venue

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/hmlax/muskdeer/deer/logging"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

func TestQuoteSendStatsSplitWaitsAndReportOncePerInterval(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	logger, err := logging.New(t.Context(), nil, logging.Identity{Service: "execution", Instance: "send-stats-test"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	})
	runtime := &Runtime{logger: logger}
	started := time.Now()
	observed := func(stream, server, left time.Duration, phase string) gateway.WashCallObservation {
		return gateway.WashCallObservation{
			StartedAt:             started,
			CompletedAt:           started.Add(stream + server),
			TransportEntered:      true,
			BodyAttempted:         true,
			BodyStartedAtUnixNano: started.Add(stream).UnixNano(),
			BodyDeadlineSet:       true,
			BodyDeadlineRemaining: left,
			Phase:                 phase,
		}
	}
	runtime.noteQuotePoolWait(quoteOperationCancel, 30*time.Millisecond)
	runtime.noteQuoteCall(quoteOperationCancel, 1, nil, observed(2*time.Millisecond, 40*time.Millisecond, 900*time.Millisecond, "complete"), true)
	unknown := errors.Join(domain.ErrOutcomeUnknown, errors.New("deadline"))
	runtime.noteQuoteCall(quoteOperationCancel, 1, unknown, observed(500*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond, "receive_response"), true)
	runtime.noteQuoteCall(quoteOperationCancel, 1, errors.Join(gateway.ErrNotDispatched, errors.New("closed")), gateway.WashCallObservation{}, false)
	runtime.noteQuotePoolWait(quoteOperationPlace, time.Millisecond)
	runtime.noteQuoteCall(quoteOperationPlace, 20, quoteBatchOutcome([]error{nil, gateway.ErrQuoteRejected, unknown}),
		observed(time.Millisecond, 380*time.Millisecond, 1200*time.Millisecond, "receive_trailers"), true)
	if err := runtime.reportQuoteSends(t.Context(), "BTCUSDT"); err != nil || out.Len() != 0 {
		t.Fatalf("reported before the interval: err=%v out=%q", err, out.String())
	}
	runtime.sendStats.since = time.Now().Add(-quoteRefillStatsInterval)
	if err := runtime.reportQuoteSends(t.Context(), "BTCUSDT"); err != nil {
		t.Fatal(err)
	}
	type quantiles map[string]int64
	type operation struct {
		Calls    int            `json:"calls"`
		Orders   int            `json:"orders"`
		Outcomes map[string]int `json:"outcomes"`
		Pool     quantiles      `json:"pool_wait_us"`
		Stream   quantiles      `json:"stream_us"`
		Server   quantiles      `json:"server_us"`
		Left     quantiles      `json:"left_at_body_us"`
	}
	var record struct {
		Msg    string    `json:"msg"`
		Symbol string    `json:"symbol"`
		Cancel operation `json:"cancel"`
		Place  operation `json:"place"`
	}
	if err := json.Unmarshal(out.Bytes(), &record); err != nil {
		t.Fatalf("%v: %q", err, out.String())
	}
	cancel, place := record.Cancel, record.Place
	if record.Msg != quoteSendStatsMessage || record.Symbol != "BTCUSDT" || cancel.Calls != 3 || cancel.Orders != 3 ||
		cancel.Outcomes["ok"] != 1 || cancel.Outcomes["unknown@receive_response"] != 1 || cancel.Outcomes["not_sent"] != 1 {
		t.Fatalf("cancel record = %+v", record)
	}
	// Only the two observed cancels that sent a body have stream/server times.
	if cancel.Pool["n"] != 1 || cancel.Pool["max"] != 30000 || cancel.Stream["n"] != 2 || cancel.Stream["max"] != 500000 ||
		cancel.Server["p50"] != 40000 || cancel.Left["min"] != 100000 {
		t.Fatalf("cancel timings = %+v", cancel)
	}
	if place.Calls != 1 || place.Orders != 20 || place.Outcomes["unknown@receive_trailers"] != 1 || place.Server["max"] != 380000 || place.Left["min"] != 1200000 {
		t.Fatalf("place record = %+v", place)
	}
	if runtime.sendStats.operations != nil {
		t.Fatal("statistics were not reset after the report")
	}
}

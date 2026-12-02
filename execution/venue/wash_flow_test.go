package venue

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/washflow"
	"google.golang.org/grpc/metadata"
)

func TestWashFlowAccountsForEveryPreSDKIntervalAndIgnoresBadDiagnostics(t *testing.T) {
	base := time.UnixMilli(1700000000000)
	at := func(ms int64) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	ctx := washflow.Outgoing(t.Context(), washflow.Timing{
		Received:   at(2),
		Dequeued:   at(1300),
		Prepared:   at(1301),
		RulesStart: at(1302),
		RulesDone:  at(1322),
		Calling:    at(1323),
	})
	md, _ := metadata.FromOutgoingContext(ctx)
	parts := []string{}
	for _, ms := range []int64{1324, 1329, 1331} {
		parts = append(parts, strconv.FormatInt(at(ms).UnixNano(), 10))
	}
	md.Set("x-muskdeer-rpc-timing", strings.Join(parts, ","))
	ctx = metadata.NewIncomingContext(ctx, md)
	input := &pb.WashTradeRequest{Source: &pb.WashTradeRequest_Trade{Trade: &common.VenueTrade{ReceivedAtMs: base.UnixMilli()}}}
	local := washRuntimeTiming{
		entered:   at(1332),
		control:   at(1333),
		rules:     at(1375),
		validated: at(1376),
	}
	attrs := washFlowAttrs(ctx, input, local, at(1378))
	var total, sum, queue int64
	for _, attr := range attrs {
		if attr.Key == "flow_source_to_sdk_us" {
			total = attr.Value.Int64()
		} else if attr.Value.Kind() == slog.KindInt64 && strings.HasPrefix(attr.Key, "flow_") {
			sum += attr.Value.Int64()
			if attr.Key == "flow_strategy_queue_us" {
				queue = attr.Value.Int64()
			}
		}
	}
	if total != 1378000 || sum != total || queue != 1298000 {
		t.Fatalf("interval attribution omitted or double-counted time: total=%d sum=%d queue=%d", total, sum, queue)
	}
	local.entered = at(1)
	attrs = washFlowAttrs(ctx, input, local, at(1378))
	if len(attrs) != 1 || attrs[0].Value.Bool() {
		t.Fatal("clock-order violation was reported as measured")
	}
}

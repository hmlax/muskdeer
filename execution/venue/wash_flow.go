package venue

import (
	"context"
	"log/slog"
	"time"

	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/rpcclient"
	"github.com/hmlax/muskdeer/deer/trading/washflow"
)

type washRuntimeTiming struct {
	entered   time.Time
	control   time.Time
	rules     time.Time
	validated time.Time
}

func washFlowAttrs(ctx context.Context, input *pb.WashTradeRequest, local washRuntimeTiming, sdkStarted time.Time) []slog.Attr {
	strategy, hasStrategy := washflow.Incoming(ctx)
	rpc, hasRPC := rpcclient.IncomingCallTiming(ctx)
	if !hasStrategy || !hasRPC || sdkStarted.IsZero() || input.GetTrade().GetReceivedAtMs() <= 0 {
		return []slog.Attr{slog.Bool("wash_flow_observed", false)}
	}
	at := []time.Time{
		time.UnixMilli(input.GetTrade().GetReceivedAtMs()),
		strategy.Received, strategy.Dequeued, strategy.Prepared,
		strategy.RulesStart, strategy.RulesDone, strategy.Calling,
		rpc.Started, rpc.Admitted, rpc.Ready,
		local.entered, local.control, local.rules, local.validated, sdkStarted,
	}
	names := []string{
		"flow_delivery_us", "flow_strategy_queue_us", "flow_strategy_prepare_us",
		"flow_strategy_client_us", "flow_strategy_rules_us", "flow_strategy_calculate_us",
		"flow_rpc_encode_us", "flow_rpc_admission_us", "flow_rpc_setup_us",
		"flow_rpc_delivery_server_us", "flow_execution_control_us", "flow_execution_rules_us",
		"flow_execution_validation_us", "flow_adapter_prepare_us",
	}
	// Cross-process boundaries already use wall timestamps. Strip monotonic
	// readings consistently so the interval sum has only integer rounding loss.
	for i := range at {
		at[i] = at[i].Round(0)
	}
	for i := 1; i < len(at); i++ {
		if at[i].Before(at[i-1]) {
			return []slog.Attr{slog.Bool("wash_flow_observed", false)}
		}
	}
	attrs := []slog.Attr{
		slog.Bool("wash_flow_observed", true),
		slog.Int("wash_flow_version", 1),
		slog.Int64("flow_source_to_sdk_us", at[len(at)-1].Sub(at[0]).Microseconds()),
	}
	for i, name := range names {
		attrs = append(attrs, slog.Int64(name, at[i+1].Sub(at[i]).Microseconds()))
	}
	return attrs
}

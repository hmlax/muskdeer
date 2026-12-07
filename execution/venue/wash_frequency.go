package venue

import (
	"time"

	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/deer/trading/venueconfig"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (r *Runtime) admitWashFrequency(cfg *venueconfig.RuntimeConfig, input *pb.WashTradeRequest, now time.Time) error {
	if native.WashFollowsSource(cfg.Venue) {
		id, err := native.TradeSequence(input.GetTrade())
		if err != nil {
			return status.Error(codes.InvalidArgument, native.MessageInvalid)
		}
		if !r.washSource.admit(id) {
			return status.Error(codes.AlreadyExists, native.MessageInvalid)
		}
		return nil
	}
	previous := r.washNext.Load()
	if now.UnixMilli() < previous || !r.washNext.CompareAndSwap(previous, now.Add(cfg.Venue.SyntheticTape.Interval.AsDuration()).UnixMilli()) {
		return status.Error(codes.ResourceExhausted, native.MessageInvalid)
	}
	return nil
}

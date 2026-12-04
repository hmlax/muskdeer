package orderclient

import (
	"testing"

	pb "gitlab.com/himalaya/lukla-go/pb"
	"google.golang.org/protobuf/proto"
)

func TestCloseFeePresenceSurvivesWire(t *testing.T) {
	t.Parallel()
	zero := int64(0)
	input := ClosePositionInput{
		MakerFeeRatePpm: &zero,
		RequestID:       "stable-request",
	}
	wire, err := proto.Marshal(input.Proto())
	if err != nil {
		t.Fatal(err)
	}
	var got pb.ClosePositionRequest
	if err := proto.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	if got.MakerFeeRatePpm == nil || *got.MakerFeeRatePpm != 0 || got.TakerFeeRatePpm != nil {
		t.Errorf("ClosePositionInput.Proto(zero maker, absent taker) = %v, want present maker 0 and absent taker", &got)
	}
	if got.RequestId != input.RequestID {
		t.Errorf("ClosePositionInput.Proto(request id) = %q, want %q", got.RequestId, input.RequestID)
	}
}

func TestExactMarginInputPreservesDecimal(t *testing.T) {
	t.Parallel()
	rate := "0.030000000000000000"
	got := (OpenPositionInput{
		MarginRate: &rate,
		RequestID:  "exact-margin",
	}).Proto()
	if got.MarginRate == nil || *got.MarginRate != rate || got.Leverage != 0 {
		t.Errorf("OpenPositionInput.Proto(exact margin) = %v, want exact rate and omitted leverage", got)
	}
}

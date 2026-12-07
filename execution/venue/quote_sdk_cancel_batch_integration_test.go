//go:build integration

package venue

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	pb "github.com/hmlax/muskdeer/deer/pb/execution/venue/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

type stateBatchCancelClient struct {
	*directQuoteClient
	batches int
	singles int
}

func (c *stateBatchCancelClient) CancelQuote(context.Context, gateway.CancelRequest) error {
	c.singles++
	return errors.New("single cancellation forbidden for maker")
}

func (c *stateBatchCancelClient) CancelQuoteBatch(ctx context.Context, requests []gateway.CancelRequest) []error {
	c.batches++
	results := make([]error, len(requests))
	for i, request := range requests {
		results[i] = c.directQuoteClient.CancelQuote(ctx, request)
	}
	return results
}

func TestMakerSDKBatchCancellationUsesNoOrderStorageAndKeepsUnselectedOrders(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	setup := newCurrentStateTest(ctx, t)
	runtime := setup.runtime
	runtime.cfg.Template = domain.StrategyTemplateMarketMaker
	runtime.store.matching = true
	runtime.quoteBudget = newQuoteSendBudget(1)
	client := &stateBatchCancelClient{directQuoteClient: &directQuoteClient{currentStateClient: setup.client}}
	runtime.client.Store(&gatewaySession{Client: client})
	forbidden := denyMakerOrderStorage(t, setup.db)
	var orders []*common.VenueOrder
	for i := range 40 {
		orders = append(orders, &common.VenueOrder{
			OrderId:  strconv.Itoa(2000 + i),
			ClientId: native.InstanceClientPrefix(setup.profile) + strconv.Itoa(i),
			Status:   native.StatusOpen,
		})
	}
	unselected := &common.VenueOrder{
		OrderId: "9000",
		Status:  native.StatusOpen,
	}
	client.snapshot.Orders = append(append([]*common.VenueOrder(nil), orders...), unselected)
	result := &pb.QuoteResult{}
	if err := runtime.cancelOrders(ctx, domain.LeaseToken{}, setup.profile, orders, result); err != nil {
		t.Fatal(err)
	}
	if client.batches != 1 || client.singles != 0 || result.Cancelled != 40 || unselected.Status != native.StatusOpen || forbidden.Load() != 0 {
		t.Fatalf("batch cancellation changed selection/storage: batch=%d single=%d cancelled=%d storage=%d", client.batches, client.singles, result.Cancelled, forbidden.Load())
	}
	for _, order := range orders {
		if order.Status != native.StatusCanceled {
			t.Fatal("confirmed cancellation did not reach the fake venue")
		}
	}
}

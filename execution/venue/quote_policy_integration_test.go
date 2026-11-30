//go:build integration

package venue

import (
	"context"
	"testing"
	"time"

	model "github.com/hmlax/muskdeer/deer/pb/common/model/v1"
	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/instanceconfig"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

func TestMakerGatedAttemptReadsPolicyOnceAcrossProfileBudgetAndProtection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	setup := makerAdmissionSetup(ctx, t)
	runtime := setup.runtime
	reads := countTableReads(t, runtime.db, "count_complete_policy_attempt")
	work := withQuoteAttemptPolicy(ctx, runtime.store, setup.budget.AccountId)
	profile, lease, err := runtime.quoteAccount(work, setup.profile)
	if err != nil {
		t.Fatal(err)
	}
	budget, err := runtime.store.Budget(work, setup.budget.AccountId)
	if err != nil {
		t.Fatal(err)
	}
	book, plan := retentionAdmissionPlan(setup)
	runtime.rememberQuotePlan(profile, plan, book)
	if err := runtime.protectObserved(work, profile, quoteObservation{
		lease:    lease,
		book:     book,
		snapshot: setup.snapshot,
	}); err != nil {
		t.Fatal(err)
	}
	if reads["trading_account_policies"].Load() != 1 {
		t.Fatalf("profile, budget and protection read policy %d times, want one gated read", reads["trading_account_policies"].Load())
	}
	// Returned protobufs are private copies, not mutable access to the cached authority.
	budget.MaximumNotional = "1"
	again, err := runtime.store.Budget(work, setup.budget.AccountId)
	if err != nil || again.MaximumNotional == "1" {
		t.Fatalf("caller changed the attempt's policy: %v %v", again, err)
	}
}

func TestMakerPolicyDoesNotSurviveTheGatedAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	setup := makerAdmissionSetup(ctx, t)
	first := withQuoteAttemptPolicy(ctx, setup.store, setup.budget.AccountId)
	before, err := setup.store.Budget(first, setup.budget.AccountId)
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.db.WithContext(ctx).Model(&model.TradingAccountPolicy{}).Where("id = ?", setup.budget.Id).
		Updates(map[string]any{"maximum_notional": "50", "maximum_order_notional": "5", "enabled": false}).Error; err != nil {
		t.Fatal(err)
	}
	next := withQuoteAttemptPolicy(ctx, setup.store, setup.budget.AccountId)
	policy, err := setup.store.Budget(next, setup.budget.AccountId)
	if err != nil || policy.Enabled || policy.MaximumNotional == before.MaximumNotional || policy.MaximumOrderNotional == before.MaximumOrderNotional {
		t.Fatalf("the next attempt did not observe disable/reduced limits: %v %v", policy, err)
	}
	if _, _, err := setup.runtime.quoteAccount(next, setup.profile); err != nil {
		t.Fatal(err)
	}
}

func TestMakerActualWriterReusesPolicyThroughStoppedInstanceCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	setup := makerAdmissionSetup(ctx, t)
	runtime := setup.runtime
	setup.profile.StrategyInstanceId = setup.instance.Id
	runtime.gates = map[string]chan struct{}{setup.budget.AccountId: make(chan struct{}, 1)}
	setup.client.snapshot.Orders = []*common.VenueOrder{{
		OrderId:          "9001",
		ClientId:         native.InstanceClientPrefix(setup.profile) + "stopped-attempt",
		Side:             string(domain.SideBuy),
		Price:            "99",
		Quantity:         "0.1",
		ExecutedQuantity: "0",
		Status:           native.StatusOpen,
	}}
	runtime.client.Store(&gatewaySession{Client: &directQuoteClient{currentStateClient: setup.client}})
	if _, err := instanceconfig.ManageConfigured(ctx, setup.db, instanceconfig.ManagementWrite{
		Operation:              instanceconfig.ManagementStop,
		Subject:                "gated-policy-test",
		RequestID:              "gated-policy-test-stop",
		ID:                     setup.instance.Id,
		ExpectedRevision:       setup.instance.Revision,
		ExpectedControlVersion: setup.instance.RequestedConfigVersion,
	}); err != nil {
		t.Fatal(err)
	}
	reads := countTableReads(t, runtime.db, "count_actual_policy_attempt")
	if err := runtime.applyMakerIntent(ctx, setup.profile, nil); err != nil {
		t.Fatal(err)
	}
	if reads["trading_account_policies"].Load() != 1 || setup.client.cancellations.Load() != 1 {
		t.Fatalf("actual writer read policy %d times, cancelled=%d; want one read and one controlled cancellation", reads["trading_account_policies"].Load(), setup.client.cancellations.Load())
	}
}

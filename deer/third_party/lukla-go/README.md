# orderclient (Go SDK)

Go gRPC client for **order-service** (`order-service/proto`).

## Install

```bash
go get gitlab.com/himalaya/lukla-go@latest
```

Or use a local replace in your `go.mod`:

```go
replace gitlab.com/himalaya/lukla-go => ../Himalaya/sdk/go/lukla-go
```

## Regenerate stubs

After changing `.proto` files under `order-service/proto`:

```bash
make -C sdk/go/lukla-go generate
```

## Quick start

```go
package main

import (
	"context"
	"log"
    "os"

	"gitlab.com/himalaya/lukla-go"
	"gitlab.com/himalaya/lukla-go/pb"
)

func main() {
	ctx := context.Background()
	c, err := orderclient.New(ctx, "127.0.0.1:8080", orderclient.WithAuthToken(os.Getenv("SERVICE_AUTH_TOKEN")))
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Ping(ctx); err != nil {
		log.Fatal(err)
	}

	resp, err := c.OpenPositionWith(ctx, orderclient.OpenPositionInput{
		UserID:       1001,
		Symbol:       "BTCUSDT",
		Side:         pb.Side_SIDE_BUY,
		OrderKind:    pb.OrderKind_ORDER_KIND_LIMIT,
		Price:        "95000.00",
		Quantity:     "0.01",
		Leverage:     10,
		PositionType: pb.PositionType_POSITION_TYPE_ISOLATED,
		ClientID:     "my-gateway-req-42",
	})
	if err != nil {
		if code := orderclient.ErrorCodeFrom(err); code != 0 {
			log.Fatalf("business error E%d: %v", code, err)
		}
		log.Fatal(err)
	}
	log.Printf("order_id=%d status=%s client_id=%s", resp.OrderId, resp.Status, resp.ClientId)
}
```

## Same-direction batch orders

`BatchPlace` / `BatchPlaceWith` send **one RPC** with 1–64 orders sharing
`user_id`, `fund_id`, `symbol`, `side`, `reduce_only`, leverage/margin rate,
position type and optional position ID. Each order supplies its own price,
quantity, kind, time in force, `client_id` and optional `request_id`.

Only `ORDER_KIND_LIMIT` and `ORDER_KIND_POST_ONLY` are accepted. PostOnly is a
maker-only limit order. A market or unknown kind anywhere rejects the entire
batch with InvalidArgument before any order is submitted. The SDK checks this
before sending an RPC; the server independently enforces the same restriction.

DW/Zoe deployment `batch-cancel-20261207` supports the leverage-based batch API
and explicit same-symbol `BatchCancel` (the earlier `batch-place-limit-20261205`
deployment supports only BatchPlace).
Leave `margin_rate` and every order `request_id` unset on that deployment; it
returns Unimplemented for either option before submitting any item. Its
`client_id` is correlation-only, and `QueryOrderOutcome` is not deployed there.
After an uncertain transport outcome, reconcile the original client IDs with
`GetFundSnapshotForFund` and order history before taking any action; do not
blindly replay a batch. Durable replay described below requires a deployment
with the receipt/recovery feature enabled.

```go
reply, err := client.BatchPlaceWith(ctx, orderclient.BatchPlaceInput{
    UserID:       1001,
    FundID:       9001,
    Symbol:       "BTCUSDT",
    Side:         pb.Side_SIDE_BUY,
    Leverage:     10,
    PositionType: pb.PositionType_POSITION_TYPE_ISOLATED,
    Orders: []orderclient.BatchPlaceOrderInput{
        {
            OrderKind: pb.OrderKind_ORDER_KIND_POST_ONLY,
            Price:     "95000.00",
            Quantity:  "0.001",
            ClientID:  "quote-123-level-1",
        },
        {
            OrderKind: pb.OrderKind_ORDER_KIND_POST_ONLY,
            Price:     "94999.00",
            Quantity:  "0.002",
            ClientID:  "quote-123-level-2",
        },
    },
})
if err != nil {
    return err // the RPC failed; admitted items may still finish
}
for _, item := range reply.Results {
    if failure := item.GetError(); failure != nil {
        log.Printf("item=%d client=%s grpc=%d business=%d message=%s",
            item.Index, item.ClientId, failure.GrpcCode, failure.ErrorCode, failure.Message)
        continue
    }
    order := item.GetResponse()
    log.Printf("item=%d order=%d status=%s", item.Index, order.OrderId, order.Status)
}
```

The additive RPC is `/orderservice.Order/BatchPlace`; upgrade the server before
using the new SDK method. Old servers return Unimplemented, with no fallback to
multiple Place calls. The generated request is also exposed as `BatchPlaceRequest`.

- `fund_id=0` selects the user's default fund. Ownership and structural validation
  happen before the first order; invalid batch size, side, margin settings,
  malformed identities or duplicate nonempty request IDs reject the whole RPC.
- `reduce_only=false` uses the existing OpenPosition rules, including hedge modes
  and the existing netting behavior in one-way mode. `reduce_only=true` requires
  the common `position_id`, closes only in the selected side, and uses the position's
  actual leverage/margin settings. Quantities cannot reuse funds or pending-close size
  already reserved by preceding orders.
- Items execute **sequentially in input order** under one bounded financial owner.
  Each index has one typed response or error; price, quantity, risk and matching
  failures do not roll back earlier orders and do not prevent later valid orders.
  A response retains the existing PlaceOrderResponse semantics, including a possible
  `REJECTED` status. A nil RPC error therefore does not mean every item was accepted.
- `client_id` remains correlation-only; repeating it creates independent orders.
  On deployments with receipt/recovery support, optional `request_id` uses the
  existing durable idempotency path, requires durable storage, and must be unique
  among nonempty keys in one batch. Keep every original
  request ID stable and replay through **BatchPlace**, not Place/OpenPosition: the
  batch operation has a distinct fingerprint. Do not generate new IDs on retries.
- The admitted owner survives caller cancellation, including not-yet-started items.
  On deployments with receipt/recovery support, after a transport timeout or
  ambiguous item error, use `QueryOrderOutcome` with the original fund/symbol/request
  identity before deciding on a retry. RPC errors
  and per-item errors are separate. Buffered gRPC replay is disabled for this call.

This first version reduces RPC and executor-admission overhead. It retains each
order's existing persistence and matching steps; it does **not** combine the batch
into one WAL commit or promise a particular latency improvement. `BatchPlace` API
request metrics count batches, while `himalaya_orders_submitted_total` counts orders.
Amounts and prices remain exact decimal strings. `MaxBatchPlaceOrders` exposes the
64-order limit; the server is authoritative and never silently truncates a batch.

## Same-symbol batch cancellations

`BatchCancel` / `BatchCancelWith` send **one RPC** containing 1–64 explicit
order IDs sharing `user_id`, `fund_id` and `symbol`. There is no eight-order
chunking. `fund_id=0` selects the user's default fund. IDs must be distinct and
nonzero; empty lists are rejected and never mean cancel all orders.
`MaxBatchCancelOrders` exposes the limit. Larger lists must be explicitly split
by the caller; the SDK never silently truncates or splits a request.

```go
reply, err := client.BatchCancelWith(ctx, orderclient.BatchCancelInput{
    UserID:   1001,
    FundID:   9001,
    Symbol:   "BTCUSDT",
    OrderIDs: []uint64{firstOrderID, secondOrderID, thirdOrderID},
})
if err != nil {
    // No complete receipt: inspect the original IDs in a fund snapshot and
    // order history before choosing any follow-up action. Do not blindly replay.
    return err
}
for _, item := range reply.GetResults() {
    switch result := item.GetResult().(type) {
    case *pb.BatchCancelResult_Response:
        // Success confirms terminal reconciliation and reservation release.
        // Success=false includes "no active orders"; it is not a cancel receipt.
        log.Printf("id=%d success=%t code=%d unknown=%t",
            item.GetOrderId(), result.Response.GetSuccess(),
            result.Response.GetErrorCode(), item.GetOutcomeUnknown())
    case *pb.BatchCancelResult_Error:
        log.Printf("id=%d grpc=%d code=%d unknown=%t message=%s",
            item.GetOrderId(), result.Error.GetGrpcCode(),
            result.Error.GetErrorCode(), item.GetOutcomeUnknown(), result.Error.GetMessage())
    }
}
```

The response contains exactly one typed result per ID, in input order with its
zero-based `index` and `order_id`. Items may finish in a different order. The
batch is not atomic: a missing, foreign-fund, foreign-user or wrong-symbol order
produces its own failure without blocking other valid items. Invalid common
scope, symbol, size, zero IDs or duplicates reject the request before admission.

An admitted batch remains owned by the service after caller cancellation.
`outcome_unknown=true` conservatively signals that matching or financial
confirmation may have taken effect without a confirmed result; reservations
are retained until terminal evidence is verified. `false` describes this item's
attempt, and does not certify the result of an earlier attempt with a lost
response. Inspect both the typed response/error and this flag. An RPC error has
no complete per-item receipt and may hide completed cancellations. The SDK
disables buffered gRPC replay for this call, preserves authentication and the
caller deadline, and does not retry or fall back to individual cancellations.

DW/Zoe now runs `orderbook/order-service:batch-cancel-20261207` with this RPC.
Other environments must upgrade order-service with
`/orderservice.Order/BatchCancel` before using this API. Older deployments return
`Unimplemented`; adding the SDK alone does not upgrade a server.
Matching stream ordering, backpressure, per-order terminal evidence
and reservation accounting remain in force. This removes client wave barriers
and reduces RPC overhead; the latency and unknown-outcome rate still need a
comparison under the caller's workload. This is not an upstream native
batch-cancel API.

For a repeatable comparison on an **existing idle test fund**, build the optional
tool with `make bench BENCH_VERSION=2026.12.07`. It reads `CLIENT_AUTH_TOKEN` and
records its compiled name, version, build and runtime hostname. Run `-mode probe`
first; `-mode baseline` measures only eight-order waves, and `-mode compare`
alternates both methods for 16/32/64 orders with one excluded warmup pair and
10 measured pairs per size. Both methods use the same per-RPC deadline. The
tool saves request identities before submission, never deposits or changes
account settings, refuses a fund with existing orders/positions/reservations,
and cancels only orders matching its exact client IDs. Empty book readiness is
waited for within a bounded deadline before submitting orders. The timed interval
ends at the last cancellation receipt; cleanup calls and subsequent verification
are measured separately. Every completed sample verifies zero executed quantity,
terminal cancellation history, released reservations and the original balance.

## Live fund snapshot

Use `GetFundSnapshotForFund(ctx, userID, fundID)` to replace separate
`GetAccountForFund`, `ListOrdersForFund`, and `ListPositionsForFund` refreshes:

```go
snapshot, err := client.GetFundSnapshotForFund(ctx, userID, fundID)
if err != nil {
    return err
}
account := snapshot.GetAccount()   // balance, frozen, available, margin and mode
orders := snapshot.GetOrders()    // active orders across all markets
positions := snapshot.GetPositions() // nonzero positions with live risk display
```

The server RPC is `/orderservice.Order/GetFundSnapshot` with explicit
`user_id` and `fund_id`; `fund_id=0` selects the default fund. It uses one financial
executor admission and captures all three parts in one durable fund snapshot.
Orders include only OPEN and PARTIALLY_FILLED states and are sorted by order ID;
positions use the same positive-size filter and display fields as live ListPositions.
Amounts remain exact decimal strings in the default quote coin, as in GetAccount.
Unknown/empty funds keep the existing ownership and zero-balance query semantics.

The existing caller deadline, authentication and gzip support apply. Errors such as
ResourceExhausted are returned without automatic retries or a partial snapshot.
Upgrade order-service with this additive RPC before switching callers; older servers
return Unimplemented. `GetTradingSnapshot` remains the separate persisted recovery API.

## Multi-node order-service

- The server assigns `order_id` (uint64 snowflake); inputs no longer accept a client order ID.
- `client_id` is an optional correlation value of at most 64 bytes. It is echoed in responses and does not deduplicate requests.
- Every submission creates a new server-assigned `order_id`, including repeated calls with the same `client_id`. After an uncertain RPC result, inspect the original order before choosing to submit another order.
- Matching admission evidence is persisted on the actual order, so restart recovery does not require a permanent `os_order_requests` journal.

Each order-service replica needs a unique `ORDER_SERVICE_WORKER_ID` (0–1023) when generating snowflake ids.

## Streaming RPCs

Use `c.Raw()` for `PlaceStream`, `OpenPositionStream`, `PingStream`, margin streams, etc.

## TLS

```go
import "google.golang.org/grpc/credentials"

creds, _ := credentials.NewClientTLSFromFile("ca.pem", "")
c, err := orderclient.New(ctx, "order-service:8080",
	orderclient.WithDialOptions(grpc.WithTransportCredentials(creds)),
)
```

## Protocol and authentication migration

Regenerate and upgrade all callers together. The current canonical proto field numbers are unchanged;
older generated SDKs used incompatible field numbers and BUY/SELL values. Updated clients send
`x-orderbook-protocol: 2`; authenticated servers reject clients without this version header.
`WithAuthToken` authenticates unary and streaming calls, including `Raw()`.
Use a separate client with `ADMIN_AUTH_TOKEN` for Deposit and TransferIn (including streams).
`fund_id=0` selects the user's default fund; custom funds must first be created by an administrator
credit and ownership cannot be changed by a query or another user.

Run `make sdk-test proto-check` from the repository root to verify generation and wire contracts.

Funding calls require a stable external request ID, e.g.
`admin.TransferIn(ctx, userID, "USDT", "100", "bank-transfer-20261016-001")`.
Reuse the ID on retries; changing the amount or other credit details with the same ID is rejected.

## Funds and transfer retries

Use the `ForFund` variants of GetAccount, Deposit, TransferIn, TransferOut,
ListPositions, ListOrders, ListDeals and ListBills to select a fund explicitly.
Existing convenience methods select the default fund.

All deposits, incoming transfers and withdrawals require an externally stored stable request ID.

`GetAccount.available` is opening margin: wallet balance minus allocated margin, frozen orders and liquidation cash reservations, plus cross-margin unrealized PnL. Isolated unrealized PnL is excluded. Withdrawable cash is `max(0, min(balance, available))`; the server validates this limit. Funding may make `balance` and isolated `extra_margin` negative. Parse monetary strings with exact decimal arithmetic.
Persist it before sending and reuse it on timeout or reconnect. An ID from a successfully committed operation reused with a different
fund, coin, amount or operation is rejected. Requests rejected before commit do not reserve an ID. The SDK never generates an ID during retry.

```go
response, err := client.TransferOutForFund(ctx, userID, fundID, "USDT", "200", "withdrawal-123")
// Default fund: client.TransferOut(ctx, userID, "USDT", "200", "withdrawal-123")
```

Calls to TransferOut without a request ID still compile and return InvalidArgument.


## Recovery and exact margin contracts

See [the recovery contract](../../../docs/order-recovery-contract-20261202.zh-CN.md). `client_id` remains non-unique; use a stable `RequestID` for explicit idempotency and retain the original request after timeout. `QueryOrderOutcome` joins admission and order evidence; UNKNOWN never authorizes a new order.

`ClosePositionInput` accepts independently optional `MakerFeeRatePpm` and `TakerFeeRatePpm`: nil uses the market rate, a pointer to zero means no fee. `OpenPositionInput.MarginRate` / `PlaceInput.MarginRate` preserve exact decimal strings; set Leverage=0 for rate-only requests. Read the typed MarginRatio from responses.

`GetTradingSnapshot` returns one persistent fund snapshot. Subscribe and buffer `OS_EVENTS_V1` before taking it, then apply events above its fund sequence. Persist the stream epoch, scope, filter and sequence; `ValidateTradingCursor` detects expired or replaced streams. Do not interpret sequence gaps in filtered subjects as missing fund events.

`PublishConditionNotification` publishes durable trigger facts, with channels and content owned by the consuming business system. `ListConditionNotifications` also exposes permanent message evidence and broker confirmations beyond NATS retention.

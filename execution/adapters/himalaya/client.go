package himalaya

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	orderclient "gitlab.com/himalaya/lukla-go"
	pb "gitlab.com/himalaya/lukla-go/pb"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/execution/venue/gateway"
)

// Client owns one upstream SDK connection. A nil guard disables journalled
// Submit/Cancel; explicit maker operations use SubmitQuote/CancelQuote.
type Client struct {
	washMarkets     sync.Map
	washMarketLoads singleflight.Group
	markets         sync.Map // symbol -> *marketRead
	marketNow       func() time.Time
	sdk             *orderclient.Client
	guard           SubmissionGuard
	// timeout bounds every call (nanoseconds). Execution moves it with the
	// instances' current operation timeouts; the SDK's own bound is the
	// maximum so it never cuts a call shorter than this one.
	timeout atomic.Int64
}

// NewClient configures the supplied SDK and disables configured write retries.
// Call this from the execution worker lifecycle, not a Wire provider.
func NewClient(ctx context.Context, cfg Config, guard SubmissionGuard) (*Client, error) {
	if ctx == nil || strings.TrimSpace(cfg.Target) == "" || cfg.Token == "" || cfg.Timeout <= 0 || cfg.Timeout > maximumOperationTimeout {
		return nil, ErrInvalidConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	options := append([]grpc.DialOption{}, cfg.DialOptions...)
	options = append(options, grpc.WithDisableRetry(), grpc.WithDisableServiceConfig(), grpc.WithNoProxy(),
		grpc.WithChainUnaryInterceptor(invokeSDKOnce))
	sdk, err := orderclient.New(ctx, cfg.Target,
		orderclient.WithAuthToken(cfg.Token),
		orderclient.WithTimeout(maximumOperationTimeout),
		orderclient.WithDialOptions(options...),
	)
	if err != nil {
		return nil, err
	}
	client := &Client{
		sdk:       sdk,
		guard:     guard,
		marketNow: time.Now,
	}
	client.timeout.Store(int64(cfg.Timeout))
	return client, nil
}

// SetOperationTimeout changes the bound of later calls; calls already
// running keep theirs. Values outside the configured range are ignored.
func (c *Client) SetOperationTimeout(timeout time.Duration) {
	if c != nil && timeout > 0 && timeout <= maximumOperationTimeout {
		c.timeout.Store(int64(timeout))
	}
}

func (c *Client) operationTimeout() time.Duration { return time.Duration(c.timeout.Load()) }

// Close releases the SDK connection without changing exchange orders/positions.
func (c *Client) Close(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidConfig
	}
	if c == nil || c.sdk == nil {
		return nil
	}
	return c.sdk.Close()
}

// Submit invokes the existing SDK Place once. An ambiguous result retains the
// original client identity and must be queried, never blindly resubmitted.
func (c *Client) Submit(ctx context.Context, request SubmitRequest) (*gateway.SubmitResult, error) {
	if c == nil || c.sdk == nil || ctx == nil {
		return nil, ErrInvalidSubmit
	}
	if c.guard == nil {
		return nil, domain.ErrLeaseLost
	}
	input, err := sdkInput(request)
	if err != nil {
		return nil, err
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(input)
	if err != nil {
		return nil, err
	}
	op, cancel := context.WithTimeout(ctx, c.operationTimeout())
	defer cancel()
	admission := Admission{
		IntentID: request.IntentID,
		OwnerID:  request.OwnerID,
		Epoch:    request.Epoch,
		UserID:   request.UserID,
		FundID:   request.FundID,
		ClientID: request.ClientID,
		Digest:   sha256.Sum256(encoded),
	}
	var dispatched atomic.Bool
	var response *pb.PlaceOrderResponse
	err = c.guard.WithSubmission(op, admission, func(send context.Context) error {
		if send == nil {
			return errors.Join(errSDKNotDispatched, ErrInvalidSubmit)
		}
		if err := op.Err(); err != nil {
			return errors.Join(errSDKNotDispatched, err)
		}
		if err := send.Err(); err != nil {
			return errors.Join(errSDKNotDispatched, err)
		}
		deadline, bounded := send.Deadline()
		operationDeadline, _ := op.Deadline()
		if !bounded || deadline.After(operationDeadline) {
			return errors.Join(errSDKNotDispatched, ErrInvalidSubmit)
		}
		if !dispatched.CompareAndSwap(false, true) {
			return errRepeatedDispatch
		}
		var callErr error
		trace := &sdkDispatchTrace{}
		response, callErr = c.sdk.Place(context.WithValue(send, sdkDispatchContextKey{}, trace), input)
		if callErr != nil && trace.entered.Load() && !trace.body.Load() {
			return errors.Join(errSDKNotDispatched, callErr)
		}
		return callErr
	})
	if err != nil {
		if errors.Is(err, errSDKNotDispatched) {
			return nil, err
		}
		if dispatched.Load() {
			return submitResult(response), &outcomeFailure{cause: err}
		}
		return nil, err
	}
	if !dispatched.Load() || response.GetOrderId() == 0 || response.GetClientId() != request.ClientID {
		return submitResult(response), &outcomeFailure{cause: ErrInvalidSubmit}
	}
	return submitResult(response), nil
}

type outcomeFailure struct{ cause error }

func (*outcomeFailure) Error() string { return domain.MessageOutcomeUnknown }

func (e *outcomeFailure) Unwrap() error { return errors.Join(domain.ErrOutcomeUnknown, e.cause) }

func sdkInput(request SubmitRequest) (*pb.PlaceRequest, error) {
	identityValid := request.OwnerID == "" && request.Epoch == 0 || validIdentity(request.OwnerID) && request.Epoch > 0
	if request.IntentID <= 0 || !identityValid {
		return nil, ErrInvalidSubmit
	}
	return sdkOrderInput(request, pb.OrderKind_ORDER_KIND_POST_ONLY)
}

func sdkOrderInput(request SubmitRequest, kind pb.OrderKind) (*pb.PlaceRequest, error) {
	if request.UserID <= 0 || request.FundID <= 0 ||
		!validSymbol(request.Symbol) || !validIdentity(request.ClientID) || request.Leverage == 0 || request.Leverage > 150 {
		return nil, ErrInvalidSubmit
	}
	rule := domain.DecimalRule{
		IntegerDigits: 20,
		Scale:         18,
	}
	if _, err := domain.ParseDecimal(request.Price.String(), rule); err != nil {
		return nil, errors.Join(ErrInvalidSubmit, err)
	}
	if _, err := domain.ParseDecimal(request.Quantity.String(), rule); err != nil {
		return nil, errors.Join(ErrInvalidSubmit, err)
	}
	var side pb.Side
	switch request.Side {
	case domain.SideBuy:
		side = pb.Side_SIDE_BUY
	case domain.SideSell:
		side = pb.Side_SIDE_SELL
	default:
		return nil, ErrInvalidSubmit
	}
	return &pb.PlaceRequest{
		UserId:       request.UserID,
		FundId:       request.FundID,
		Symbol:       request.Symbol,
		Side:         side,
		OrderKind:    kind,
		Price:        request.Price.String(),
		Quantity:     request.Quantity.String(),
		TimeInForce:  pb.TimeInForce_TIME_IN_FORCE_GTC,
		Leverage:     int32(request.Leverage),
		PositionType: pb.PositionType_POSITION_TYPE_CROSS,
		ClientId:     request.ClientID,
	}, nil
}

func validSymbol(value string) bool {
	if len(value) == 0 || len(value) > 32 {
		return false
	}
	for _, char := range value {
		upper := char >= 'A' && char <= 'Z'
		digit := char >= '0' && char <= '9'
		if !upper && !digit {
			return false
		}
	}
	return true
}

func validIdentity(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, char := range value {
		letter := char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z'
		digit := char >= '0' && char <= '9'
		if !letter && !digit && !strings.ContainsRune("._-:", char) {
			return false
		}
	}
	return true
}

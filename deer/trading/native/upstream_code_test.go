package native

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type wrappedOutcome struct{ cause error }

func (wrappedOutcome) Error() string   { return "outcome unknown" }
func (e wrappedOutcome) Unwrap() error { return errors.Join(errors.New("sentinel"), e.cause) }

func TestUpstreamCodesListsEveryStatusInTreeOrder(t *testing.T) {
	t.Parallel()
	source := fmt.Errorf("source: %w", status.Error(codes.Unavailable, "stale"))
	protection := wrappedOutcome{cause: status.Error(codes.DeadlineExceeded, "late")}
	for name, test := range map[string]struct {
		err  error
		want string
	}{
		"nil":             {nil, ""},
		"local":           {errors.New("invalid"), UpstreamCodeNone},
		"single":          {source, "Unavailable"},
		"joined":          {errors.Join(source, protection), "Unavailable,DeadlineExceeded"},
		"duplicate":       {errors.Join(source, source), "Unavailable"},
		"context":         {fmt.Errorf("wait: %w", context.DeadlineExceeded), "context.DeadlineExceeded"},
		"canceled":        {errors.Join(errors.New("x"), context.Canceled), "context.Canceled"},
		"status_not_body": {status.Error(codes.NotFound, "secret detail"), "NotFound"},
	} {
		if got := UpstreamCodes(test.err); got != test.want {
			t.Errorf("%s: UpstreamCodes = %q, want %q", name, got, test.want)
		}
	}
}

package native

import (
	"context"
	"strings"

	"google.golang.org/grpc/status"
)

// UpstreamCodeNone marks an error tree without any gRPC status or context end.
const UpstreamCodeNone = "none"

// UpstreamCodes lists, in error-tree order and without duplicates, the gRPC
// code of every status in err (for example one from a source read and one from
// a later protective cancel) plus bare context ends. It is a bounded diagnostic
// for logs only: it never includes status messages, never decides an outcome,
// and returns "" for nil and UpstreamCodeNone when nothing is found.
func UpstreamCodes(err error) string {
	if err == nil {
		return ""
	}
	var codes []string
	add := func(code string) {
		for _, seen := range codes {
			if seen == code {
				return
			}
		}
		codes = append(codes, code)
	}
	var walk func(error)
	walk = func(err error) {
		switch typed := err.(type) {
		case nil:
			return
		case interface{ GRPCStatus() *status.Status }:
			add(typed.GRPCStatus().Code().String())
			return
		}
		switch err {
		case context.DeadlineExceeded:
			add("context.DeadlineExceeded")
			return
		case context.Canceled:
			add("context.Canceled")
			return
		}
		switch typed := err.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range typed.Unwrap() {
				walk(child)
			}
		case interface{ Unwrap() error }:
			walk(typed.Unwrap())
		}
	}
	walk(err)
	if len(codes) == 0 {
		return UpstreamCodeNone
	}
	return strings.Join(codes, ",")
}

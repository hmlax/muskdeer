package usdm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/websocket"

	"github.com/hmlax/muskdeer/deer/trading/native"
)

const (
	sourceStageWSDial        = "ws_dial"
	sourceStageWSRead        = "ws_read"
	sourceStageWSDecode      = "ws_decode"
	sourceStageREST          = "rest"
	sourceStageRESTAdmission = "rest_admission"
	sourceStageRESTHTTP      = "rest_http"
	sourceStageRESTDecode    = "rest_decode"
	sourceFailed             = "market.source.failed"
	sourceRecovered          = "market.source.recovered"
	sourceFallback           = "market.source.fallback"
	sourceSocketReady        = "market.source.ws_ready"
	sourceReasonInvalid      = "INVALID_SOURCE"
	sourceReasonStale        = "STALE_EVENT"
	sourceReasonFuture       = "FUTURE_EVENT"
	sourceReasonTimeout      = "TIMEOUT"
	sourceReasonCanceled     = "CANCELED"
	sourceReasonDNS          = "DNS"
	sourceReasonTLS          = "TLS"
	sourceReasonNetwork      = "NETWORK"
	sourceReasonSocket       = "WS_CLOSED"
	sourceReasonHTTP         = "HTTP_STATUS"
	sourceReasonRateLimit    = "RATE_LIMITED"
	messageSourceFailure     = "market source operation failed"
)

type sourceFailure struct {
	stage      string
	cause      error
	status     int
	queued     time.Duration
	retryUntil time.Time
}

func (e *sourceFailure) Error() string { return messageSourceFailure }
func (e *sourceFailure) Unwrap() error { return e.cause }

func sourceError(stage string, err error, status int) error {
	return &sourceFailure{
		stage:  stage,
		cause:  err,
		status: status,
	}
}

type sourceEvent struct {
	kind    string
	stage   string
	err     error
	attempt int
	queued  time.Duration
}

func responseStatus(response *http.Response) int {
	if response != nil {
		return response.StatusCode
	}
	return 0
}

// A handshake throttle is read-only retry guidance. It never extends any
// already observed book and must not create a reconnect storm during a ban.
func socketFailure(err error, response *http.Response) error {
	failure := &sourceFailure{
		stage:  sourceStageWSDial,
		cause:  err,
		status: responseStatus(response),
	}
	if response == nil {
		return failure
	}
	delay := time.Duration(0)
	if failure.status == http.StatusTooManyRequests || failure.status == http.StatusTeapot {
		delay = time.Minute
	}
	if seconds, err := strconv.ParseInt(response.Header.Get("Retry-After"), 10, 64); err == nil && seconds > 0 && seconds <= 86400 {
		delay = time.Duration(seconds) * time.Second
	}
	if delay > 0 {
		failure.retryUntil = time.Now().Add(delay)
	}
	return failure
}

func (f *Feed) notify(ctx context.Context, event sourceEvent) error {
	if f.onEvent == nil || ctx.Err() != nil {
		return nil
	}
	return f.onEvent(ctx, event)
}

func sourceReason(err error) string {
	var dns *net.DNSError
	var socket *websocket.CloseError
	var network net.Error
	var limited *snapshotRateLimit
	var verification *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var failure *sourceFailure
	var frameTime *depthFrameTimeFailure
	switch {
	case errors.As(err, &frameTime):
		if frameTime.age < 0 {
			return sourceReasonFuture
		}
		return sourceReasonStale
	case errors.Is(err, context.Canceled):
		return sourceReasonCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return sourceReasonTimeout
	case errors.As(err, &limited):
		return sourceReasonRateLimit
	case errors.As(err, &dns):
		return sourceReasonDNS
	case errors.As(err, &verification), errors.As(err, &authority):
		return sourceReasonTLS
	case errors.As(err, &socket):
		return sourceReasonSocket
	case errors.As(err, &network):
		if network.Timeout() {
			return sourceReasonTimeout
		}
		return sourceReasonNetwork
	case errors.As(err, &failure) && failure.status != 0:
		return sourceReasonHTTP
	default:
		return sourceReasonInvalid
	}
}

func (r *Runtime) sourceReporter(symbol string) func(context.Context, sourceEvent) error {
	return func(ctx context.Context, event sourceEvent) error {
		stage, status, code, queued := event.stage, 0, 0, event.queued
		var retry time.Time
		var failure *sourceFailure
		if errors.As(event.err, &failure) {
			stage, status = failure.stage, failure.status
			retry = failure.retryUntil
			if failure.queued > queued {
				queued = failure.queued
			}
		}
		var limited *snapshotRateLimit
		if errors.As(event.err, &limited) {
			retry = limited.until
		}
		var closed *websocket.CloseError
		if errors.As(event.err, &closed) {
			code = closed.Code
		}
		var eventAge int64
		var frameTime *depthFrameTimeFailure
		if errors.As(event.err, &frameTime) {
			eventAge = frameTime.age
		}
		level := slog.LevelInfo
		reason := ""
		if event.err != nil {
			level, reason = slog.LevelWarn, sourceReason(event.err)
		}
		return r.logger.LogAttrs(ctx, level, event.kind, slog.String("source", native.Source), slog.String("symbol", symbol),
			slog.String("stage", stage), slog.String("reason", reason), slog.Int("http_status", status),
			slog.Int("ws_code", code), slog.Int64("event_age_ms", eventAge), slog.Int("attempt", event.attempt), slog.Int64("queue_ms", queued.Milliseconds()),
			slog.Int64("retry_after_ms", max(0, time.Until(retry).Milliseconds())))
	}
}

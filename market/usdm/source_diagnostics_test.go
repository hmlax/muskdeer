package usdm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hmlax/muskdeer/deer/logging"
)

func TestSourceDiagnosticsKeepStagesAndCodesWithoutRemoteText(t *testing.T) {
	var output bytes.Buffer
	logger, err := logging.New(t.Context(), nil, logging.Identity{
		Service:  "market",
		Instance: "test-node",
	}, &output)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := logger.Close(); err != nil {
			t.Error(err)
		}
	}()
	runtime := &Runtime{logger: logger}
	for _, tc := range []struct {
		err    error
		reason string
		status int
		ws     int
	}{
		{
			err:    sourceError(sourceStageRESTHTTP, errors.New("secret remote response"), http.StatusServiceUnavailable),
			reason: sourceReasonHTTP,
			status: http.StatusServiceUnavailable,
		},
		{
			err:    sourceError(sourceStageWSRead, &websocket.CloseError{Code: websocket.CloseInternalServerErr, Text: "secret close reason"}, 0),
			reason: sourceReasonSocket,
			ws:     websocket.CloseInternalServerErr,
		},
		{
			err:    sourceError(sourceStageWSDial, &net.DNSError{Err: "secret DNS text", Name: "secret hostname"}, 0),
			reason: sourceReasonDNS,
		},
		{
			err:    sourceError(sourceStageRESTHTTP, context.DeadlineExceeded, 0),
			reason: sourceReasonTimeout,
		},
	} {
		output.Reset()
		if err := runtime.sourceReporter("BTCUSDT")(t.Context(), sourceEvent{
			kind:   sourceFailed,
			stage:  sourceStageREST,
			err:    tc.err,
			queued: 123 * time.Millisecond,
		}); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Reason string `json:"reason"`
			Stage  string `json:"stage"`
			HTTP   int    `json:"http_status"`
			WS     int    `json:"ws_code"`
			Queue  int64  `json:"queue_ms"`
		}
		if err := json.Unmarshal(output.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		var expected *sourceFailure
		if !errors.As(tc.err, &expected) {
			t.Fatal("typed source failure missing")
		}
		if got.Stage != expected.stage || got.Reason != tc.reason || got.HTTP != tc.status || got.WS != tc.ws || got.Queue != 123 || strings.Contains(output.String(), "secret") || strings.Contains(tc.err.Error(), "secret") {
			t.Fatalf("diagnostic exposed text or lost safe fields: %s", output.String())
		}
	}
}

func TestWebsocketHandshakeThrottlingHonorsRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, code := range []int{http.StatusTooManyRequests, http.StatusTeapot, http.StatusServiceUnavailable} {
			response := &http.Response{
				StatusCode: code,
				Header:     http.Header{"Retry-After": []string{"120"}},
			}
			var failure *sourceFailure
			if err := socketFailure(errors.New("secret handshake text"), response); !errors.As(err, &failure) || time.Until(failure.retryUntil) != 2*time.Minute {
				t.Fatalf("handshake retry guidance ignored: %v", err)
			}
		}
	})
}

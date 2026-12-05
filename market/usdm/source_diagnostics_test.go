package usdm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hmlax/muskdeer/deer/logging"
	"github.com/hmlax/muskdeer/deer/trading/native"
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

func TestSourceDiagnosticsDistinguishExpiredAndFutureFrames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		event  int64
		reason string
		age    int64
	}{
		{
			name:   "stale",
			event:  1400,
			reason: "STALE_EVENT",
			age:    1600,
		},
		{
			name:   "future",
			event:  3600,
			reason: "FUTURE_EVENT",
			age:    -600,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			data := []byte(fmt.Sprintf(`{"e":"depthUpdate","E":%d,"s":"BTCUSDT","U":10,"u":12,"b":[["100","2"]],"a":[["101","3"]]}`, tc.event))
			book, err := Decode(data, "BTCUSDT", time.UnixMilli(3000))
			if book != nil || !errors.Is(err, native.ErrInvalid) {
				t.Fatalf("invalid source time accepted: %v", err)
			}
			runtime := &Runtime{logger: logger}
			if err := runtime.sourceReporter("BTCUSDT")(t.Context(), sourceEvent{
				kind: sourceFailed,
				err:  sourceError(sourceStageWSDecode, err, 0),
			}); err != nil {
				t.Fatal(err)
			}
			var got struct {
				Reason string `json:"reason"`
				Age    int64  `json:"event_age_ms"`
			}
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Reason != tc.reason || got.Age != tc.age {
				t.Fatalf("source timing rejection lost reason/age: %s", output.String())
			}
		})
	}
}

package usdm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

func TestDepthRESTSurvivesRepeatedWebsocketFailure(t *testing.T) {
	var sockets, snapshots atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/snapshot" {
			sockets.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		snapshots.Add(1)
		_, _ = fmt.Fprintf(w, `{"lastUpdateId":10,"E":%d,"T":%d,"bids":[["99","1"]],"asks":[["101","1"]]}`, time.Now().Add(-time.Hour).UnixMilli(), time.Now().Add(-time.Hour).UnixMilli())
	}))
	defer server.Close()
	feed, err := NewFeed("BTCUSDT")
	if err != nil {
		t.Fatal(err)
	}
	feed.url = "wss" + strings.TrimPrefix(server.URL, "https")
	feed.dialer.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	feed.http = server.Client()
	feed.snapshotURL = server.URL + "/snapshot"
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	observations := 0
	err = feed.Run(ctx, func(_ context.Context, book *common.VenueBook) error {
		observations++
		if book.SnapshotStartedAtMs == 0 || book.ValidUntilMs > book.SnapshotStartedAtMs+native.BookAge.Milliseconds() || book.ValidUntilMs <= time.Now().UnixMilli() {
			t.Error("fallback manufactured freshness")
		}
		if observations == 3 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || observations != 3 || sockets.Load() < 2 || snapshots.Load() != 3 {
		t.Fatalf("REST died with socket: observations=%d ws=%d rest=%d error=%v", observations, sockets.Load(), snapshots.Load(), err)
	}
}

func TestSnapshotQueueWaitDoesNotSpendHTTPObservationLifetime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"lastUpdateId":10,"E":%d,"T":%d,"bids":[["99","1"]],"asks":[["101","1"]]}`, time.Now().UnixMilli(), time.Now().UnixMilli())
	}))
	defer server.Close()
	feed, err := NewFeed("BTCUSDT")
	if err != nil {
		t.Fatal(err)
	}
	feed.snapshotURL = server.URL
	queued := time.Now()
	feed.snapshotAdmission.next = queued.Add(800 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	book, err := feed.snapshot(ctx)
	if err != nil || book.SnapshotStartedAtMs < queued.Add(750*time.Millisecond).UnixMilli() || book.ValidUntilMs > book.SnapshotStartedAtMs+native.BookAge.Milliseconds() {
		t.Fatalf("queued request lost its fair turn or borrowed stale time: book=%v error=%v", book, err)
	}
}

func TestFreshWebsocketCancelsQueuedRESTWithoutBlockingPublication(t *testing.T) {
	var httpCalls atomic.Int64
	sockets := make(chan *websocket.Conn, 1)
	closed := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/snapshot" {
			httpCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer close(closed)
		defer func() { _ = conn.Close() }()
		sockets <- conn
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	feed, err := NewFeed("BTCUSDT")
	if err != nil {
		t.Fatal(err)
	}
	feed.url = "wss" + strings.TrimPrefix(server.URL, "https")
	feed.dialer.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	feed.http = server.Client()
	feed.snapshotURL = server.URL + "/snapshot"
	feed.snapshotAdmission.backoff(time.Now().Add(time.Hour))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	published := make(chan struct{}, 1)
	done := make(chan error, 1)
	var owners sync.WaitGroup
	defer func() { cancel(); owners.Wait() }()
	owners.Go(func() {
		done <- feed.Run(ctx, func(context.Context, *common.VenueBook) error { published <- struct{}{}; return nil })
	})
	var conn *websocket.Conn
	select {
	case conn = <-sockets:
	case <-ctx.Done():
		t.Fatal("WS was not established")
	}
	for {
		feed.snapshotAdmission.mu.Lock()
		queued := len(feed.snapshotAdmission.waiting)
		feed.snapshotAdmission.mu.Unlock()
		if queued > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("REST did not enter shared queue")
		case <-time.After(time.Millisecond):
		}
	}
	frame := fmt.Sprintf(`{"e":"depthUpdate","E":%d,"s":"BTCUSDT","U":10,"u":10,"b":[["99","1"]],"a":[["101","1"]]}`, time.Now().UnixMilli())
	if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-published:
	case <-time.After(300 * time.Millisecond):
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		t.Fatal("REST queue blocked a fresh WS publication")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-closed
	if len(feed.snapshotAdmission.waiting) != 0 || httpCalls.Load() != 0 {
		t.Fatalf("resumed WS retained queue/HTTP work: waiters=%d HTTP=%d", len(feed.snapshotAdmission.waiting), httpCalls.Load())
	}
}

func TestSourceDiagnosticFailureStopsAndJoinsFeedOwners(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer server.Close()
	feed, err := NewFeed("BTCUSDT")
	if err != nil {
		t.Fatal(err)
	}
	feed.url = "wss" + strings.TrimPrefix(server.URL, "https")
	feed.dialer.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	failure := errors.New("local diagnostic writer failed")
	feed.onEvent = func(context.Context, sourceEvent) error { return failure }
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err = feed.Run(ctx, func(context.Context, *common.VenueBook) error { return nil })
	if !errors.Is(err, failure) || ctx.Err() != nil {
		t.Fatalf("fatal diagnostic failure was retried or abandoned: %v", err)
	}
}

func TestSlowSuccessfulFallbackRefreshesBeforePriorObservationExpires(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/snapshot" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(450 * time.Millisecond):
		}
		_, _ = fmt.Fprintf(w, `{"lastUpdateId":10,"E":%d,"T":%d,"bids":[["99","1"]],"asks":[["101","1"]]}`, time.Now().UnixMilli(), time.Now().UnixMilli())
	}))
	defer server.Close()
	feed, err := NewFeed("BTCUSDT")
	if err != nil {
		t.Fatal(err)
	}
	feed.url = "wss" + strings.TrimPrefix(server.URL, "https")
	feed.dialer.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	feed.http = server.Client()
	feed.snapshotURL = server.URL + "/snapshot"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var validUntil int64
	count := 0
	err = feed.Run(ctx, func(_ context.Context, book *common.VenueBook) error {
		if validUntil > 0 && time.Now().UnixMilli() > validUntil {
			t.Error("successful HTTP fallback manufactured an avoidable freshness gap")
		}
		validUntil = book.ValidUntilMs
		count++
		if count == 3 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || count != 3 {
		t.Fatalf("fresh fallback stopped: count=%d error=%v", count, err)
	}
}

func TestDepthRESTEscapesUnicodeSymbolWithoutChangingBinding(t *testing.T) {
	symbol := "币安人生USDT"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, value := range r.RequestURI {
			if value > 127 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		if r.URL.Query().Get("symbol") != symbol || r.URL.Query().Get("limit") != "20" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, `{"lastUpdateId":10,"E":%d,"T":%d,"bids":[["99","1"]],"asks":[["101","1"]]}`, time.Now().UnixMilli(), time.Now().UnixMilli())
	}))
	defer server.Close()
	feed, err := NewFeed(symbol)
	if err != nil {
		t.Fatal(err)
	}
	feed.snapshotURL = strings.Replace(feed.snapshotURL, "https://fapi.binance.com", server.URL, 1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	book, err := feed.snapshot(ctx)
	if err != nil || book.Symbol != symbol {
		t.Fatalf("REST query encoding rejected or changed the configured symbol: book=%v error=%v", book, err)
	}
}

package usdm

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	commonv1 "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

const endpoint = "wss://fstream.binance.com/public/ws/"

// Binance sends control pings every three minutes, independently of trades.
const sourceReadWindow = 4 * time.Minute

// Feed owns independent depth transports; its coordinator owns publication.
type Feed struct {
	symbol            string
	url               string
	dialer            *websocket.Dialer
	snapshotURL       string
	http              *http.Client
	snapshotAdmission *snapshotBudget
	onEvent           func(context.Context, sourceEvent) error
}

// NewFeed constructs no network connection or goroutine.
func NewFeed(symbol string) (*Feed, error) {
	if !native.Symbol(symbol) {
		return nil, native.ErrInvalid
	}
	return &Feed{
		symbol:      symbol,
		url:         endpoint + strings.ToLower(symbol) + "@depth20@100ms",
		snapshotURL: "https://fapi.binance.com/fapi/v1/depth?symbol=" + url.QueryEscape(symbol) + "&limit=20",
		http: &http.Client{
			Timeout: 500 * time.Millisecond,
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext,
				TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
				TLSHandshakeTimeout: 500 * time.Millisecond,
				MaxConnsPerHost:     1,
				MaxIdleConnsPerHost: 1,
				IdleConnTimeout:     30 * time.Second,
			},
		},
		snapshotAdmission: newSnapshotBudget(),
		dialer: &websocket.Dialer{
			Proxy:            nil,
			NetDialContext:   (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSClientConfig:  &tls.Config{MinVersion: tls.VersionTLS12},
			HandshakeTimeout: 5 * time.Second,
			ReadBufferSize:   4096,
			WriteBufferSize:  4096,
		},
	}, nil
}

// Run owns an independent reconnecting WS reader and same-source REST fallback.
// Only this coordinator publishes; every input queue is one latest observation.
// A quiet book stays valid only while its own socket answers pings, and never
// beyond quietBookAge.
// All readers, queued admissions and sockets are cancelled and joined on exit.
func (f *Feed) Run(parent context.Context, publish func(context.Context, *commonv1.VenueBook) error) error {
	if parent == nil || publish == nil {
		return native.ErrInvalid
	}
	ctx, cancel := context.WithCancel(parent)
	wsUpdates := make(chan depthPush, 1)
	restUpdates := make(chan depthFallback, 1)
	proofs := make(chan depthProof, 1)
	failures := make(chan error, 2)
	activity := &depthActivity{
		last: time.Now(),
		wake: make(chan struct{}, 1),
	}
	var workers sync.WaitGroup
	workers.Go(func() { failures <- f.reconnectDepth(ctx, wsUpdates, proofs) })
	workers.Go(func() { failures <- f.fallbackDepth(ctx, activity, restUpdates) })
	defer func() { cancel(); workers.Wait(); f.http.CloseIdleConnections() }()
	var sequence int64
	var retained retainedDepth
	fallback := false
	for {
		var book *commonv1.VenueBook
		var opened time.Time
		var rest bool
		var queued time.Duration
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failures:
			return err
		case retained.proof = <-proofs:
			// The book did not change; only its validity and the next REST
			// check follow the live link.
			if retained.keptUntil() == 0 {
				continue
			}
			activity.prove(retained.proof.sent)
			if kept := retained.extended(); kept != nil {
				if err := publish(ctx, kept); err != nil {
					return err
				}
				retained.book = kept
			}
			continue
		case update := <-wsUpdates:
			book, opened = update.book, update.opened
			retained.doubted = time.Time{}
		case update := <-restUpdates:
			book, queued, rest = update.book, update.waited, true
		}
		if book == nil || book.Sequence < sequence || book.ValidUntilMs <= time.Now().UnixMilli() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if rest {
			retained.acceptSnapshot(book)
		} else {
			retained.acceptPush(book, opened)
			activity.accept()
		}
		if err := publish(ctx, book); err != nil {
			return err
		}
		sequence = book.Sequence
		if rest && !fallback || !rest && fallback {
			kind, stage := sourceRecovered, sourceStageWSRead
			if rest {
				kind, stage = sourceFallback, sourceStageREST
			}
			if err := f.notify(ctx, sourceEvent{
				kind:   kind,
				stage:  stage,
				queued: queued,
			}); err != nil {
				return err
			}
		}
		fallback = rest
	}
}

// runFrames owns one socket. A link, when given, pings it for liveness proofs.
func (f *Feed) runFrames(parent context.Context, link *depthLink, publish func(context.Context, []byte, time.Time) error) (result error) {
	ctx, cancel := context.WithTimeout(parent, 23*time.Hour)
	defer cancel()
	conn, response, err := f.dialer.DialContext(ctx, f.url, nil)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return socketFailure(err, response)
	}
	conn.SetReadLimit(64 * 1024)
	conn.SetPingHandler(func(data string) error {
		if err := conn.SetReadDeadline(time.Now().Add(sourceReadWindow)); err != nil {
			return err
		}
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})
	if link != nil {
		defer link.start(ctx, conn)()
	}
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = conn.Close(); close(closed) })
	defer func() {
		result = errors.Join(result, conn.Close())
		if !stop() {
			<-closed
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := conn.SetReadDeadline(time.Now().Add(sourceReadWindow)); err != nil {
			return err
		}
		kind, data, err := conn.ReadMessage()
		if err != nil {
			return sourceError(sourceStageWSRead, errors.Join(ctx.Err(), err), 0)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if kind != websocket.TextMessage {
			return native.ErrInvalid
		}
		if err := publish(ctx, data, time.Now()); err != nil {
			return err
		}
	}
}

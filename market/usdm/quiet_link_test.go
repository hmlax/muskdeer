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
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

// quietLimit is the longest a complete observation may live on link evidence.
const quietLimit = 5 * time.Second

type published struct {
	at   time.Time
	book *common.VenueBook
}

// depthPeer scripts one exchange: socket owns each accepted connection until
// it returns, snapshot answers each REST read.
type depthPeer struct {
	socket   func(attempt int64, conn *websocket.Conn)
	snapshot func(w http.ResponseWriter)

	mu    sync.Mutex
	reads []time.Time
}

func (p *depthPeer) snapshotReads() []time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]time.Time(nil), p.reads...)
}

func pushDepth(conn *websocket.Conn, sequence int, bid, ask string) error {
	frame := fmt.Sprintf(`{"e":"depthUpdate","E":%d,"s":"SUNUSDT","U":%d,"u":%d,"b":[["%s","1"]],"a":[["%s","1"]]}`, time.Now().UnixMilli(), sequence, sequence, bid, ask)
	return conn.WriteMessage(websocket.TextMessage, []byte(frame))
}

// answerPings keeps the socket open and answers pings until it is closed or
// the limit passes; it pushes nothing.
func answerPings(conn *websocket.Conn, limit time.Duration) {
	_ = conn.SetReadDeadline(time.Now().Add(limit))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func refuseSnapshot(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }

func answerSnapshot(sequence int, bid, ask string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		changed := time.Now().Add(-10 * time.Second).UnixMilli()
		_, _ = fmt.Fprintf(w, `{"lastUpdateId":%d,"E":%d,"T":%d,"bids":[["%s","1"]],"asks":[["%s","1"]]}`, sequence, changed, changed, bid, ask)
	}
}

// follow runs the feed against the peer and returns every published book.
func (p *depthPeer) follow(t *testing.T, limit time.Duration) []published {
	t.Helper()
	var attempts atomic.Int64
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/snapshot" {
			p.mu.Lock()
			p.reads = append(p.reads, time.Now())
			p.mu.Unlock()
			p.snapshot(w)
			return
		}
		attempt := attempts.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		p.socket(attempt, conn)
	}))
	defer server.Close()
	feed, err := NewFeed("SUNUSDT")
	if err != nil {
		t.Fatal(err)
	}
	feed.url = "wss" + strings.TrimPrefix(server.URL, "https")
	feed.dialer.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	feed.http = server.Client()
	feed.snapshotURL = server.URL + "/snapshot"
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	var books []published
	err = feed.Run(ctx, func(_ context.Context, book *common.VenueBook) error {
		now := time.Now()
		if book.ValidUntilMs <= now.UnixMilli() || book.ValidUntilMs > now.Add(native.BookAge).UnixMilli() {
			t.Errorf("published validity left the freshness window: now=%d book=%v", now.UnixMilli(), book)
		}
		books = append(books, published{at: now, book: proto.CloneOf(book)})
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) || len(books) == 0 {
		t.Fatalf("feed stopped early: books=%d error=%v", len(books), err)
	}
	return books
}

// requireContinuous fails when any book expired before the next publication.
func requireContinuous(t *testing.T, books []published) {
	t.Helper()
	for i := 1; i < len(books); i++ {
		if until := books[i-1].book.ValidUntilMs; books[i].at.UnixMilli() > until {
			t.Fatalf("book was missing for %dms before publication %d", books[i].at.UnixMilli()-until, i)
		}
	}
}

func TestAnsweredPingsKeepAQuietBookUntilItsOwnLimit(t *testing.T) {
	t.Parallel()
	peer := &depthPeer{
		socket: func(_ int64, conn *websocket.Conn) {
			if pushDepth(conn, 10, "99", "101") == nil {
				answerPings(conn, time.Minute)
			}
		},
		snapshot: refuseSnapshot,
	}
	books := peer.follow(t, 6*time.Second)
	requireContinuous(t, books)
	first, last := books[0].book, books[len(books)-1].book
	limit := first.EventAtMs + quietLimit.Milliseconds()
	if last.ValidUntilMs > limit || last.ValidUntilMs < limit-500 {
		t.Fatalf("quiet book ended %dms after its observation, want about %v", last.ValidUntilMs-first.EventAtMs, quietLimit)
	}
	for _, entry := range books {
		same := proto.CloneOf(entry.book)
		same.ValidUntilMs = first.ValidUntilMs
		if !proto.Equal(same, first) {
			t.Fatalf("link evidence changed the observation: first=%v later=%v", first, entry.book)
		}
	}
	if reads := peer.snapshotReads(); len(reads) == 0 || reads[0].Sub(books[0].at) < 1800*time.Millisecond {
		t.Fatalf("live quiet stream did not postpone its REST check: %v after %v", reads, books[0].at)
	}
}

func TestQuietBookIsCheckedByRESTAndStaysAvailable(t *testing.T) {
	t.Parallel()
	peer := &depthPeer{
		socket: func(_ int64, conn *websocket.Conn) {
			if pushDepth(conn, 10, "99", "101") == nil {
				answerPings(conn, time.Minute)
			}
		},
		snapshot: answerSnapshot(12, "99", "101"),
	}
	books := peer.follow(t, 6500*time.Millisecond)
	requireContinuous(t, books)
	last := books[len(books)-1].book
	if last.ValidUntilMs <= time.Now().UnixMilli() || last.SnapshotStartedAtMs == 0 || last.Sequence != 12 {
		t.Fatalf("checked quiet book was not kept: %v", last)
	}
	if reads := peer.snapshotReads(); len(reads) < 2 || len(reads) > 3 {
		t.Fatalf("quiet stream used %d REST reads in 6.5s, want one about every 2s", len(reads))
	}
}

func TestClosedLinkStopsKeepingTheBook(t *testing.T) {
	t.Parallel()
	var closed atomic.Int64
	peer := &depthPeer{
		socket: func(attempt int64, conn *websocket.Conn) {
			if attempt > 1 || pushDepth(conn, 10, "99", "101") != nil {
				return
			}
			answerPings(conn, 1300*time.Millisecond)
			closed.Store(time.Now().UnixMilli())
		},
		snapshot: refuseSnapshot,
	}
	books := peer.follow(t, 3500*time.Millisecond)
	first, last := books[0].book, books[len(books)-1].book
	if last.ValidUntilMs <= first.ValidUntilMs {
		t.Fatal("link evidence never extended the quiet book")
	}
	if last.ValidUntilMs > closed.Load()+native.BookAge.Milliseconds() {
		t.Fatalf("closed link kept the book for %dms", last.ValidUntilMs-closed.Load())
	}
	if reads := peer.snapshotReads(); len(reads) == 0 || reads[0].UnixMilli() > closed.Load()+1000 {
		t.Fatalf("closed link did not return to the fast REST schedule: %v, closed at %d", reads, closed.Load())
	}
}

func TestReconnectedLinkCannotKeepAnEarlierBook(t *testing.T) {
	t.Parallel()
	start := time.Now()
	var closed atomic.Int64
	peer := &depthPeer{
		socket: func(attempt int64, conn *websocket.Conn) {
			if attempt > 1 {
				answerPings(conn, time.Minute)
				return
			}
			if pushDepth(conn, 10, "99", "101") == nil {
				answerPings(conn, 300*time.Millisecond)
			}
			closed.Store(time.Now().UnixMilli())
		},
	}
	var answered atomic.Bool
	peer.snapshot = func(w http.ResponseWriter) {
		if time.Since(start) < 2200*time.Millisecond || !answered.CompareAndSwap(false, true) {
			refuseSnapshot(w)
			return
		}
		answerSnapshot(12, "98", "100")(w)
	}
	books := peer.follow(t, 5500*time.Millisecond)
	var checked *common.VenueBook
	for _, entry := range books {
		if entry.book.SnapshotStartedAtMs == 0 {
			if entry.book.ValidUntilMs > closed.Load()+native.BookAge.Milliseconds() {
				t.Fatalf("new link kept a book it never covered: %v", entry.book)
			}
			continue
		}
		checked = entry.book
	}
	if checked == nil {
		t.Fatal("REST observation was not published")
	}
	if kept := checked.ValidUntilMs - checked.SnapshotStartedAtMs; kept < 2500 || kept > quietLimit.Milliseconds() {
		t.Fatalf("new link kept its own REST observation for %dms", kept)
	}
}

func TestSilentStreamContradictedByRESTIsNotTrusted(t *testing.T) {
	t.Parallel()
	peer := &depthPeer{
		socket: func(_ int64, conn *websocket.Conn) {
			if pushDepth(conn, 10, "99", "101") != nil {
				return
			}
			resume := time.AfterFunc(4500*time.Millisecond, func() { _ = pushDepth(conn, 30, "97", "99") })
			defer resume.Stop()
			answerPings(conn, time.Minute)
		},
		snapshot: answerSnapshot(20, "98", "100"),
	}
	books := peer.follow(t, 6*time.Second)
	contradicted, resumed := 0, false
	for _, entry := range books {
		switch entry.book.Sequence {
		case 20:
			contradicted++
			if entry.book.ValidUntilMs > entry.book.SnapshotStartedAtMs+native.BookAge.Milliseconds() {
				t.Fatalf("pings kept a stream that missed a change: %v", entry.book)
			}
		case 30:
			resumed = resumed || entry.book.ValidUntilMs > entry.book.EventAtMs+native.BookAge.Milliseconds()
		}
	}
	if contradicted < 3 || !resumed {
		t.Fatalf("contradiction handling: REST books=%d, trust returned with the next push=%v", contradicted, resumed)
	}
}

func TestForeignPongsProveNothing(t *testing.T) {
	t.Parallel()
	peer := &depthPeer{
		socket: func(_ int64, conn *websocket.Conn) {
			conn.SetPingHandler(func(string) error {
				for _, payload := range []string{"", "alive", "-1", "0", "9223372036854775807"} {
					if err := conn.WriteControl(websocket.PongMessage, []byte(payload), time.Now().Add(time.Second)); err != nil {
						return err
					}
				}
				return nil
			})
			if pushDepth(conn, 10, "99", "101") == nil {
				answerPings(conn, time.Minute)
			}
		},
		snapshot: refuseSnapshot,
	}
	if books := peer.follow(t, 2500*time.Millisecond); len(books) != 1 {
		t.Fatalf("pongs without our send time renewed the book: %d publications", len(books))
	}
}

func TestRESTScheduleFollowsLinkEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		activity := &depthActivity{
			last: start,
			wake: make(chan struct{}, 1),
		}
		due := func(step string, want time.Duration) {
			t.Helper()
			if got := activity.quietAt().Sub(start); got != want {
				t.Fatalf("%s: REST due at %v, want %v", step, got, want)
			}
		}
		due("no evidence", 750*time.Millisecond)
		activity.prove(start.Add(500 * time.Millisecond))
		due("one pong", 1250*time.Millisecond)
		activity.prove(start.Add(1500 * time.Millisecond))
		due("steady pongs", 2*time.Second)
		if _, _, quiet := activity.attempt(t.Context()); quiet {
			t.Fatal("REST started before its check was due")
		}
		activity.refresh(start.Add(2100 * time.Millisecond))
		due("pongs stopped after the check", 2250*time.Millisecond)
		activity.prove(start.Add(4 * time.Second))
		due("steady pongs after the check", 4100*time.Millisecond)
		time.Sleep(5 * time.Second)
		activity.accept()
		due("next push", 5750*time.Millisecond)
	})
}

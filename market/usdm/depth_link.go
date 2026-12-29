package usdm

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	common "github.com/hmlax/muskdeer/deer/pb/common/v1"
	"github.com/hmlax/muskdeer/deer/trading/native"
)

const (
	// The stream pushes only when its top twenty levels change, so a quiet
	// symbol needs its own evidence that the socket still works. Binance
	// allows ten client messages per second on one connection.
	depthPingInterval = 500 * time.Millisecond

	// quietBookAge bounds a complete observation whatever its link proves.
	quietBookAge = 5 * time.Second

	// quietVerifyAge is when a quiet book is read again through REST. It leaves
	// the shared REST queue about three seconds before quietBookAge.
	quietVerifyAge = 2 * time.Second

	// minimumExtension avoids republishing books that pushes already renew, and
	// late pongs whose validity would end while it is being published.
	minimumExtension = 100 * time.Millisecond
)

// depthProof states that the socket opened at opened was still delivering at
// sent. Frames are ordered: everything pushed before the pong was read first.
type depthProof struct{ opened, sent time.Time }

// depthLink pings one established depth socket and turns pongs into proofs.
type depthLink struct {
	opened time.Time
	proofs chan depthProof
}

// start must run before the socket's first read. The returned function stops
// and joins the ping sender.
func (l *depthLink) start(ctx context.Context, conn *websocket.Conn) func() {
	l.opened = time.Now()
	conn.SetPongHandler(func(data string) error {
		// The payload is our own send offset; anything else proves nothing.
		offset, err := strconv.ParseInt(data, 10, 64)
		if err != nil || offset <= 0 || time.Duration(offset) > time.Since(l.opened) {
			return nil
		}
		offerLatest(l.proofs, depthProof{
			opened: l.opened,
			sent:   l.opened.Add(time.Duration(offset)),
		})
		return nil
	})
	work, cancel := context.WithCancel(ctx)
	var sender sync.WaitGroup
	sender.Go(func() {
		ticker := time.NewTicker(depthPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-ticker.C:
			}
			payload := strconv.FormatInt(int64(time.Since(l.opened)), 10)
			if err := conn.WriteControl(websocket.PingMessage, []byte(payload), time.Now().Add(time.Second)); err != nil {
				// The reader owns reconnecting; closing makes it notice now.
				_ = conn.Close()
				return
			}
		}
	})
	return func() { cancel(); sender.Wait() }
}

// retainedDepth is the coordinator's current observation and what keeps it.
type retainedDepth struct {
	book *common.VenueBook
	// observed starts quietBookAge.
	observed time.Time
	// covered is the time from which one socket must have been open without
	// interruption to have delivered every later change.
	covered time.Time
	proof   depthProof
	// doubted is the open time of a socket that stayed silent through a change
	// REST could see. Its pings count again after its next push.
	doubted time.Time
}

func (r *retainedDepth) acceptPush(book *common.VenueBook, opened time.Time) {
	r.book = book
	r.observed = time.UnixMilli(min(book.EventAtMs, book.ReceivedAtMs))
	r.covered = opened
}

func (r *retainedDepth) acceptSnapshot(book *common.VenueBook) {
	if r.linked() && !sameLevels(r.book, book) {
		r.doubted = r.proof.opened
	}
	r.book = book
	r.observed = time.UnixMilli(book.SnapshotStartedAtMs)
	r.covered = r.observed
	book.ValidUntilMs = max(book.ValidUntilMs, r.keptUntil())
}

// linked reports whether the proven socket has covered the retained book since
// it was observed. A later socket cannot vouch for changes it never carried.
func (r *retainedDepth) linked() bool {
	return r.book != nil && !r.proof.sent.IsZero() && !r.covered.Before(r.proof.opened)
}

// keptUntil is the validity supported by the latest pong, or zero.
func (r *retainedDepth) keptUntil() int64 {
	if !r.linked() || r.doubted.Equal(r.proof.opened) {
		return 0
	}
	return min(r.proof.sent.Add(native.BookAge).UnixMilli(), r.observed.Add(quietBookAge).UnixMilli())
}

// extended returns the same observation with its later validity, or nil when
// the pong adds nothing worth publishing.
func (r *retainedDepth) extended() *common.VenueBook {
	until := r.keptUntil()
	if r.book == nil || until < max(r.book.ValidUntilMs, time.Now().UnixMilli())+minimumExtension.Milliseconds() {
		return nil
	}
	book := proto.CloneOf(r.book)
	book.ValidUntilMs = until
	return book
}

func sameLevels(a, b *common.VenueBook) bool {
	same := func(x, y *common.VenueLevel) bool { return x.Price == y.Price && x.Quantity == y.Quantity }
	return slices.EqualFunc(a.Bids, b.Bids, same) && slices.EqualFunc(a.Asks, b.Asks, same)
}

// offerLatest replaces an unread value instead of queueing behind it. Each
// channel has one sender and a capacity of one.
func offerLatest[T any](updates chan T, value T) {
	select {
	case updates <- value:
		return
	default:
	}
	select {
	case <-updates:
	default:
	}
	select {
	case updates <- value:
	default:
	}
}

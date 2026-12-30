package execws

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/jonboulle/clockwork"

	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

const (
	testEvery   = 30 * time.Second
	testTimeout = 30 * time.Second
)

func newTestLiveness() *Liveness {
	return NewLiveness(clockwork.NewRealClock(), testEvery, testTimeout)
}

// TestSilenceCountsOnlyWithNothingPending: the other end is gone once it
// has said nothing, and nothing has been pending, for a window's periods in
// a row.
func TestSilenceCountsOnlyWithNothingPending(t *testing.T) {
	l := NewLiveness(clockwork.NewFakeClock(), 100*time.Millisecond, 250*time.Millisecond)
	// periods ends n periods, in none of which the other end may be gone.
	periods := func(n int, when string) {
		t.Helper()
		for i := range n {
			if l.gone() {
				t.Fatalf("gone in period %d %s", i+1, when)
			}
		}
	}
	periods(1, "that it began in")
	periods(3, "of silence")
	l.Heard()
	periods(1, "that the other end was heard in")
	periods(3, "of silence after it")
	done := l.Pending()
	periods(100, "with something pending")
	done()
	periods(1, "that the pending ended in")
	periods(3, "of silence after it")
	if !l.gone() {
		t.Error("not gone after a window of silence")
	}
}

// pipe is a WebSocket whose ends client and server tell of.
func pipe(t *testing.T, client, server *Liveness) (cc, sc *websocket.Conn) {
	t.Helper()
	return testutil.WebSocketPipe(t,
		&websocket.DialOptions{OnPingReceived: client.OnPing, OnPongReceived: client.OnPong},
		&websocket.AcceptOptions{OnPingReceived: server.OnPing, OnPongReceived: server.OnPong})
}

// end is one end of a WebSocket, relaying as an exec's do.
type end struct {
	name string
	live *Liveness
	c    *websocket.Conn
	// hold, if set, holds up what takes this end's data until it closes.
	hold chan struct{}
	// got counts the messages with data taken.
	got int
}

// run runs both ends until stop, failing the test if either ends before.
func run(t *testing.T, ends ...*end) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	for _, e := range ends {
		go func() {
			if err := e.live.Run(ctx, e.c); err != nil {
				t.Errorf("the %s took the other end to be gone: %v", e.name, err)
			}
		}()
		go func() {
			for {
				_, b, err := e.c.Read(context.Background())
				if err != nil {
					if ctx.Err() == nil {
						t.Errorf("the %s's read failed: %v", e.name, err)
					}
					return
				}
				e.live.Heard()
				if len(b) == 0 {
					continue
				}
				done := e.live.Pending()
				if e.hold != nil {
					<-e.hold
				}
				done()
				e.got++
			}
		}()
	}
	return func() {
		cancel()
		for _, e := range ends {
			_ = e.c.CloseNow()
		}
		synctest.Wait()
	}
}

// TestAnIdleConnectionStaysOpen: each end's empty messages keep the other.
func TestAnIdleConnectionStaysOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := &end{name: "client", live: newTestLiveness()}, &end{name: "server", live: newTestLiveness()}
		client.c, server.c = pipe(t, client.live, server.live)
		stop := run(t, client, server)
		defer stop()
		time.Sleep(time.Hour) //nolint:forbidigo // virtual time
	})
}

// TestDataBackedUpDropsNeitherEnd: an end whose write is held up, by the
// other not taking its data, keeps the connection, as does the other, and
// the data arrives once it is taken. A ping, which an end that sends them
// adds to that, changes nothing.
func TestDataBackedUpDropsNeitherEnd(t *testing.T) {
	for _, from := range []string{"client", "server"} {
		t.Run("from the "+from, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := &end{name: "client", live: newTestLiveness()}, &end{name: "server", live: newTestLiveness()}
				client.c, server.c = pipe(t, client.live, server.live)
				sender, taker := client, server
				if from == "server" {
					sender, taker = server, client
				}
				taker.hold = make(chan struct{})
				stop := run(t, client, server)
				defer stop()

				const messages = 3
				sent := 0
				go func() {
					for range messages {
						done := sender.live.Pending()
						err := sender.c.Write(context.Background(), websocket.MessageBinary, make([]byte, 32<<10))
						done()
						if err != nil {
							t.Errorf("the %s's write failed: %v", from, err)
							return
						}
						sent++
					}
				}()
				synctest.Wait()
				if sent == messages {
					t.Fatal("nothing is backed up")
				}
				go func() { _ = taker.c.Ping(context.Background()) }()
				time.Sleep(10 * time.Minute) //nolint:forbidigo // virtual time
				close(taker.hold)
				synctest.Wait()
				if sent != messages || taker.got != messages {
					t.Errorf("%d messages sent and %d taken once the other end took them; want %d", sent, taker.got, messages)
				}
			})
		})
	}
}

// TestAPingIsAnswered: with nothing pending, a client that pings gets its
// pong.
func TestAPingIsAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := &end{name: "client", live: newTestLiveness()}, &end{name: "server", live: newTestLiveness()}
		client.c, server.c = pipe(t, client.live, server.live)
		stop := run(t, client, server)
		defer stop()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := client.c.Ping(ctx); err != nil {
			t.Error(err)
		}
	})
}

// TestASilentPeerIsGone: an end that reads but sends nothing is gone within
// a period of a window of silence.
func TestASilentPeerIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := newTestLiveness()
		cc, sc := pipe(t, newTestLiveness(), live)
		defer func() { _ = sc.CloseNow() }()
		defer func() { _ = cc.CloseNow() }()
		go func() {
			for {
				if _, _, err := cc.Read(context.Background()); err != nil {
					return
				}
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		began := time.Now()
		if err := live.Run(ctx, sc); !errors.Is(err, ErrPeerGone) {
			t.Fatalf("ended with %v, want %v", err, ErrPeerGone)
		}
		if took := time.Since(began); took < testEvery+testTimeout || took > 2*testEvery+testTimeout {
			t.Errorf("gone after %v of silence", took)
		}
	})
}

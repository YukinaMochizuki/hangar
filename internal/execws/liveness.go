package execws

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/jonboulle/clockwork"
)

// ErrPeerGone ends an exec whose other end has gone silent.
var ErrPeerGone = errors.New("the other end of the exec stopped answering")

// Liveness tells whether the other end of an exec's WebSocket is there:
// silence counts only while nothing is pending either way, as data backed
// up holds up what the other end sends (docs/decisions/node-tunnel.md).
// Make it with NewLiveness.
type Liveness struct {
	ticker clockwork.Ticker
	// limit is how many periods of silence in a row mean the other end is
	// gone, and silent how many there have been. Periods, not time passed:
	// a process held up itself hears nothing meanwhile, and sees one tick
	// for however long that was.
	limit, silent int
	busy          atomic.Int64
	// active is whether, since the last tick, the other end sent anything
	// or something pending ended.
	active atomic.Bool
}

// NewLiveness is a Liveness writing an empty message every every on clock,
// and taking the other end to be gone after every and timeout of silence
// with nothing pending, in whole periods of every. The first period begins
// here, before Run.
func NewLiveness(clock clockwork.Clock, every, timeout time.Duration) *Liveness {
	l := &Liveness{ticker: clock.NewTicker(every), limit: int((2*every + timeout - 1) / every)}
	l.active.Store(true)
	return l
}

// Heard records that the other end sent something.
func (l *Liveness) Heard() { l.active.Store(true) }

// Pending marks something under way that the other end, or the process,
// can hold up, such as a write to the other end; done ends it.
func (l *Liveness) Pending() (done func()) {
	l.busy.Add(1)
	return func() {
		l.active.Store(true)
		l.busy.Add(-1)
	}
}

// OnPing and OnPong are the WebSocket's callbacks, which count a ping or a
// pong as the other end's. A ping is not answered while something is
// pending: coder/websocket fails the read that took the ping if its pong
// waits 5 s behind a write, and nothing tells how long the next one takes.
func (l *Liveness) OnPing(context.Context, []byte) bool { l.Heard(); return l.busy.Load() == 0 }
func (l *Liveness) OnPong(context.Context, []byte)      { l.Heard() }

// Run writes c an empty message each period until ctx ends, then returns
// nil, or ErrPeerGone, or why a write to c failed: the connection is over,
// perhaps as it should be, which reading c tells. Not pings: coder/websocket
// fails one that waits 5 s behind a write. It runs once.
func (l *Liveness) Run(ctx context.Context, c *websocket.Conn) error {
	defer l.ticker.Stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := make(chan error, 1)
	// A write held up makes those due meanwhile one.
	due := make(chan struct{}, 1)
	go func() {
		ws := context.WithoutCancel(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-due:
			}
			if err := c.Write(ws, websocket.MessageBinary, nil); err != nil {
				failed <- err
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case <-l.ticker.Chan():
		}
		if l.gone() {
			return ErrPeerGone
		}
		select {
		case due <- struct{}{}:
		default:
		}
	}
}

// gone ends a period, and says whether the other end is gone with it.
func (l *Liveness) gone() bool {
	if active := l.active.Swap(false); active || l.busy.Load() > 0 {
		l.silent = 0
		return false
	}
	l.silent++
	return l.silent >= l.limit
}

// KeepAlive and Control's user timeout drop, within about a minute, a
// peer that stops answering probes or leaves writes unacknowledged. Linux
// counts a peer that answers but does not read as the latter.
var KeepAlive = net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 10 * time.Second, Count: 3}

const userTimeout = 60 * time.Second

package apiserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1/nodev1connect"
	"github.com/YukinaMochizuki/hangar/internal/portforwardws"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// holdingNode is a node whose guest takes nothing: a port forward lasts
// until its call is ended. requests tells how its requests ended, and
// calls that the call did.
type holdingNode struct {
	nodev1connect.UnimplementedNodeServiceHandler
	requests chan error
	calls    chan struct{}
}

func (n *holdingNode) PortForward(ctx context.Context, stream *connect.BidiStream[nodev1.PortForwardRequest, nodev1.PortForwardResponse]) error {
	for {
		if _, err := stream.Receive(); err != nil {
			n.requests <- err
			break
		}
	}
	<-ctx.Done()
	n.calls <- struct{}{}
	return ctx.Err()
}

// TestAClosedForwardIsGivenTimeToDrain: a client that closes a port forward
// in good order ends the node's requests, and the node's call lasts
// tunnelDrain more; one that drops it ends the call with its requests
// unfinished.
func TestAClosedForwardIsGivenTimeToDrain(t *testing.T) {
	t.Parallel()
	w := newStreamWorld(t)
	n := &holdingNode{requests: make(chan error, 1), calls: make(chan struct{}, 1)}
	w.connectNodeServing(t, n)
	open := func() *websocket.Conn {
		return w.dial(t, w.asBob(), portforwardws.Path("web", "containers", "api", 8080), portforwardws.Subprotocol, false)
	}
	ended := func() (requests error) {
		t.Helper()
		testutil.Eventually(t, "the node's requests ended", func() bool {
			select {
			case requests = <-n.requests:
				return true
			default:
				return false
			}
		})
		return requests
	}
	callEnded := func() {
		t.Helper()
		testutil.Eventually(t, "the node's call ended", func() bool {
			select {
			case <-n.calls:
				return true
			default:
				return false
			}
		})
	}

	_ = open().Close(websocket.StatusNormalClosure, "")
	if err := ended(); !errors.Is(err, io.EOF) {
		t.Errorf("the client closed, and the node's requests ended with %v", err)
	}
	w.clock.Advance(tunnelDrain - 1)
	testutil.Unchanged(t, "the forward, before its time to drain is over", 200*time.Millisecond, func() (string, error) {
		return fmt.Sprintf("%d ended", len(w.auditLines("portforward closed"))), nil
	})
	w.clock.Advance(1)
	callEnded()
	testutil.Eventually(t, "the forward's end logged", func() bool { return len(w.auditLines("portforward closed")) == 1 })
	wantFields(t, w.auditLines("portforward closed")[0], map[string]any{"code": "deadline_exceeded"})

	_ = open().CloseNow()
	if err := ended(); errors.Is(err, io.EOF) {
		t.Error("the client dropped the forward, and the node's requests ended as if it had closed it")
	}
	callEnded()
}

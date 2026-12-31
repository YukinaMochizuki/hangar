package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	"github.com/YukinaMochizuki/hangar/internal/execws"
)

// tunnel relays in and out over the WebSocket at path, a machine
// capability's that carries one connection's bytes (an SSH tunnel, a port
// forward), until either ends: in's end closes the WebSocket, its failing
// drops the WebSocket, and the server's close ends the call.
func (a *app) tunnel(ctx context.Context, sc *sshContext, path, subprotocol string, maxMessage int64, in io.Reader, out io.Writer) error {
	header := http.Header{}
	if err := sc.creds.set(ctx, header.Set); err != nil {
		return err
	}
	live := a.liveness()
	hc, base := a.execHTTPClient(sc.c)
	conn, resp, err := websocket.Dial(ctx, base+path, &websocket.DialOptions{
		HTTPClient: hc, HTTPHeader: header, Subprotocols: []string{subprotocol},
		OnPingReceived: live.OnPing, OnPongReceived: live.OnPong,
	})
	if err != nil {
		if resp == nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusSwitchingProtocols {
			return execws.ReadError(resp)
		}
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(maxMessage)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ws := context.WithoutCancel(ctx)
	stopOnCancel := context.AfterFunc(ctx, func() { _ = conn.CloseNow() })
	defer stopOnCancel()
	go func() {
		if errors.Is(live.Run(ctx, conn), execws.ErrPeerGone) {
			cancel(errServerGone)
		}
	}()
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				done := live.Pending()
				werr := conn.Write(ws, websocket.MessageBinary, buf[:n])
				done()
				if werr != nil {
					return
				}
			}
			if errors.Is(err, io.EOF) {
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
			if err != nil {
				// Not a close, which would tell the guest that in ended.
				cancel(fmt.Errorf("the local connection broke: %w", err))
				return
			}
		}
	}()
	for {
		typ, b, err := conn.Read(ws)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			err = endOf(err)
			if connect.CodeOf(err) == connect.CodeAborted {
				// The guest broke the connection: not the conflict exitCode has
				// Aborted for.
				return &exitError{code: ExitError, err: err}
			}
			return err
		}
		live.Heard()
		if typ != websocket.MessageBinary {
			continue
		}
		done := live.Pending()
		_, err = out.Write(b)
		done()
		if err != nil {
			return err
		}
	}
}

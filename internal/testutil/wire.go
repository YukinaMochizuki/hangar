package testutil

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// Wire tells when an end of a TCP connection has taken in all the other
// wrote. Its Listener and Dial make the two ends, of one connection at a
// time. The connection's buffers are small, so little is under way in it
// once an end stops reading.
type Wire struct {
	toServer, toClient flow
}

// flow is what one end writes and the other reads.
type flow struct {
	mu            sync.Mutex
	wrote, read   int
	readersInRead int
}

// Listener is l, whose connections are the wire's server ends.
func (w *Wire) Listener(l net.Listener) net.Listener { return wireListener{l, w} }

type wireListener struct {
	net.Listener
	w *Wire
}

func (l wireListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return newWireConn(c, &l.w.toServer, &l.w.toClient)
}

// Dial dials the wire's client end, as a net.Dialer's DialContext does.
func (w *Wire) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := new(net.Dialer).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return newWireConn(c, &w.toClient, &w.toServer)
}

// ServerTook reports whether the server has read all the client wrote and
// begun to read past it. Of a server that handles each message before it
// reads the next, it has handled them all.
func (w *Wire) ServerTook() bool { return w.toServer.taken() }

// ClientTook is ServerTook the other way.
func (w *Wire) ClientTook() bool { return w.toClient.taken() }

func (f *flow) taken() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.readersInRead > 0 && f.read == f.wrote
}

type wireConn struct {
	net.Conn
	in, out *flow
}

func newWireConn(c net.Conn, in, out *flow) (net.Conn, error) {
	const buffer = 64 << 10
	tcp := c.(*net.TCPConn)
	if err := errors.Join(tcp.SetReadBuffer(buffer), tcp.SetWriteBuffer(buffer)); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &wireConn{Conn: c, in: in, out: out}, nil
}

func (c *wireConn) Read(p []byte) (int, error) {
	c.in.mu.Lock()
	c.in.readersInRead++
	c.in.mu.Unlock()
	n, err := c.Conn.Read(p)
	c.in.mu.Lock()
	defer c.in.mu.Unlock()
	c.in.readersInRead--
	c.in.read += n
	return n, err
}

func (c *wireConn) Write(p []byte) (int, error) {
	c.out.mu.Lock()
	c.out.wrote += len(p) // before the other end can read it
	c.out.mu.Unlock()
	return c.Conn.Write(p)
}

// PipeTransport serves each request by h over a net.Pipe, for a WebSocket
// in a synctest bubble. The pipe holds nothing: a write waits until the
// other end reads it. h must hijack the connection, as an upgrade does.
func PipeTransport(h http.Handler) http.RoundTripper { return pipeTransport{h} }

type pipeTransport struct{ h http.Handler }

func (p pipeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	client, server := net.Pipe()
	w := hijacker{httptest.NewRecorder(), server, make(chan struct{})}
	go p.h.ServeHTTP(w, r)
	select {
	case <-w.hijacked:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	resp := w.Result()
	resp.Body = client
	return resp, nil
}

type hijacker struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	hijacked chan struct{}
}

func (h hijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	close(h.hijacked)
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

// WebSocketPipe is the two ends of a WebSocket over PipeTransport.
func WebSocketPipe(t testing.TB, dial *websocket.DialOptions, accept *websocket.AcceptOptions) (client, server *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	opts := *dial
	opts.HTTPClient = &http.Client{Transport: PipeTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, accept)
		if err != nil {
			t.Errorf("accepting the WebSocket: %v", err)
		}
		accepted <- c
	}))}
	client, _, err := websocket.Dial(context.Background(), "ws://pipe.test", &opts) //nolint:bodyclose // the WebSocket's own
	if err != nil {
		t.Fatal(err)
	}
	return client, <-accepted
}

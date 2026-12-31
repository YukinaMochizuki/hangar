package node

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
)

// writeToldConn is a guest's connection whose write is told of how it
// ended, as the kernel tells once, leaving its read an EOF.
type writeToldConn struct {
	*net.TCPConn
	werr  error
	wrote chan struct{}
}

func (c *writeToldConn) Write([]byte) (int, error) { close(c.wrote); return 0, c.werr }
func (c *writeToldConn) Read([]byte) (int, error)  { <-c.wrote; return 0, io.EOF }
func (c *writeToldConn) Close() error              { return nil }
func (c *writeToldConn) SetLinger(int) error       { return nil }

// TestABreakOnlyAWriteIsToldOf: a guest's connection that its read says
// ended broke if a write to it was told of a break, and ended in good order
// if the write came after the guest closed.
func TestABreakOnlyAWriteIsToldOf(t *testing.T) {
	t.Parallel()
	for werr, broke := range map[error]bool{syscall.ECONNRESET: true, syscall.ETIMEDOUT: true, syscall.EPIPE: false} {
		c := &writeToldConn{werr: &net.OpError{Op: "write", Err: werr}, wrote: make(chan struct{})}
		err := relayConn(context.Background(), c, true,
			func() ([]byte, error) { return []byte("x"), nil }, func([]byte) error { return nil })
		if ge := (*guestBroke)(nil); errors.As(err, &ge) != broke || (broke && !errors.Is(err, werr)) || (!broke && err != nil) {
			t.Errorf("a write told of %v: the relay ended with %v", werr, err)
		}
	}
}

// guestPair is a TCP connection's two ends.
func guestPair(t *testing.T) (conn *net.TCPConn, guest net.Conn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if guest, err = l.Accept(); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = guest.Close() })
	return c.(*net.TCPConn), guest
}

// TestAClosedCallerIsAnEndThoughTheGuestsBytesAreUnread: closing a socket
// with bytes unread resets it, so the guest is sent the end before.
func TestAClosedCallerIsAnEndThoughTheGuestsBytesAreUnread(t *testing.T) {
	t.Parallel()
	conn, guest := guestPair(t)
	// The relay is held passing on the guest's first bytes, and leaves the
	// rest, more than it reads at once, on the socket.
	if _, err := guest.Write(make([]byte, 2*relayChunk)); err != nil {
		t.Fatal(err)
	}
	sending, release, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	sent := false
	go func() {
		ended <- relayConn(context.Background(), conn, true, func() ([]byte, error) {
			<-sending
			if sent {
				return nil, io.EOF
			}
			sent = true
			return []byte("all of it"), nil
		}, func([]byte) error {
			once.Do(func() { close(sending) })
			<-release
			return nil
		})
	}()
	if b, err := io.ReadAll(guest); err != nil || string(b) != "all of it" {
		t.Errorf("the guest read %q, then %v", b, err)
	}
	close(release)
	if err := <-ended; err != nil {
		t.Errorf("the relay ended with %v", err)
	}
}

// TestABrokenCallerResetsAGuestThatReadsNothing: a call that ends while a
// write to the guest is held up still resets the guest's connection.
func TestABrokenCallerResetsAGuestThatReadsNothing(t *testing.T) {
	t.Parallel()
	conn, guest := guestPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// More than the sockets' buffers hold, in one write.
	started := make(chan struct{})
	first := true
	go func() { <-started; cancel() }()
	err := relayConn(ctx, conn, true, func() ([]byte, error) {
		if !first {
			t.Error("the guest took it all")
			return nil, io.EOF
		}
		first = false
		close(started)
		return make([]byte, 64<<20), nil
	}, func([]byte) error { return nil })
	if err == nil {
		t.Error("the relay ended as if in good order")
	}
	if _, err := io.Copy(io.Discard, guest); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("the guest's connection ended with %v", err)
	}
}

// heldConn is a guest's connection that holds up reads and writes until
// its deadline is set, which deadline tells.
type heldConn struct {
	*net.TCPConn
	writing  chan struct{}
	deadline chan struct{}
	set      time.Time
	linger   bool
}

func (c *heldConn) Write([]byte) (int, error) {
	close(c.writing)
	<-c.deadline
	return 0, os.ErrDeadlineExceeded
}
func (c *heldConn) Read([]byte) (int, error)      { <-c.deadline; return 0, os.ErrDeadlineExceeded }
func (c *heldConn) SetDeadline(t time.Time) error { c.set = t; close(c.deadline); return nil }
func (c *heldConn) SetLinger(int) error           { c.linger = true; return nil }
func (c *heldConn) Close() error                  { return nil }

// TestABrokenCallerLeavesNoRelayThatDoesNotReset: without resets, a call
// that ends while the guest holds up a write is given heldWrite, and the
// guest's connection is not reset.
func TestABrokenCallerLeavesNoRelayThatDoesNotReset(t *testing.T) {
	t.Parallel()
	c := &heldConn{writing: make(chan struct{}), deadline: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-c.writing; cancel() }()
	before := time.Now()
	err := relayConn(ctx, c, false, func() ([]byte, error) { return []byte("x"), nil }, func([]byte) error { return nil })
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("the relay ended with %v", err)
	}
	if c.set.Before(before.Add(heldWrite)) || c.set.After(time.Now().Add(heldWrite)) || c.linger {
		t.Errorf("the write was given until %v, from %v; reset: %v", c.set, before, c.linger)
	}
}

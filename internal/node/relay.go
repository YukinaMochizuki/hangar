package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// sshPort is the port the platform's SSH reaches.
const sshPort = 22

// dialTimeout bounds connecting to a guest that does not answer.
const dialTimeout = 10 * time.Second

// heldWrite is how long a write a guest holds up outlasts a call whose end
// does not reset the guest's connection.
const heldWrite = 5 * time.Second

// relayChunk bounds what one response carries.
const relayChunk = 32 << 10

// SSH relays a connection to port 22 of a running machine's eth0, which the
// node picks, from its network's gateway, for as long as the call lasts.
func (s nodeService) SSH(ctx context.Context, stream *connect.BidiStream[nodev1.SSHRequest, nodev1.SSHResponse]) error {
	if s.a.cfg.Drivers == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("this node runs no machines"))
	}
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	uid := first.GetMachineUid()
	if uid == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first request names the machine"))
	}
	return s.a.relay(ctx, uid, sshPort, s.a.cfg.Drivers.Network.Dial, false,
		func() ([]byte, error) {
			req, err := stream.Receive()
			return req.GetData(), err
		},
		func(b []byte) error { return stream.Send(&nodev1.SSHResponse{Data: b}) })
}

// PortForward relays a connection to a TCP port of a running machine's
// eth0, which the node picks, from its network's gateway, for as long as
// the call lasts.
func (s nodeService) PortForward(ctx context.Context, stream *connect.BidiStream[nodev1.PortForwardRequest, nodev1.PortForwardResponse]) error {
	if s.a.cfg.Drivers == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("this node runs no machines"))
	}
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start.GetMachineUid() == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("the first request names the machine"))
	}
	port := start.GetPort()
	if port < 1 || port > 65535 {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("port %d is not 1 to 65535", port))
	}
	return s.a.relay(ctx, start.GetMachineUid(), uint16(port), s.a.cfg.Drivers.Network.DialAnyPort, true,
		func() ([]byte, error) {
			req, err := stream.Receive()
			return req.GetData(), err
		},
		func(b []byte) error { return stream.Send(&nodev1.PortForwardResponse{Data: b}) })
}

// dialFunc is a way the network driver dials a machine from its network's
// gateway: Dial, or DialAnyPort.
type dialFunc func(ctx context.Context, networkUID string, addr netip.AddrPort) (*net.TCPConn, error)

// relay connects by dial to port of the running machine uid's eth0 and
// relays bytes both ways, as relayConn does. A guest that answers nothing
// there is Unavailable, and one that breaks the connection Aborted.
func (a *Agent) relay(ctx context.Context, uid string, port uint16, dial dialFunc, resets bool, receive func() ([]byte, error), send func([]byte) error) error {
	vm, err := a.vmOf(ctx, uid)
	if err != nil {
		return connect.NewError(connect.CodeUnknown, err)
	}
	if vm == nil || vm.State != driver.VMRunning {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("machine %s's VM is not running", uid))
	}
	nic, err := a.eth0(ctx, uid)
	if err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	conn, err := dial(dctx, nic.NetworkUID, netip.AddrPortFrom(nic.Address.Addr(), port))
	cancel()
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("machine %s's port %d: %w", uid, port, err))
	}
	err = relayConn(ctx, conn, resets, receive, send)
	if broke := (*guestBroke)(nil); errors.As(err, &broke) {
		// Short, as a WebSocket's close reason is cut at 123 bytes.
		return connect.NewError(connect.CodeAborted, fmt.Errorf("port %d's connection broke: %w", port, broke.err))
	}
	return err
}

// guestBroke is a guest's connection ending other than by its closing it.
type guestBroke struct{ err error }

func (e *guestBroke) Error() string { return "the guest broke the connection: " + e.err.Error() }
func (e *guestBroke) Unwrap() error { return e.err }

// guestConn is what relayConn needs of a guest's *net.TCPConn.
type guestConn interface {
	net.Conn
	syscall.Conn
	CloseWrite() error
	SetLinger(sec int) error
}

// relayConn relays bytes between a guest and a caller until either ends,
// and closes conn. The caller closed in good order if receive ends with
// io.EOF, and else broke, which with resets resets the guest's connection.
// It fails with a *guestBroke if the guest's connection broke.
func relayConn(ctx context.Context, conn guestConn, resets bool, receive func() ([]byte, error), send func([]byte) error) error {
	var once sync.Once
	end := func(broke bool) {
		once.Do(func() {
			if broke && resets {
				_ = conn.SetLinger(0)
			}
			_ = conn.Close()
		})
	}
	defer end(false)
	// A write the guest holds up keeps receive from telling.
	defer context.AfterFunc(ctx, func() {
		if resets {
			end(true)
		} else {
			_ = conn.SetDeadline(time.Now().Add(heldWrite))
		}
	})()
	var closing atomic.Bool // the caller closed in good order
	var writeMu sync.Mutex  // held while writing to the guest
	var writeErr error
	go func() {
		for {
			b, err := receive()
			if errors.Is(err, io.EOF) {
				closing.Store(true)
				_ = conn.CloseWrite()
				awaitTaken(ctx, conn)
				end(ctx.Err() != nil)
				return
			}
			if err != nil {
				end(true)
				return
			}
			writeMu.Lock()
			_, err = conn.Write(b)
			writeErr = err
			writeMu.Unlock()
			if err != nil {
				return // the read below ends too
			}
		}
	}()
	buf := make([]byte, relayChunk)
	for {
		n, err := conn.Read(buf)
		if n > 0 && !closing.Load() {
			if serr := send(buf[:n]); serr != nil {
				end(true)
				return serr
			}
		}
		if errors.Is(err, io.EOF) {
			// The kernel tells of a break once: a write told of it leaves the
			// read an EOF. EPIPE is a write after the guest closed.
			end(false)
			writeMu.Lock()
			werr := writeErr
			writeMu.Unlock()
			if werr == nil || errors.Is(werr, net.ErrClosed) || errors.Is(werr, syscall.EPIPE) {
				return nil
			}
			err = werr
		}
		if err != nil {
			if ctx.Err() != nil {
				return connect.NewError(connect.CodeCanceled, ctx.Err())
			}
			if errors.Is(err, net.ErrClosed) {
				return nil // closed with the caller's side
			}
			// Without the addresses a net.OpError names.
			if errno := syscall.Errno(0); errors.As(err, &errno) {
				err = errno
			}
			return &guestBroke{err}
		}
	}
}

// awaitTaken waits until the guest's kernel has all that was written to
// conn and the end of it, or ctx or conn ends. Closing conn before, with
// bytes of the guest's unread, resets it and drops what is still unsent.
func awaitTaken(ctx context.Context, conn syscall.Conn) {
	rc, err := conn.SyscallConn()
	if err != nil {
		return
	}
	for wait := time.Millisecond; ; wait = min(2*wait, 100*time.Millisecond) {
		var unacked int
		var ierr error
		if err := rc.Control(func(fd uintptr) { unacked, ierr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ) }); err != nil || ierr != nil || unacked == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// eth0 is the machine's first interface on the host.
func (a *Agent) eth0(ctx context.Context, uid string) (driver.Interface, error) {
	ifaces, err := a.cfg.Drivers.Network.Interfaces(ctx)
	if err != nil {
		return driver.Interface{}, connect.NewError(connect.CodeUnknown, err)
	}
	for _, i := range ifaces {
		if i.MachineUID == uid && i.Name == "eth0" && i.Address.IsValid() {
			return i, nil
		}
	}
	return driver.Interface{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("machine %s has no eth0 on the host", uid))
}

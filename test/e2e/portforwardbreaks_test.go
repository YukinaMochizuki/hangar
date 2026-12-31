package e2e

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/apiserver/apiservertest"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/cli"
	"github.com/YukinaMochizuki/hangar/internal/execws"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// closes is how often a test repeats what a race could decide.
const closes = 5

// resetConn ends a TCP connection as a crash does.
func resetConn(c net.Conn) {
	_ = c.(*net.TCPConn).SetLinger(0)
	_ = c.Close()
}

// received is what one end read of a connection until it ended, err nil if
// in good order.
type received struct {
	data string
	err  error
}

// receiveInto is a guest that reads until its connection ends.
func receiveInto(got chan<- received) func(net.Conn) {
	return func(c net.Conn) {
		b, err := io.ReadAll(c)
		_ = c.Close()
		got <- received{string(b), err}
	}
}

// bounded is a context for one tunnel's reads and writes.
func bounded(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), testutil.Wait)
	t.Cleanup(cancel)
	return ctx
}

func wait(t *testing.T, got <-chan received) received {
	t.Helper()
	select {
	case r := <-got:
		return r
	case <-time.After(testutil.Wait):
		t.Fatal("the connection never ended")
		return received{}
	}
}

// readToEnd reads a tunnel until it closes: err is nil for a normal close.
func readToEnd(ctx context.Context, c *websocket.Conn) received {
	var got received
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			got.err = execws.ErrorOf(err)
			return got
		}
		got.data += string(b)
	}
}

// guestEnds serves a guest that sends "part" and then, once told, closes or
// resets its connection.
func guestEnds(reset bool, told <-chan struct{}) func(net.Conn) {
	return func(c net.Conn) {
		_, _ = io.WriteString(c, "part")
		<-told
		if reset {
			resetConn(c)
			return
		}
		_ = c.Close()
	}
}

// TestATunnelTellsAGuestsBreakFromItsEnd: a port forward's and an SSH
// tunnel's WebSocket closes normally once the guest closes its connection,
// and as aborted once the guest resets it.
func TestATunnelTellsAGuestsBreakFromItsEnd(t *testing.T) {
	t.Parallel()
	w, _ := sshWorld(t)
	w.applyVMOn("db")
	def, addr := w.networkUID("default"), w.vmAddrs("db")["default"]
	for _, tt := range []struct {
		name string
		port uint16
		open func() (*websocket.Conn, error)
	}{
		{"port forward", 5432, func() (*websocket.Conn, error) {
			return w.forwardTo(apiservertest.Root, registry.VirtualMachine, "db", 5432, "")
		}},
		{"ssh", 22, func() (*websocket.Conn, error) { return w.tunnel(apiservertest.Root, "db") }},
	} {
		for _, reset := range []bool{false, true} {
			told := make(chan struct{})
			w.host.ServeGuest(def, netip.AddrPortFrom(addr, tt.port), guestEnds(reset, told))
			ctx := bounded(t)
			c, err := tt.open()
			if err != nil {
				t.Fatal(err)
			}
			if _, b, err := c.Read(ctx); err != nil || string(b) != "part" {
				t.Fatalf("%s: read %q, %v", tt.name, b, err)
			}
			close(told)
			err = readToEnd(ctx, c).err
			if !reset && err != nil {
				t.Errorf("%s: the guest closed, and the tunnel ended with %v", tt.name, err)
			}
			if reset && (connect.CodeOf(err) != connect.CodeAborted || !strings.Contains(err.Error(), "connection reset by peer")) {
				t.Errorf("%s: the guest reset its connection, and the tunnel ended with %v", tt.name, err)
			}
		}
	}
}

// TestAGuestsBreakDuringAnUploadIsTold: a guest that resets its connection
// while the client sends ends the forward as aborted, whether the node's
// read or its write is told of the reset.
func TestAGuestsBreakDuringAnUploadIsTold(t *testing.T) {
	t.Parallel()
	w := newIdleWorld(t)
	w.startAgent()
	w.apply(container("api", "nginx"))
	w.waitReason("api", "Running")
	w.host.ServeGuest(w.networkUID("default"), netip.AddrPortFrom(w.ipv4Of("api"), 8080), func(c net.Conn) {
		_, _ = io.ReadFull(c, make([]byte, 1000))
		resetConn(c)
	})
	for range closes {
		ctx := bounded(t)
		c, err := w.forwardTo(apiservertest.Root, registry.Container, "api", 8080, "")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for c.Write(ctx, websocket.MessageBinary, make([]byte, 32<<10)) == nil {
			}
		}()
		if err := readToEnd(ctx, c).err; connect.CodeOf(err) != connect.CodeAborted {
			t.Fatalf("the forward ended with %v", err)
		}
	}
}

// TestAGuestTellsItsClientsBreakFromItsEnd: what a client sent before it
// closed a port forward in good order all reaches the guest, which then
// reads its end, though the guest is sending; a client that drops the
// forward, or closes it for another reason, has the guest's connection
// reset. An SSH tunnel's guest reads an end either way.
func TestAGuestTellsItsClientsBreakFromItsEnd(t *testing.T) {
	t.Parallel()
	w, _ := sshWorld(t)
	w.applyVMOn("db")
	def, addr := w.networkUID("default"), w.vmAddrs("db")["default"]
	got := make(chan received, 1)
	w.host.ServeGuest(def, netip.AddrPortFrom(addr, 5432), receiveInto(got))
	w.host.ServeGuest(def, netip.AddrPortFrom(addr, 22), receiveInto(got))
	forward := func() (*websocket.Conn, error) {
		return w.forwardTo(apiservertest.Root, registry.VirtualMachine, "db", 5432, "")
	}
	ssh := func() (*websocket.Conn, error) { return w.tunnel(apiservertest.Root, "db") }
	closing := func(code websocket.StatusCode) func(*websocket.Conn) {
		return func(c *websocket.Conn) { _ = c.Close(code, "") }
	}
	drop := func(c *websocket.Conn) { _ = c.CloseNow() }
	sent := strings.Repeat("x", 1000)
	for _, tt := range []struct {
		name   string
		open   func() (*websocket.Conn, error)
		end    func(*websocket.Conn)
		whole  bool
		resets bool
	}{
		{"a forward closed normally", forward, closing(websocket.StatusNormalClosure), true, false},
		{"a forward closed with no status", forward, closing(websocket.StatusNoStatusRcvd), true, false},
		{"a forward closed as going away", forward, closing(websocket.StatusGoingAway), false, true},
		{"a forward dropped", forward, drop, false, true},
		{"an SSH tunnel closed normally", ssh, closing(websocket.StatusNormalClosure), true, false},
		{"an SSH tunnel dropped", ssh, drop, false, false},
	} {
		for range closes {
			ctx := bounded(t)
			c, err := tt.open()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Write(ctx, websocket.MessageBinary, []byte(sent)); err != nil {
				t.Fatal(err)
			}
			tt.end(c)
			r := wait(t, got)
			if tt.whole && r.data != sent {
				t.Fatalf("%s: the guest got %d of %d bytes", tt.name, len(r.data), len(sent))
			}
			if reset := errors.Is(r.err, syscall.ECONNRESET); reset != tt.resets || (!reset && r.err != nil) {
				t.Fatalf("%s: the guest's connection ended with %v", tt.name, r.err)
			}
		}
	}

	// A guest that sends all along, and reads only once the client has
	// closed: more is on its way to it than its connection holds.
	big := strings.Repeat("x", 128<<10)
	var closed chan struct{}
	w.host.ServeGuest(def, netip.AddrPortFrom(addr, 5432), func(c net.Conn) {
		closed := closed
		// Less, with both ends sending, and loopback itself stalls.
		_ = c.(*net.TCPConn).SetReadBuffer(32 << 10)
		go func() {
			for {
				if _, err := c.Write(make([]byte, 4<<10)); err != nil {
					return
				}
			}
		}()
		<-closed
		receiveInto(got)(c)
	})
	for range closes {
		closed = make(chan struct{})
		ctx := bounded(t)
		c, err := forward()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Read(ctx); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(big); i += 32 << 10 {
			if err := c.Write(ctx, websocket.MessageBinary, []byte(big[i:i+32<<10])); err != nil {
				t.Fatal(err)
			}
		}
		_ = c.Close(websocket.StatusNormalClosure, "")
		close(closed)
		if r := wait(t, got); r.data != big || r.err != nil {
			t.Fatalf("a sending guest got %d of %d bytes, then %v", len(r.data), len(big), r.err)
		}
	}
}

// TestHangarPortForwardPassesOnABreak: hangar port-forward resets the local
// connection when the guest resets its own, and has the guest's reset when
// the local one is; one that ends in good order ends the other so. A port
// nothing answers at resets the local connection too.
func TestHangarPortForwardPassesOnABreak(t *testing.T) {
	t.Parallel()
	w := newIdleWorld(t)
	w.startAgent()
	w.apply(container("api", "nginx"))
	w.waitReason("api", "Running")
	guest := netip.AddrPortFrom(w.ipv4Of("api"), 8080)
	def := w.networkUID("default")

	config := t.TempDir() + "/config.yaml"
	env := func(k string) string {
		if k == "HANGAR_CONFIG" {
			return config
		}
		return os.Getenv(k)
	}
	run := func(ctx context.Context, args ...string) int {
		return cli.Run(ctx, args, cli.IO{In: strings.NewReader(""), Out: io.Discard, Err: io.Discard, Env: env}, cli.Options{})
	}
	if code := run(context.Background(), "config", "set-context", "dev", "--endpoint", w.env.URL, "--auth", "dev", "--user", apiservertest.Root, "--project", project, "--use"); code != 0 {
		t.Fatal("setting the context failed")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	local := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx, "port-forward", "container", "api", local+":8080")
	}()
	defer func() { cancel(); <-done }()
	dial := func() net.Conn {
		t.Helper()
		var c net.Conn
		testutil.Eventually(t, "the local port listens", func() bool {
			c, err = net.Dial("tcp", "127.0.0.1:"+local)
			return err == nil
		})
		_ = c.SetDeadline(time.Now().Add(testutil.Wait))
		return c
	}
	for _, reset := range []bool{false, true} {
		told := make(chan struct{})
		w.host.ServeGuest(def, guest, guestEnds(reset, told))
		c := dial()
		if _, err := io.ReadFull(c, make([]byte, len("part"))); err != nil {
			t.Fatal(err)
		}
		close(told)
		if _, err := io.ReadAll(c); errors.Is(err, syscall.ECONNRESET) != reset || (!reset && err != nil) {
			t.Errorf("the guest's reset %v: the local connection ended with %v", reset, err)
		}
		_ = c.Close()

		got := make(chan received, 1)
		w.host.ServeGuest(def, guest, func(c net.Conn) {
			_, _ = io.WriteString(c, "part")
			receiveInto(got)(c)
		})
		c = dial()
		if _, err := io.ReadFull(c, make([]byte, len("part"))); err != nil {
			t.Fatal(err)
		}
		if reset {
			resetConn(c)
		} else {
			_ = c.Close()
		}
		if r := wait(t, got); errors.Is(r.err, syscall.ECONNRESET) != reset || (!reset && r.err != nil) {
			t.Errorf("the local connection's reset %v: the guest's ended with %v", reset, r.err)
		}
	}

	w.host.ServeGuest(def, guest, nil)
	c := dial()
	if _, err := io.ReadAll(c); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("nothing answers at the port: the local connection ended with %v", err)
	}
	_ = c.Close()
}

// TestAnInterruptedPortForwardResetsItsConnections: hangar port-forward,
// interrupted, resets every local connection, also those that read little
// of what the guest sends, which hold up the command's writes.
func TestAnInterruptedPortForwardResetsItsConnections(t *testing.T) {
	t.Parallel()
	w := newIdleWorld(t)
	w.startAgent()
	w.apply(container("api", "nginx"))
	w.waitReason("api", "Running")
	w.host.ServeGuest(w.networkUID("default"), netip.AddrPortFrom(w.ipv4Of("api"), 8080), func(c net.Conn) {
		defer func() { _ = c.Close() }()
		for {
			if _, err := c.Write(make([]byte, 32<<10)); err != nil {
				return
			}
		}
	})
	self := hangarBinary(t)
	config := "HANGAR_CONFIG=" + t.TempDir() + "/config.yaml"
	command := func(args ...string) *exec.Cmd {
		c := exec.Command(self, args...)
		c.Env = append(os.Environ(), config)
		return c
	}
	if out, err := command("config", "set-context", "dev", "--endpoint", w.env.URL, "--auth", "dev", "--user", apiservertest.Root, "--project", project, "--use").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	local := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	forward := command("port-forward", "container", "api", local+":8080")
	if err := forward.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- forward.Wait() }()
	defer func() { _ = forward.Process.Kill() }()

	var held []net.Conn
	for range 10 {
		var c net.Conn
		testutil.Eventually(t, "the local port listens", func() bool {
			c, err = net.Dial("tcp", "127.0.0.1:"+local)
			return err == nil
		})
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(testutil.Wait))
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	if err := forward.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(testutil.Wait):
		t.Fatal("interrupted, the command did not end")
	}
	for _, c := range held {
		if _, err := io.Copy(io.Discard, c); !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("a local connection ended with %v", err)
		}
	}
}

// TestAnExecOnAVMWhoseSSHDResetsSaysItIsNotUp: a guest that ends the
// connection before the login without reading what it was sent, which
// resets it, has no sshd up yet, as one that closes it has.
func TestAnExecOnAVMWhoseSSHDResetsSaysItIsNotUp(t *testing.T) {
	t.Parallel()
	w, _ := sshWorld(t)
	w.applyVMOn("db")
	w.host.ServeGuest(w.networkUID("default"), netip.AddrPortFrom(w.vmAddrs("db")["default"], 22), func(c net.Conn) {
		_, _ = c.Read(make([]byte, 1))
		resetConn(c)
	})
	ctx := bounded(t)
	c, resp, err := websocket.Dial(ctx, w.env.URL+execws.Path(project, registry.VirtualMachine.Plural, "db"), &websocket.DialOptions{
		HTTPHeader: http.Header{auth.DevUserHeader: []string{apiservertest.Root}}, Subprotocols: []string{execws.Subprotocol},
	})
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	b, err := proto.Marshal(&computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_Start{Start: &computev1alpha1.MachineExecStart{Command: []string{"true"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageBinary, b); err != nil {
		t.Fatal(err)
	}
	if err := readToEnd(ctx, c).err; connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "SSH is not answering yet") {
		t.Errorf("the exec ended with %v", err)
	}
}

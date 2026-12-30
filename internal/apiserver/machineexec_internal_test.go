package apiserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"github.com/jonboulle/clockwork"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1/nodev1connect"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/execws"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
	"github.com/YukinaMochizuki/hangar/internal/tunnel"
)

// scriptedNode serves NodeService.Exec as a node would, running scripted
// programs named by the first argument: echo prints its arguments, fail
// fails the call as a VM that is not running does, flood writes output
// until it is stopped, and anything else echoes stdin, ends with stdin's
// close or a signal, records resizes, and runs on past the caller closing
// its side, as a node's process does.
type scriptedNode struct {
	nodev1connect.UnimplementedNodeServiceHandler
	starts  chan *nodev1.ExecStart
	resizes chan *nodev1.WindowSize
	// ended gets the context error of each call as it ends.
	ended   chan error
	flooded atomic.Int64
}

func newScriptedNode() *scriptedNode {
	return &scriptedNode{starts: make(chan *nodev1.ExecStart, 100), resizes: make(chan *nodev1.WindowSize, 100), ended: make(chan error, 100)}
}

func (n *scriptedNode) Exec(ctx context.Context, s *connect.BidiStream[nodev1.ExecRequest, nodev1.ExecResponse]) error {
	defer func() { n.ended <- ctx.Err() }()
	first, err := s.Receive()
	if err != nil {
		return err
	}
	start := first.GetStart()
	n.starts <- start
	exit := func(code, sig int32) error {
		if err := s.Send(&nodev1.ExecResponse{Message: &nodev1.ExecResponse_Exit{Exit: &nodev1.ExitStatus{Code: code, Signal: sig}}}); err != nil {
			return err
		}
		drain := func() {
			for {
				if _, err := s.Receive(); err != nil {
					return
				}
			}
		}
		drain()
		return nil
	}
	switch start.GetArgs()[0] {
	case "echo":
		if err := s.Send(&nodev1.ExecResponse{Message: &nodev1.ExecResponse_Stdout{Stdout: []byte(strings.Join(start.GetArgs()[1:], " "))}}); err != nil {
			return err
		}
		if err := s.Send(&nodev1.ExecResponse{Message: &nodev1.ExecResponse_Stderr{Stderr: []byte("to stderr")}}); err != nil {
			return err
		}
		return exit(3, 0)
	case "fail":
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("machine m1's VM is not running"))
	case "flood":
		// Random, as compression on the tunnel would make anything else
		// small on the wire.
		chunk := make([]byte, 64<<10)
		_, _ = rand.Read(chunk)
		for {
			if err := s.Send(&nodev1.ExecResponse{Message: &nodev1.ExecResponse_Stdout{Stdout: chunk}}); err != nil {
				return err
			}
			n.flooded.Add(int64(len(chunk)))
		}
	}
	for {
		req, err := s.Receive()
		if errors.Is(err, io.EOF) {
			// The apiserver's client may close its side as it cancels the
			// call; a node's process runs on until the reset ends it.
			<-ctx.Done()
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		switch m := req.GetMessage().(type) {
		case *nodev1.ExecRequest_Stdin:
			if err := s.Send(&nodev1.ExecResponse{Message: &nodev1.ExecResponse_Stdout{Stdout: m.Stdin}}); err != nil {
				return err
			}
		case *nodev1.ExecRequest_StdinClose:
			return exit(0, 0)
		case *nodev1.ExecRequest_Signal:
			return exit(128+m.Signal, m.Signal)
		case *nodev1.ExecRequest_Resize:
			n.resizes <- m.Resize
		}
	}
}

// execWorld is an apiserver with alice's container api running on node
// n1, whose agent is node.
type execWorld struct {
	s    *Server
	url  string
	node *scriptedNode
	log  *syncBuffer
	// wire is the connection hc makes to url.
	wire *testutil.Wire
	hc   *http.Client
	// uid is the machine's.
	uid string
	// agents stop, by node, the agent connectNodeAs runs for it.
	agents map[string]func()
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// readerRole reads containers and their logs, and nothing more.
const readerRole = "test.reader"

func newExecWorld(t *testing.T, configure func(*Config)) *execWorld {
	t.Helper()
	w := &execWorld{node: newScriptedNode(), log: &syncBuffer{}, wire: &testutil.Wire{}}
	s, system, user := runningWith(t, func(c *Config) {
		c.Nodes = []string{"n1"}
		c.ExtraRoles = map[string]authz.Role{readerRole: authz.NewRole(authz.TenantLevel,
			authz.Permission(registry.Container, authz.Get), authz.MachineLogs)}
		c.Logger = slog.New(slog.NewJSONHandler(w.log, nil))
		if configure != nil {
			configure(c)
		}
	})
	w.s = s
	addMember(t, s, "bob@example.com")
	addMember(t, s, "carol@example.com")
	for _, rb := range []*iamv1alpha1.RoleBinding{
		binding("reader-carol", "carol@example.com", readerRole, &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Tenant{Tenant: "acme"}}),
	} {
		if _, err := s.backend(registry.RoleBinding).Apply(system, rb); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.backend(registry.Container).Apply(user, &computev1alpha1.Container{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: "api"},
		Spec:     &computev1alpha1.ContainerSpec{Image: "nginx"},
	}); err != nil {
		t.Fatal(err)
	}
	c, err := s.backend(registry.Container).Get(user, resource.Key{Project: "web", Name: "api"})
	if err != nil {
		t.Fatal(err)
	}
	m := machine(machineName("api"), "n1")
	m.Metadata.OwnerReferences = []*metav1.OwnerReference{{
		ApiVersion: "compute.hangarlab.cloud/v1alpha1", Kind: "Container", Name: "api",
		Uid: c.(*computev1alpha1.Container).GetMetadata().GetUid(), Controller: true,
	}}
	applied, err := s.backend(registry.Machine).Apply(system, m)
	if err != nil {
		t.Fatal(err)
	}
	w.uid = applied.Object.(*computev1alpha1.Machine).GetMetadata().GetUid()
	reportMachine(t, s, system, applied.Object.(*computev1alpha1.Machine), computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, 1)

	srv := httptest.NewUnstartedServer(s.Handler(auth.Chain{auth.Dev{}}))
	srv.Listener = w.wire.Listener(srv.Listener)
	srv.Start()
	t.Cleanup(srv.Close)
	transport := &http.Transport{DialContext: w.wire.Dial}
	t.Cleanup(transport.CloseIdleConnections)
	w.hc = &http.Client{Transport: transport}
	w.url = srv.URL
	return w
}

func binding(name, user, role string, scope *iamv1alpha1.BindingScope) *iamv1alpha1.RoleBinding {
	return &iamv1alpha1.RoleBinding{
		Metadata: &metav1.ObjectMeta{Name: name},
		Spec: &iamv1alpha1.RoleBindingSpec{
			Subject: &iamv1alpha1.Subject{Subject: &iamv1alpha1.Subject_User{User: user}},
			Role:    role, Scope: scope,
		},
	}
}

// connectNode opens n1's tunnel, serving the scripted node, until the test
// ends.
func (w *execWorld) connectNode(t *testing.T) {
	t.Helper()
	w.connectNodeServing(t, w.node)
}

// connectNodeServing is connectNode with n1 served by h.
func (w *execWorld) connectNodeServing(t *testing.T, h nodev1connect.NodeServiceHandler) {
	t.Helper()
	w.connectNodeAs(t, "n1", h)
}

// connectNodeAs connects node, serving h, through its tunnel, in place of
// what served it before, and returns once the apiserver calls h. The
// node's agent before is stopped first: left running, it dials again as
// its tunnel is replaced, after a backoff, and takes the node back.
func (w *execWorld) connectNodeAs(t *testing.T, node string, h nodev1connect.NodeServiceHandler) {
	t.Helper()
	if stop := w.agents[node]; stop != nil {
		stop()
	}
	// The stopped agent's tunnel may still be the node's until the hub
	// sees it drop: the new one is any other.
	before, _ := w.s.tunnels.Node(node)
	sock := listen(t, w.s, auth.Chain{auth.PeerCred{NodeUIDs: []uint32{uint32(os.Getuid())}, NodeName: node}})
	mux := http.NewServeMux()
	mux.Handle(nodev1connect.NewNodeServiceHandler(h))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&tunnel.Agent{Dial: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}, Handler: mux}).Run(ctx)
	}()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	if w.agents == nil {
		w.agents = map[string]func(){}
	}
	w.agents[node] = stop
	testutil.EventuallyWithin(t, 5*time.Second, node+"'s new tunnel open", func() (bool, string) {
		tun, err := w.s.tunnels.Node(node)
		return err == nil && tun != before, fmt.Sprint(err)
	})
}

// dial opens an exec as user, failing as the server refuses it.
func (w *execWorld) dial(t *testing.T, user, name string) (*websocket.Conn, error) {
	t.Helper()
	c, resp, err := websocket.Dial(t.Context(), w.url+execws.Path("web", "containers", name), &websocket.DialOptions{
		HTTPClient:   w.hc,
		HTTPHeader:   http.Header{auth.DevUserHeader: []string{user}},
		Subprotocols: []string{execws.Subprotocol},
	})
	if err != nil {
		if resp == nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, execws.ReadError(resp)
		}
		return nil, err
	}
	c.SetReadLimit(execws.MaxMessage)
	t.Cleanup(func() { _ = c.CloseNow() })
	return c, nil
}

func send(t *testing.T, c *websocket.Conn, req *computev1alpha1.MachineExecRequest) {
	t.Helper()
	b, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(t.Context(), websocket.MessageBinary, b); err != nil {
		t.Fatal(err)
	}
}

func startReq(start *computev1alpha1.MachineExecStart) *computev1alpha1.MachineExecRequest {
	return &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_Start{Start: start}}
}

type wsResult struct {
	stdout, stderr string
	exit           *computev1alpha1.MachineExecExit
	// err is what the WebSocket closed with: nil for a normal closure.
	err error
}

// String is the result as a failure prints it, the error by its text.
func (r wsResult) String() string {
	return fmt.Sprintf("{stdout:%q stderr:%q exit:%v err:%v}", r.stdout, r.stderr, r.exit, r.err)
}

// readAll reads an exec to its close, within 10 s.
func readAll(t *testing.T, c *websocket.Conn) (r wsResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var out, errb strings.Builder
	defer func() { r.stdout, r.stderr = out.String(), errb.String() }()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatal("the exec did not end")
			}
			r.err = execws.ErrorOf(err)
			return r
		}
		res := &computev1alpha1.MachineExecResponse{}
		if err := proto.Unmarshal(b, res); err != nil {
			t.Fatal(err)
		}
		switch m := res.GetMessage().(type) {
		case *computev1alpha1.MachineExecResponse_Stdout:
			out.Write(m.Stdout)
		case *computev1alpha1.MachineExecResponse_Stderr:
			errb.Write(m.Stderr)
		case *computev1alpha1.MachineExecResponse_Exit:
			r.exit = m.Exit
		}
	}
}

func (n *scriptedNode) waitEnded(t *testing.T) error {
	t.Helper()
	select {
	case err := <-n.ended:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the node's call did not end")
		return nil
	}
}

func TestAnExecRelaysAProcess(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, nil)
	w.connectNode(t)
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{
		Command: []string{"echo", "hello", "there"}, Env: []*computev1alpha1.EnvVar{{Name: "A", Value: "b=c"}},
		User: "1000", WorkingDir: "/srv", Tty: true, Size: &computev1alpha1.MachineExecWindowSize{Rows: 24, Cols: 80},
	}))
	r := readAll(t, c)
	if r.err != nil || r.stdout != "hello there" || r.stderr != "to stderr" || r.exit.GetCode() != 3 {
		t.Errorf("%+v", r)
	}
	start := <-w.node.starts
	want := &nodev1.ExecStart{
		MachineUid: w.uid, Args: []string{"echo", "hello", "there"}, Env: []string{"A=b=c"},
		User: "1000", WorkingDir: "/srv", Tty: true, Size: &nodev1.WindowSize{Rows: 24, Cols: 80},
	}
	if !proto.Equal(start, want) {
		t.Errorf("the node was asked %v, want %v", start, want)
	}
	// Ended, by the close of this side or the reset that follows it.
	_ = w.node.waitEnded(t)
	started := w.auditLine(t, "exec started")
	wantFields(t, started, map[string]any{
		"principal": "user:alice@example.com", "project": "web", "kind": "Container", "name": "api", "machine": w.uid,
		"argv": []any{"echo", "hello", "there"}, "tty": true, "stdin": false, "user": "1000", "workdir": "/srv",
		"env_names": []any{"A"},
	})
	ended := w.auditLine(t, "exec ended")
	wantFields(t, ended, map[string]any{"principal": "user:alice@example.com", "machine": w.uid, "exit_code": float64(3), "signal": float64(0)})
	if _, ok := ended["duration"]; !ok {
		t.Errorf("the end line has no duration: %v", ended)
	}
	// Never what the process wrote, nor the environment's values.
	if strings.Contains(w.log.String(), "to stderr") || strings.Contains(w.log.String(), "b=c") {
		t.Errorf("the log holds output or an environment's value:\n%s", w.log.String())
	}
}

// auditLine waits for the first log line of msg and returns its fields.
func (w *execWorld) auditLine(t *testing.T, msg string) map[string]any {
	t.Helper()
	var found map[string]any
	testutil.EventuallyWithin(t, 5*time.Second, fmt.Sprintf("a %q line", msg), func() (bool, string) {
		log := w.log.String()
		for line := range strings.Lines(log) {
			var fields map[string]any
			if json.Unmarshal([]byte(line), &fields) == nil && fields["msg"] == msg {
				found = fields
				return true, ""
			}
		}
		return false, "\n" + log
	})
	return found
}

// auditLines returns the fields of every log line of msg so far.
func (w *execWorld) auditLines(msg string) []map[string]any {
	var out []map[string]any
	for line := range strings.Lines(w.log.String()) {
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) == nil && fields["msg"] == msg {
			out = append(out, fields)
		}
	}
	return out
}

func wantFields(t *testing.T, got, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if !reflect.DeepEqual(got[k], v) {
			t.Errorf("%s is %#v, want %#v, in %v", k, got[k], v, got)
		}
	}
}

// TestEveryRefusedExecIsLogged: an exec refused, before the upgrade or
// before its process starts, is logged with who asked, for what, and the
// code it was refused with.
func TestEveryRefusedExecIsLogged(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, func(c *Config) { c.DefaultMachineCalls = 1; c.ExecStart = 200 * time.Millisecond })
	w.connectNode(t)
	_, _ = w.dial(t, "carol@example.com", "api")
	_, _ = w.dial(t, "", "api")
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.dial(t, "alice@example.com", "api") // over the cap: c holds the one call
	readAll(t, c)                                // no start comes
	// The exec closes before its refusal is logged: the next one waits for
	// it, so the lines come in the order below.
	testutil.Eventually(t, "the exec with no start logged", func() (bool, string) {
		n := len(w.auditLines("exec refused"))
		return n >= 4, fmt.Sprintf("%d refusals logged", n)
	})
	system := auth.WithPrincipal(t.Context(), auth.SystemPrincipal)
	m, err := w.s.backend(registry.Machine).Get(system, resource.Key{Project: "web", Name: machineName("api")})
	if err != nil {
		t.Fatal(err)
	}
	reportMachine(t, w.s, system, m.(*computev1alpha1.Machine), computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, 1)
	_, _ = w.dial(t, "alice@example.com", "api")
	want := []map[string]any{
		{"principal": "user:carol@example.com", "plural": "containers", "name": "api", "code": "permission_denied"},
		{"principal": "", "plural": "containers", "name": "api", "code": "unauthenticated"},
		{"principal": "user:alice@example.com", "plural": "containers", "name": "api", "code": "resource_exhausted"},
		{"principal": "user:alice@example.com", "plural": "containers", "name": "api", "code": "invalid_argument"},
		{"principal": "user:alice@example.com", "plural": "containers", "name": "api", "code": "failed_precondition"},
	}
	var got []map[string]any
	testutil.EventuallyWithin(t, 5*time.Second, fmt.Sprintf("%d refusals logged", len(want)), func() (bool, string) {
		got = w.auditLines("exec refused")
		return len(got) >= len(want), fmt.Sprintf("%d in:\n%s", len(got), w.log.String())
	})
	for i := range want {
		wantFields(t, got[i], want[i])
	}
	if lines := w.auditLines("exec started"); len(lines) != 0 {
		t.Errorf("refused execs logged as started: %v", lines)
	}
}

func TestAnExecCarriesStdinResizesAndSignals(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, nil)
	w.connectNode(t)
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"cat"}, Stdin: true}))
	send(t, c, &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_Stdin{Stdin: []byte("secret input")}})
	send(t, c, &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_StdinClose{StdinClose: &computev1alpha1.MachineExecStdinClose{}}})
	if r := readAll(t, c); r.err != nil || r.stdout != "secret input" || r.exit.GetCode() != 0 {
		t.Errorf("stdin: %+v", r)
	}
	if strings.Contains(w.log.String(), "secret") {
		t.Errorf("the log holds stdin: %s", w.log.String())
	}

	c, err = w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"cat"}, Tty: true}))
	send(t, c, &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_Resize{Resize: &computev1alpha1.MachineExecWindowSize{Rows: 30, Cols: 100}}})
	select {
	case size := <-w.node.resizes:
		if size.GetRows() != 30 || size.GetCols() != 100 {
			t.Errorf("resized to %v", size)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the resize never reached the node")
	}
	send(t, c, &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_Signal{Signal: 2}})
	if r := readAll(t, c); r.err != nil || r.exit.GetCode() != 130 || r.exit.GetSignal() != 2 {
		t.Errorf("signal: %+v", r)
	}

	// Stdin to an exec started without it ends the exec.
	c, err = w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"cat"}}))
	send(t, c, &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_Stdin{Stdin: []byte("x")}})
	wantCodeOf(t, readAll(t, c).err, connect.CodeInvalidArgument, "stdin without asking for it")
}

// TestAnExecIsAuthorizedBeforeAnythingIsTold: a caller who may not exec
// learns nothing of the container, whether it exists included, and no
// node is called for them.
func TestAnExecIsAuthorizedBeforeAnythingIsTold(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, nil)
	w.connectNode(t)
	for _, tc := range []struct {
		what, user, name string
		code             connect.Code
	}{
		{"one who may get and read logs, not exec", "carol@example.com", "api", connect.CodePermissionDenied},
		{"another tenant's member", "bob@example.com", "api", connect.CodePermissionDenied},
		{"another tenant's member, of a container that is not there", "bob@example.com", "nope", connect.CodePermissionDenied},
		{"one who may not exec, of a container that is not there", "carol@example.com", "nope", connect.CodePermissionDenied},
		{"no one", "", "api", connect.CodeUnauthenticated},
		{"the owner, of a container that is not there", "alice@example.com", "nope", connect.CodeNotFound},
	} {
		_, err := w.dial(t, tc.user, tc.name)
		wantCodeOf(t, err, tc.code, tc.what)
		if err != nil && (strings.Contains(err.Error(), "n1") || strings.Contains(err.Error(), w.uid)) {
			t.Errorf("%s: told %v", tc.what, err)
		}
	}
	// Carol may read the logs she is denied exec on.
	if _, err := w.s.backend(registry.Container).Get(auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.User, ID: "carol@example.com"}),
		resource.Key{Project: "web", Name: "api"}); err != nil {
		t.Errorf("carol getting the container: %v", err)
	}
	select {
	case start := <-w.node.starts:
		t.Errorf("the node was called: %v", start)
	default:
	}
}

func TestAnExecIsRefusedBeforeTheUpgrade(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, func(c *Config) { c.DefaultMachineCalls = 1 })
	// No node yet.
	_, err := w.dial(t, "alice@example.com", "api")
	wantCodeOf(t, err, connect.CodeUnavailable, "a node not connected")

	w.connectNode(t)
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"cat"}}))
	<-w.node.starts
	_, err = w.dial(t, "alice@example.com", "api")
	wantCodeOf(t, err, connect.CodeResourceExhausted, "a second exec over the cap")
	_ = c.CloseNow()
	_ = w.node.waitEnded(t)

	// Not running.
	system := auth.WithPrincipal(t.Context(), auth.SystemPrincipal)
	m, err := w.s.backend(registry.Machine).Get(system, resource.Key{Project: "web", Name: machineName("api")})
	if err != nil {
		t.Fatal(err)
	}
	reportMachine(t, w.s, system, m.(*computev1alpha1.Machine), computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, 1)
	_, err = w.dial(t, "alice@example.com", "api")
	wantCodeOf(t, err, connect.CodeFailedPrecondition, "a container not running")
	if err != nil && !strings.Contains(err.Error(), "not running") {
		t.Errorf("not running: %v", err)
	}

	// No subprotocol.
	reportMachine(t, w.s, system, m.(*computev1alpha1.Machine), computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, 1)
	_, resp, err := websocket.Dial(t.Context(), w.url+execws.Path("web", "containers", "api"), &websocket.DialOptions{
		HTTPHeader: http.Header{auth.DevUserHeader: []string{"alice@example.com"}},
	})
	if err == nil || resp == nil {
		t.Fatalf("an exec without the subprotocol: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	wantCodeOf(t, execws.ReadError(resp), connect.CodeInvalidArgument, "an exec without the subprotocol")
}

func TestAnExecFailsAfterTheUpgradeWithItsCode(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, func(c *Config) { c.ExecStart = 200 * time.Millisecond })
	w.connectNode(t)
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"fail"}}))
	r := readAll(t, c)
	wantCodeOf(t, r.err, connect.CodeFailedPrecondition, "the node failing the exec")
	if r.err != nil && !strings.Contains(r.err.Error(), "not running") {
		t.Errorf("the node's failure: %v", r.err)
	}

	c, err = w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	wantCodeOf(t, readAll(t, c).err, connect.CodeInvalidArgument, "no start")

	c, err = w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{}))
	wantCodeOf(t, readAll(t, c).err, connect.CodeInvalidArgument, "no command")
}

// execPeriod and execSilence are the timing of the execs whose clock a
// test drives: the server writes an empty message a period, and ends the
// exec after execSilent periods with nothing from the client. A few times
// that stays clear of the streams' rechecks, every 30 s on the same clock.
const (
	execPeriod  = 100 * time.Millisecond
	execSilence = time.Second
	execSilent  = int((execPeriod + execSilence) / execPeriod)
)

func onExecPeriods(c *Config) { c.ExecPing, c.ExecPong = execPeriod, execSilence }

// TestAClientGoingAwayEndsTheNodesCall: the node's call, and with it the
// process, ends with the client, whether it closes, drops, or falls
// silent.
func TestAClientGoingAwayEndsTheNodesCall(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, onExecPeriods)
	w.connectNode(t)
	for _, end := range []func(c *websocket.Conn){
		func(c *websocket.Conn) { _ = c.CloseNow() },
		func(c *websocket.Conn) { _ = c.Close(websocket.StatusNormalClosure, "") },
		func(*websocket.Conn) { w.passUntilEnded(t) },
	} {
		c, err := w.dial(t, "alice@example.com", "api")
		if err != nil {
			t.Fatal(err)
		}
		send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"cat"}, Stdin: true}))
		<-w.node.starts
		end(c)
		if err := w.node.waitEnded(t); !errors.Is(err, context.Canceled) {
			t.Errorf("the node's call ended with %v, want cancelled", err)
		}
	}
	var ended []map[string]any
	testutil.Eventually(t, "the three execs' ends logged", func() bool {
		ended = w.auditLines("exec ended")
		return len(ended) >= 3
	})
	for _, line := range ended {
		wantFields(t, line, map[string]any{"code": "canceled", "error": errClientGone.Error()})
	}
}

// passUntilEnded passes the exec's periods until the node's call has ended.
func (w *execWorld) passUntilEnded(t *testing.T) {
	t.Helper()
	testutil.Eventually(t, "the node's call ended", func() bool {
		fakeClock(w.s).Advance(execPeriod)
		return len(w.node.ended) > 0
	})
}

// execClient reads an exec's output, handing on the server's empty
// messages.
type execClient struct {
	c *websocket.Conn
	// kept gets each empty message, and err why reading ended.
	kept chan struct{}
	err  chan error
}

func readExecOf(c *websocket.Conn) *execClient {
	r := &execClient{c: c, kept: make(chan struct{}, 100), err: make(chan error, 1)}
	go func() {
		for {
			_, b, err := c.Read(context.Background())
			if err != nil {
				r.err <- err
				return
			}
			if len(b) == 0 {
				r.kept <- struct{}{}
			}
		}
	}()
	return r
}

// period passes one of the exec's periods, and returns once the server has
// judged by it whether r's client is there, failing the test if it took it
// to be gone. The server writes its empty message after that.
func (w *execWorld) period(t *testing.T, r *execClient) {
	t.Helper()
	fakeClock(w.s).Advance(execPeriod)
	select {
	case <-r.kept:
	case err := <-w.node.ended:
		t.Fatalf("the node's call ended with %v while the client was there", err)
	case err := <-r.err:
		t.Fatalf("the exec ended for the client: %v", err)
	case <-time.After(testutil.Wait):
		t.Fatal("no empty message came for a period")
	}
}

// TestAClientThatSendsEmptyMessagesStays: a client that sends nothing but
// an empty message a period, as one whose reader is held up still does,
// stays.
func TestAClientThatSendsEmptyMessagesStays(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, onExecPeriods)
	w.connectNode(t)
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"cat"}, Stdin: true}))
	<-w.node.starts
	r := readExecOf(c)
	for range 3 * execSilent {
		if err := c.Write(t.Context(), websocket.MessageBinary, nil); err != nil {
			t.Fatal(err)
		}
		testutil.Eventually(t, "the client's message taken", w.wire.ServerTook)
		w.period(t, r)
	}
	send(t, c, &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_StdinClose{StdinClose: &computev1alpha1.MachineExecStdinClose{}}})
	select {
	case err := <-r.err:
		if execws.ErrorOf(err) != nil {
			t.Errorf("the exec ended with %v", err)
		}
	case <-time.After(testutil.Wait):
		t.Error("the exec did not end with its process")
	}
}

// TestAClientThatStopsReadingHoldsUpItsNode: output a client does not read
// is not kept by the apiserver; it holds up the node's call, which stops
// sending.
func TestAClientThatStopsReadingHoldsUpItsNode(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, nil)
	w.connectNode(t)
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"flood"}}))
	var last int64
	since := time.Now()
	testutil.Eventually(t, "the node's output stalled", func() (bool, string) {
		if n := w.node.flooded.Load(); n != last {
			last, since = n, time.Now()
		}
		return last > 0 && time.Since(since) >= 500*time.Millisecond, fmt.Sprintf("%d bytes", last)
	})
	// The stream's window, the WebSocket's buffers and the sockets' on
	// loopback; the apiserver holds a message at a time.
	if last > 32<<20 {
		t.Errorf("the node got %d bytes out to a client reading nothing", last)
	}
	_ = c.CloseNow()
	_ = w.node.waitEnded(t)
}

// TestExecsLeaveNothingRunning: execs that end every way leave no
// goroutine in the apiserver. Serial: it counts the whole process's
// goroutines, which parallel tests would move.
func TestExecsLeaveNothingRunning(t *testing.T) {
	w := newExecWorld(t, nil)
	w.connectNode(t)
	once := func(i int) {
		c, err := w.dial(t, "alice@example.com", "api")
		if err != nil {
			t.Fatal(err)
		}
		switch i % 3 {
		case 0:
			send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"echo"}}))
			readAll(t, c)
		case 1:
			send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"cat"}}))
			<-w.node.starts
			_ = c.CloseNow()
		case 2:
			send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"fail"}}))
			readAll(t, c)
		}
		_ = w.node.waitEnded(t)
		select {
		case <-w.node.starts:
		default:
		}
	}
	once(0)
	before := runtime.NumGoroutine()
	for i := range 30 {
		once(i)
	}
	testutil.Eventually(t, "the goroutines of 30 execs gone", func() (bool, string) {
		if n := runtime.NumGoroutine(); n > before+5 {
			buf := make([]byte, 1<<20)
			return false, fmt.Sprintf("%d goroutines, %d before:\n%s", n, before, buf[:runtime.Stack(buf, true)])
		}
		return true, ""
	})
	// The last exec's handler may still be closing its WebSocket.
	calls := func() int {
		w.s.nodeCalls.mu.Lock()
		defer w.s.nodeCalls.mu.Unlock()
		return w.s.nodeCalls.perNode["n1"]
	}
	testutil.Eventually(t, "no call to n1 counted", func() (bool, string) {
		n := calls()
		return n == 0, fmt.Sprintf("%d calls", n)
	})
}

// heldStream is a node's call whose process takes stdin only as took is
// read.
type heldStream struct{ took chan *nodev1.ExecRequest }

func (h heldStream) Send(req *nodev1.ExecRequest) error { h.took <- req; return nil }
func (h heldStream) CloseRequest() error                { return nil }

// TestAClientWhoseStdinIsBackedUpStays: a client sending stdin a process
// does not read is held up, not taken to be gone, though the apiserver's
// reader, held up too, takes in nothing it sends. Once it has gone, the
// next empty message finds that out.
func TestAClientWhoseStdinIsBackedUpStays(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		live := execws.NewLiveness(clockwork.NewRealClock(), DefaultExecPing, DefaultExecPong)
		client, server := testutil.WebSocketPipe(t, &websocket.DialOptions{}, &websocket.AcceptOptions{OnPingReceived: live.OnPing, OnPongReceived: live.OnPong})
		server.SetReadLimit(execws.MaxMessage)
		stream := heldStream{make(chan *nodev1.ExecRequest)}
		ctx, cancel := context.WithCancel(t.Context())
		ended := make(chan error, 2)
		go func() { ended <- live.Run(ctx, server) }()
		go func() {
			ended <- relayInput(ctx, context.WithoutCancel(ctx), server, &nodeSender{stream: stream, live: live}, true)
		}()
		readExecOf(client)
		chunk, _ := proto.Marshal(&computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_Stdin{Stdin: make([]byte, 32<<10)}})
		go func() {
			for client.Write(context.Background(), websocket.MessageBinary, chunk) == nil {
			}
		}()
		stays := func() {
			t.Helper()
			time.Sleep(10 * time.Minute) //nolint:forbidigo // virtual time
			select {
			case err := <-ended:
				t.Fatalf("the exec ended with %v while the client was there", err)
			default:
			}
		}
		stays()
		if got := len((<-stream.took).GetStdin()); got != 32<<10 {
			t.Errorf("the process took %d bytes of stdin", got)
		}
		stays()

		_ = client.CloseNow()
		time.Sleep(DefaultExecPing) //nolint:forbidigo // virtual time
		synctest.Wait()
		select {
		case err := <-ended:
			if err == nil {
				t.Error("the exec ended without saying why")
			}
		default:
			t.Error("the exec did not end with its client")
		}
		cancel()
		_ = server.CloseNow()
		<-stream.took
	})
}

// TestAClientReadingSlowlyStays: a client that takes a flood of output only
// as the periods pass, and sends nothing, is held up, not taken to be gone.
func TestAClientReadingSlowlyStays(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, onExecPeriods)
	w.connectNode(t)
	c, err := w.dial(t, "alice@example.com", "api")
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, startReq(&computev1alpha1.MachineExecStart{Command: []string{"flood"}}))
	for range 3 * execSilent {
		fakeClock(w.s).Advance(execPeriod)
		ctx, cancel := context.WithTimeout(t.Context(), testutil.Wait)
		// Output after the period's empty message is of the next period, so
		// that one is not silent, however slowly the node sends.
		for empty, output := false, false; !output; {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("the exec ended for the client: %v", err)
			}
			empty, output = empty || len(b) == 0, empty && len(b) > 0
		}
		cancel()
	}
	_ = c.CloseNow()
	_ = w.node.waitEnded(t)
}

// TestACrossOriginExecIsRefused: a browser on another site cannot open an
// exec with the cookies it holds for this one; a same-origin page and a
// client sending no Origin can.
func TestACrossOriginExecIsRefused(t *testing.T) {
	t.Parallel()
	w := newExecWorld(t, nil)
	w.connectNode(t)
	for _, tc := range []struct {
		origin string
		status int
	}{
		{"https://evil.example", http.StatusForbidden},
		{w.url, http.StatusSwitchingProtocols},
		{"", http.StatusSwitchingProtocols},
	} {
		h := http.Header{auth.DevUserHeader: []string{"alice@example.com"}}
		if tc.origin != "" {
			h.Set("Origin", tc.origin)
		}
		c, resp, err := websocket.Dial(t.Context(), w.url+execws.Path("web", "containers", "api"), &websocket.DialOptions{
			HTTPHeader: h, Subprotocols: []string{execws.Subprotocol},
		})
		if resp == nil {
			t.Fatalf("Origin %q: %v", tc.origin, err)
		}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		if resp.StatusCode != tc.status {
			t.Errorf("Origin %q: %s, %v; want %d", tc.origin, resp.Status, err, tc.status)
		}
		if c != nil {
			_ = c.CloseNow()
		}
	}
	refused := w.auditLines("exec refused")
	if len(refused) == 0 || refused[0]["code"] != "permission_denied" {
		t.Errorf("the cross-origin exec logged as %v", refused)
	}
}

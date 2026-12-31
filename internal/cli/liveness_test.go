package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/cli"
	"github.com/YukinaMochizuki/hangar/internal/consolews"
	"github.com/YukinaMochizuki/hangar/internal/execws"
	"github.com/YukinaMochizuki/hangar/internal/sshws"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// heldUp is how long the tests here hold data up: many times the silence
// that hangar takes for the server being gone.
const heldUp = 10 * time.Minute

// slowWriter is an output that takes heldUp over each write.
type slowWriter struct{ bytes.Buffer }

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(heldUp) //nolint:forbidigo // virtual time
	return w.Buffer.Write(p)
}

// TestDataHeldUpIsNotASilentServer: hangar stays with a server it hears
// nothing from while data is held up, on its way to the server or to
// hangar's own output, and the data gets there.
func TestDataHeldUpIsNotASilentServer(t *testing.T) {
	const data = "some data"
	exit, err := proto.Marshal(&computev1alpha1.MachineExecResponse{Message: &computev1alpha1.MachineExecResponse_Exit{Exit: &computev1alpha1.MachineExecExit{}}})
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := proto.Marshal(&computev1alpha1.MachineExecResponse{Message: &computev1alpha1.MachineExecResponse_Stdout{Stdout: []byte(data)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name  string
		args  []string
		stdin string
		out   string
		// serve is the server's side, which closes c normally as it returns.
		serve func(t *testing.T, c *websocket.Conn)
	}{
		{"an exec's stdin", []string{"exec", "-i", "ct", "api", "--", "cat"}, data, "", func(t *testing.T, c *websocket.Conn) {
			_ = readExecRequest(t, c) // the start
			time.Sleep(heldUp)        //nolint:forbidigo // virtual time
			var got []byte
			for {
				req := readExecRequest(t, c)
				got = append(got, req.GetStdin()...)
				if req.GetStdinClose() != nil {
					break
				}
			}
			if string(got) != data {
				t.Errorf("the server got stdin %q, want %q", got, data)
			}
			write(t, c, exit)
		}},
		{"an exec's output", []string{"exec", "ct", "api", "--", "out"}, "", data, func(t *testing.T, c *websocket.Conn) {
			_ = readExecRequest(t, c) // the start
			write(t, c, stdout)
			drain(c)
			time.Sleep(heldUp) //nolint:forbidigo // virtual time
			write(t, c, exit)
		}},
		{"a tunnel's output", []string{"ssh-proxy", "vm", "web"}, "", data, func(t *testing.T, c *websocket.Conn) {
			write(t, c, []byte(data))
			drain(c)
			time.Sleep(heldUp) //nolint:forbidigo // virtual time
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out slowWriter
				code, errOut := runPiped(t, tt.args, tt.stdin, &out, func(c *websocket.Conn) {
					tt.serve(t, c)
					_ = c.Close(websocket.StatusNormalClosure, "")
				})
				if code != 0 || out.String() != tt.out {
					t.Errorf("exit %d, output %q, stderr %q; want 0 and %q", code, out.String(), errOut, tt.out)
				}
			})
		})
	}
}

// TestAServerGoneIsToldSo: a server that takes what hangar sends but says
// nothing ends hangar, and so does one whose connection breaks, each saying
// which.
func TestAServerGoneIsToldSo(t *testing.T) {
	for _, args := range [][]string{
		{"exec", "ct", "api", "--", "cat"},
		{"console", "--read-only", "vm", "web"},
		{"ssh-proxy", "vm", "web"},
	} {
		for _, tt := range []struct {
			name, says string
			serve      func(c *websocket.Conn)
		}{
			{"silent", "the server stopped answering", drain},
			{"broken", "lost the connection to the server", func(c *websocket.Conn) {
				drain(c)
				time.Sleep(time.Second) //nolint:forbidigo // virtual time
				_ = c.CloseNow()
			}},
		} {
			t.Run(args[0]+" "+tt.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					code, errOut := runPiped(t, args, "", io.Discard, tt.serve)
					if code == 0 || !strings.Contains(errOut, tt.says) {
						t.Errorf("exit %d, stderr %q; want a failure that says %q", code, errOut, tt.says)
					}
				})
			})
		}
	}
}

// TestAGuestsBreakIsNoConflict: a tunnel the guest broke fails as any other
// failure, not as a write conflict, whose code the server's shares.
func TestAGuestsBreakIsNoConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		code, errOut := runPiped(t, []string{"ssh-proxy", "vm", "web"}, "", io.Discard, func(c *websocket.Conn) {
			_ = c.Close(execws.CloseStatus(connect.NewError(connect.CodeAborted, errors.New("port 22's connection broke"))))
		})
		if code != cli.ExitError || !strings.Contains(errOut, "port 22's connection broke") {
			t.Errorf("exit %d, stderr %q", code, errOut)
		}
	})
}

// runPiped runs hangar in a synctest bubble against serve, the server's side
// of its WebSocket. Its stdin ends after stdin, or, with none, never.
func runPiped(t *testing.T, args []string, stdin string, out io.Writer, serve func(*websocket.Conn)) (code int, errOut string) {
	t.Helper()
	config := filepath.Join(t.TempDir(), "config.yaml")
	env := func(k string) string {
		if k == "HANGAR_CONFIG" {
			return config
		}
		return ""
	}
	server := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{execws.Subprotocol, sshws.Subprotocol, consolews.Subprotocol}})
		if err != nil {
			t.Error(err)
			return
		}
		serve(c)
	})
	opts := cli.Options{
		Signals:    (&signals{}).notify,
		Terminal:   func(io.Reader) (cli.Terminal, bool) { return nil, false },
		HTTPClient: &http.Client{Transport: testutil.PipeTransport(server)},
	}
	var errb bytes.Buffer
	if code := cli.Run(context.Background(), []string{"config", "set-context", "dev", "--endpoint", "http://pipe.test", "--auth", "dev", "--user", "alice@example.com", "--project", "web", "--use"},
		cli.IO{In: strings.NewReader(""), Out: io.Discard, Err: &errb, Env: env}, opts); code != 0 {
		t.Fatal(errb.String())
	}
	in, typing := io.Pipe()
	defer func() { _ = in.Close() }()
	if stdin != "" {
		go func() {
			_, _ = io.WriteString(typing, stdin)
			_ = typing.Close()
		}()
	}
	code = cli.Run(context.Background(), args, cli.IO{In: in, Out: out, Err: &errb, Env: env}, opts)
	return code, errb.String()
}

func readExecRequest(t *testing.T, c *websocket.Conn) *computev1alpha1.MachineExecRequest {
	t.Helper()
	_, b, err := c.Read(context.Background())
	if err != nil {
		t.Errorf("the server's read: %v", err)
		return &computev1alpha1.MachineExecRequest{Message: &computev1alpha1.MachineExecRequest_StdinClose{StdinClose: &computev1alpha1.MachineExecStdinClose{}}}
	}
	req := &computev1alpha1.MachineExecRequest{}
	if err := proto.Unmarshal(b, req); err != nil {
		t.Error(err)
	}
	return req
}

func write(t *testing.T, c *websocket.Conn, b []byte) {
	t.Helper()
	if err := c.Write(context.Background(), websocket.MessageBinary, b); err != nil {
		t.Errorf("the server's write: %v", err)
	}
}

// drain reads and drops what comes to c.
func drain(c *websocket.Conn) {
	go func() {
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}()
}

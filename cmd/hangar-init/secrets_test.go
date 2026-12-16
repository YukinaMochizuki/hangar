package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/mdlayher/vsock"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1/guestv1connect"
	"github.com/YukinaMochizuki/hangar/internal/guest/agent"
	"github.com/YukinaMochizuki/hangar/internal/guest/secretfs"
	"github.com/YukinaMochizuki/hangar/internal/guest/supervise"
)

// secretValue is the value given, so a test can look for it where none may
// be.
const secretValue = "CANARY-hangar-init-1b2c"

func secretsStore(t *testing.T) *secretfs.Store {
	t.Helper()
	f, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	s, err := secretfs.New(f, []*guestv1.SecretFile{{Source: "db", Target: "db", Key: "password", Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid()), Mode: 0o400}},
		[]*guestv1.SecretEnv{{Name: "TOKEN", Secret: "db", Key: "password"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// agentClient is a client of the agent serveAgent serves on ln, as the
// host.
func agentClient(ln *pipeListener) (guestv1connect.GuestAgentServiceClient, func()) {
	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	tr := &http.Transport{Protocols: protocols, DialContext: func(context.Context, string, string) (net.Conn, error) { return ln.dial(vsock.Host), nil }}
	return guestv1connect.NewGuestAgentServiceClient(&http.Client{Transport: tr}, "http://guest"), tr.CloseIdleConnections
}

// TestTheProcessWaitsForItsSecrets: through the agent hangar-init serves,
// the process is held until SetSecrets gives what the boot disk names; a
// refused call releases nothing and its refusal holds no value; nothing
// hangar-init logs holds one either; an exec gets the secret env.
func TestTheProcessWaitsForItsSecrets(t *testing.T) {
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	defer func() { _ = ln.Close() }()
	var mu sync.Mutex
	var logged []string
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, fmt.Sprintf(format, args...))
	}
	store := secretsStore(t)
	stopper := &supervise.Stopper{}
	serveAgent(ln, supervise.NewReaper(), stopper, nil, nil, nil, nil, store, time.Now(), logf)
	c, done := agentClient(ln)
	defer done()
	ctx := t.Context()

	released := make(chan bool, 1)
	go func() { released <- waitForSecrets(store, stopper, logf) }()
	st, err := c.SecretsStatus(ctx, connect.NewRequest(&guestv1.SecretsStatusRequest{}))
	if err != nil || st.Msg.GetReleased() {
		t.Fatalf("status before any secret: %v %v", st, err)
	}
	_, err = c.SetSecrets(ctx, connect.NewRequest(&guestv1.SetSecretsRequest{Secrets: []*guestv1.SecretData{
		{Name: "other", Data: map[string][]byte{"password": []byte(secretValue)}},
	}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || strings.Contains(err.Error(), secretValue) {
		t.Errorf("a secret the boot disk does not name: %v, want INVALID_ARGUMENT holding no value", err)
	}
	if st, err := c.SecretsStatus(ctx, connect.NewRequest(&guestv1.SecretsStatusRequest{})); err != nil || st.Msg.GetReleased() {
		t.Fatalf("status after a refused call: %v %v", st, err)
	}
	select {
	case <-released:
		t.Fatal("the process was let start before its secrets came")
	default:
	}
	res, err := c.SetSecrets(ctx, connect.NewRequest(&guestv1.SetSecretsRequest{Secrets: []*guestv1.SecretData{
		{Name: "db", Data: map[string][]byte{"password": []byte(secretValue)}, ContentHmac: "h1"},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Msg.GetStatus().GetReleased() || res.Msg.GetStatus().GetSecrets()[0].GetEnvHmac() != "h1" {
		t.Errorf("status once given: %v", res.Msg.GetStatus())
	}
	if ok := <-released; !ok {
		t.Error("the process was not let start once its secrets came")
	}
	srv := &agent.Server{ExecEnv: func(env []string) []string { return append(env, "PATH=/tailnet") }}
	secretsAgent(srv, store)
	if got, want := srv.ExecEnv([]string{"A=1"}), []string{"A=1", "PATH=/tailnet", "TOKEN=" + secretValue}; !slices.Equal(got, want) {
		t.Errorf("an exec's env: %q, want %q", got, want)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, l := range logged {
		if strings.Contains(l, secretValue) {
			t.Errorf("hangar-init logged a value: %q", l)
		}
	}
	if !slices.ContainsFunc(logged, func(l string) bool { return strings.Contains(l, "waiting for the container's secrets") }) {
		t.Errorf("hangar-init logged %q, and not that it waits", logged)
	}
}

// TestAStopWhileWaitingForSecretsRunsNothing: a stop asked for while the
// process waits for its secrets ends the wait, and the process never
// starts.
func TestAStopWhileWaitingForSecretsRunsNothing(t *testing.T) {
	store := secretsStore(t)
	stopper := &supervise.Stopper{}
	released := make(chan bool, 1)
	go func() { released <- waitForSecrets(store, stopper, func(string, ...any) {}) }()
	stopper.Stop(time.Second)
	select {
	case ok := <-released:
		if ok {
			t.Error("the process was let start without its secrets")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not end with the stop")
	}
}

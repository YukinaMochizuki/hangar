package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/cli"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// moveStack is tenant acme with projects web and prod; in web, the
// container api, asked to stop, pulling with the secret regcred and with
// the public port http, and the disk data.
const moveStack = `apiVersion: tenancy.hangarlab.cloud/v1alpha1
kind: Tenant
metadata: {name: acme}
spec: {displayName: Acme}
---
apiVersion: tenancy.hangarlab.cloud/v1alpha1
kind: Project
metadata: {name: web}
spec: {tenant: acme}
---
apiVersion: tenancy.hangarlab.cloud/v1alpha1
kind: Project
metadata: {name: prod}
spec: {tenant: acme}
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: Container
metadata: {name: api}
spec:
  image: nginx:1
  runState: CONTAINER_RUN_STATE_STOPPED
  imagePullSecrets: [regcred]
  ports:
  - {name: http, port: 8080, public: true}
  resources: {cpu: 1, memory: 512Mi, disk: 10Gi}
---
apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Disk
metadata: {name: data}
spec: {size: 1Gi}
`

// movingWorld is a world acting as alice with moveStack applied, api's
// endpoint made, and api stopped as its node reports it.
func movingWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.as("alice@example.com")
	w.must(moveStack, "apply", "-f", "-")
	w.must(`{"auths":{"ghcr.io":{"username":"bot","password":"`+cliCanary+`"}}}`, "create", "secret", "registry", "regcred", "--from-docker-config", "-")
	testutil.Eventually(t, "api's endpoint made", func() (bool, string) {
		r := w.run("", "get", "publicendpoint", "api-http")
		return r.code == 0, r.err
	})
	node := w.node()
	node.ready()
	m := node.placed("ct-api")
	node.report(m, computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, m.GetMetadata().GetGeneration())
	w.must("", "wait", "container", "api", "--for=condition=Stopped", "--timeout=10s")
	return w
}

// runReading runs the CLI as run does, reading stdin from in.
func (w *world) runReading(in io.Reader, args ...string) result {
	w.t.Helper()
	var out, errb bytes.Buffer
	code := cli.Run(context.Background(), args, cli.IO{
		In: in, Out: &out, Err: &errb,
		Env: func(k string) string {
			if k == "HANGAR_CONFIG" {
				return w.config
			}
			return ""
		},
	}, w.opts)
	return result{code, out.String(), errb.String()}
}

// answerAfter is a terminal's input that, once read, does first, then
// answers.
type answerAfter struct {
	first  func()
	answer string
	read   bool
}

func (a *answerAfter) Read(p []byte) (int, error) {
	if a.read {
		return 0, io.EOF
	}
	a.read = true
	a.first()
	return copy(p, a.answer), nil
}

// beforeSecondMove is an HTTP client that, before the second Move call it
// sends, the move after its preview, does then.
type beforeSecondMove struct {
	moves atomic.Int32
	then  func()
}

func (b *beforeSecondMove) Do(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, ".MoveService/Move") && b.moves.Add(1) == 2 {
		b.then()
	}
	return http.DefaultClient.Do(r)
}

// labelData gives the disk data of web a label: a change a move reads.
func (w *world) labelData() {
	w.t.Helper()
	w.must("apiVersion: storage.hangarlab.cloud/v1alpha1\nkind: Disk\nmetadata: {name: data, labels: {tier: db}}\nspec: {size: 1Gi}\n", "apply", "-f", "-")
}

// in reports whether the object of kind named name is in project.
func (w *world) in(project, kind, name string) bool {
	w.t.Helper()
	return w.run("", "get", kind, name, "-p", project).code == 0
}

// terminal has the CLI take its stdin for a terminal, or not.
func (w *world) terminal(is bool) {
	w.opts.Terminal = func(io.Reader) (cli.Terminal, bool) { return &fakeTerminal{rows: 24, cols: 80}, is }
}

// TestMovePreviewsThenAsks: hangar move previews first, saying what
// changes and what the user must then do; it moves nothing with --dry-run,
// nor off a terminal without --yes, nor on one answered no; answered yes,
// it moves, and says what moved.
func TestMovePreviewsThenAsks(t *testing.T) {
	w := movingWorld(t)

	// What it owns under it, each with its changes; the URL, which the
	// user must act on, again at the end.
	dry := w.must("", "move", "ct/api", "--to", "prod", "--dry-run")
	if want := `Moving from project web to project prod:

container/api moves to project prod
  DNS name                 api.web.hangar.internal → api.prod.hangar.internal
      Other machines reach it by its new name; the old one stops resolving. The
      container learns its new search domain at its next start.
  network of eth0          web/default → prod/default
  security groups of eth0  web/default → prod/default
      Groups of project prod: their rules may differ from those of the same
      names in project web.
  IPv4 address of eth0     10.0.0.2/24 (kept)
      Network default of project prod gives it the same address.
  machine/ct-api moves with container/api
      The machine it runs as.
  publicendpoint/api-http moves with container/api
      It points at container api.
    URL  https://api-http-web.hangarlab.dev →
         https://api-http-prod.hangarlab.dev
        The old URL stops working for good, and its hostname is never given to
        anyone else: change links to it, and tell its users the new one. They
        sign in again at the new URL: a PRIVATE endpoint's sign-in is its
        hostname's alone.
  secret/regcred is copied to project prod
      Copied to project prod for container api, as a secret of its own with the
      same type and data; the one in project web stays.

You must:
  - publicendpoint/api-http, URL: https://api-http-web.hangarlab.dev →
      https://api-http-prod.hangarlab.dev
    The old URL stops working for good, and its hostname is never given to
    anyone else: change links to it, and tell its users the new one. They sign
    in again at the new URL: a PRIVATE endpoint's sign-in is its hostname's
    alone.

`; dry != want {
		t.Errorf("move --dry-run printed:\n%s\nwant:\n%s", dry, want)
	}
	if !w.in("web", "container", "api") {
		t.Fatal("a dry run moved api")
	}

	w.terminal(false)
	r := w.run("y\n", "move", "ct/api", "--to", "prod")
	if r.code != cli.ExitUsage || r.out != dry || !strings.Contains(r.err, "nothing moved: pass --yes to move them") {
		t.Errorf("off a terminal, without --yes: exit %d, %q\n%s; want exit 2, the preview, and --yes asked for", r.code, r.err, r.out)
	}
	if !w.in("web", "container", "api") {
		t.Fatal("api moved off a terminal without --yes")
	}

	w.terminal(true)
	// No, an empty answer, and the input's end are each no; the prompt's
	// line is ended when the input did not end it.
	for _, no := range []struct{ in, err string }{
		{"n\n", "Move these? [y/N] nothing moved\n"},
		{"\n", "Move these? [y/N] nothing moved\n"},
		{"", "Move these? [y/N] \nnothing moved\n"},
	} {
		r = w.run(no.in, "move", "ct/api", "--to", "prod")
		if r.code != 0 || r.out != dry || r.err != no.err {
			t.Errorf("answered %q: exit %d, %q\n%s; want exit 0, the preview, and %q", no.in, r.code, r.err, r.out, no.err)
		}
		if !w.in("web", "container", "api") {
			t.Fatalf("api moved when the answer was %q", no.in)
		}
	}

	// Moved, it says what moved, and again what the user must now do.
	r = w.run("y", "move", "ct/api", "--to", "prod")
	want := dry + "container/api moved to project prod\n" +
		"  machine/ct-api moved with it\n" +
		"  publicendpoint/api-http moved with it\n" +
		"  secret/regcred copied to project prod\n" +
		dry[strings.Index(dry, "\nYou must:"):strings.LastIndex(dry, "\n\n")+1]
	if r.code != 0 || r.out != want || r.err != "Move these? [y/N] \n" {
		t.Errorf("answered yes: exit %d, %q\n%s; want exit 0 and\n%s", r.code, r.err, r.out, want)
	}
	if w.in("web", "container", "api") || !w.in("prod", "container", "api") || !w.in("prod", "secret", "regcred") {
		t.Error("api did not move to prod, with its secret copied")
	}
}

// TestMoveWithYes: --yes moves without asking, on a terminal or off one,
// and -o json prints the whole answer.
func TestMoveWithYes(t *testing.T) {
	w := movingWorld(t)
	w.terminal(true)
	if out := w.must("", "move", "disk/data", "--to", "prod", "--yes"); out != "disk/data moved to project prod\n" {
		t.Errorf("move --yes printed %q", out)
	}
	if w.in("web", "disk", "data") || !w.in("prod", "disk", "data") {
		t.Error("data did not move to prod")
	}

	w.terminal(false)
	var res struct {
		Objects []struct{ Kind, Name string }
		Preview string
	}
	out := w.must("", "-p", "prod", "move", "dk/data", "--to", "web", "-y", "-o", "json")
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("move -o json printed %q: %v", out, err)
	}
	if len(res.Objects) != 1 || res.Objects[0].Kind != "Disk" || res.Objects[0].Name != "data" || res.Preview != "" {
		t.Errorf("move -o json printed %s", out)
	}
	if !w.in("web", "disk", "data") {
		t.Error("data did not move back to web")
	}
}

// TestMoveHeldToAPreview: an agent previews with --dry-run -o json, and
// moves what it read with --preview and --yes; a preview anything has
// changed since moves nothing and exits 4.
func TestMoveHeldToAPreview(t *testing.T) {
	w := movingWorld(t)
	var res struct {
		Changes []struct {
			Type           string
			Object         struct{ Kind, Name string }
			ActionRequired bool
		}
		Preview string
	}
	out := w.must("", "move", "dk/data", "--to", "prod", "--dry-run", "-o", "json")
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("move --dry-run -o json printed %q: %v", out, err)
	}
	if res.Preview == "" || len(res.Changes) != 1 || res.Changes[0].Type != "MOVE_CHANGE_TYPE_MOVES_WITH" || res.Changes[0].Object.Name != "data" {
		t.Fatalf("move --dry-run -o json printed %s", out)
	}

	w.labelData()
	// Refused before anything is shown or asked, whether it would move at
	// once, ask on a terminal, or ask for --yes off one.
	stale := "nothing moved: something the move reads changed since preview " + res.Preview + "; preview it again (--dry-run)"
	for _, tt := range []struct {
		tty  bool
		args []string
	}{{false, []string{"--yes"}}, {true, nil}, {false, nil}} {
		w.terminal(tt.tty)
		r := w.run("y\n", append([]string{"move", "dk/data", "--to", "prod", "--preview", res.Preview}, tt.args...)...)
		if r.code != cli.ExitConflict || r.out != "" || !strings.Contains(r.err, stale) || strings.Contains(r.err, "Move these?") {
			t.Errorf("a stale preview, on a terminal %v, %v: exit %d, %q %q; want exit 4 saying %q, nothing shown or asked", tt.tty, tt.args, r.code, r.out, r.err, stale)
		}
	}
	if !w.in("web", "disk", "data") {
		t.Fatal("a move held to a stale preview moved data")
	}

	out = w.must("", "move", "dk/data", "--to", "prod", "--dry-run", "-o", "json")
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if out := w.must("", "move", "dk/data", "--to", "prod", "--preview", res.Preview, "--yes"); out != "disk/data moved to project prod\n" {
		t.Errorf("a move held to a fresh preview printed %q", out)
	}
}

// TestAMoveIsHeldToWhatItShowed: what "y" and --yes move is what the
// preview just shown said, or nothing: a change in between, while the
// user decides or before the move is sent, refuses it with exit 4, held
// to a --preview the fresh one matched too.
func TestAMoveIsHeldToWhatItShowed(t *testing.T) {
	w := movingWorld(t)
	w.terminal(true)
	r := w.runReading(&answerAfter{first: w.labelData, answer: "y\n"}, "move", "dk/data", "--to", "prod")
	if r.code != cli.ExitConflict || !strings.Contains(r.err, "nothing moved: something the move reads changed while it waited for your answer; run it again") {
		t.Errorf("a change while asking: exit %d, %q; want exit 4 saying it changed while it waited", r.code, r.err)
	}
	if !w.in("web", "disk", "data") {
		t.Fatal("a move answered y moved data after it changed")
	}

	hook := &beforeSecondMove{}
	hook.then = func() {
		w.must("apiVersion: storage.hangarlab.cloud/v1alpha1\nkind: Disk\nmetadata: {name: data, labels: {tier: cache}}\nspec: {size: 1Gi}\n", "apply", "-f", "-")
	}
	w.opts.HTTPClient = hook
	r = w.run("", "move", "dk/data", "--to", "prod", "--yes")
	if r.code != cli.ExitConflict || !strings.Contains(r.err, "nothing moved: something the move reads changed between its preview and the move; run it again") {
		t.Errorf("a change before --yes moves: exit %d, %q; want exit 4", r.code, r.err)
	}
	if !w.in("web", "disk", "data") {
		t.Fatal("a move with --yes moved data after it changed")
	}

	// Held to a preview the caller names, which the fresh one matches, a
	// change before the move is sent says to preview again.
	var pre struct{ Preview string }
	w.opts.HTTPClient = nil
	if err := json.Unmarshal([]byte(w.must("", "move", "dk/data", "--to", "prod", "--dry-run", "-o", "json")), &pre); err != nil {
		t.Fatal(err)
	}
	hook = &beforeSecondMove{}
	hook.then = func() {
		w.must("apiVersion: storage.hangarlab.cloud/v1alpha1\nkind: Disk\nmetadata: {name: data, labels: {tier: logs}}\nspec: {size: 1Gi}\n", "apply", "-f", "-")
	}
	w.opts.HTTPClient = hook
	r = w.run("", "move", "dk/data", "--to", "prod", "--preview", pre.Preview, "--yes")
	if want := "nothing moved: something the move reads changed since preview " + pre.Preview + "; preview it again (--dry-run)"; r.code != cli.ExitConflict || !strings.Contains(r.err, want) {
		t.Errorf("a change after a matching --preview: exit %d, %q; want exit 4 saying %q", r.code, r.err, want)
	}
	if !w.in("web", "disk", "data") {
		t.Fatal("a move held to --preview moved data after it changed")
	}
}

// TestARefusedMoveSaysWhy: a move refused prints each refusal and exits 1,
// moving nothing, with --yes as with --dry-run; with -o json, the answer
// with its refusals too.
func TestARefusedMoveSaysWhy(t *testing.T) {
	w := movingWorld(t)
	w.must("apiVersion: compute.hangarlab.cloud/v1alpha1\nkind: Container\nmetadata: {name: worker}\nspec: {image: nginx:1}\n", "apply", "-f", "-")
	for _, flag := range []string{"--yes", "--dry-run"} {
		r := w.run("", "move", "ct/worker", "dk/data", "--to", "prod", flag)
		if r.code != cli.ExitError || r.out != "" ||
			!strings.Contains(r.err, "the move is refused:\n- container worker is not asked to stop: stop it (hangar stop ct worker)") {
			t.Errorf("a refused move, %s: exit %d, %q %q; want exit 1 with the refusal", flag, r.code, r.out, r.err)
		}
	}
	r := w.run("", "move", "ct/worker", "dk/data", "--to", "prod", "--dry-run", "-o", "json")
	var res struct{ Refusals []string }
	if err := json.Unmarshal([]byte(r.out), &res); err != nil || r.code != cli.ExitError || len(res.Refusals) != 1 ||
		!strings.HasPrefix(res.Refusals[0], "container worker is not asked to stop") {
		t.Errorf("a refused move, -o json: exit %d, %q (%v); want exit 1 and the answer with its refusal", r.code, r.out, err)
	}
	if !w.in("web", "container", "worker") || !w.in("web", "disk", "data") {
		t.Error("a refused move moved something")
	}
}

// TestMoveSaysWhereThingsLand: --interface and --share-network are what
// the move is asked: a network prod does not have refuses it, and a
// network the share is not on is an error.
func TestMoveSaysWhereThingsLand(t *testing.T) {
	w := movingWorld(t)
	w.must("apiVersion: storage.hangarlab.cloud/v1alpha1\nkind: FileShare\nmetadata: {name: files}\nspec: {size: 1Gi}\n", "apply", "-f", "-")
	r := w.run("", "move", "ct/api", "--to", "prod", "--dry-run", "--interface", "ct/api:eth0=back:db")
	if r.code != cli.ExitError || !strings.Contains(r.err, "network back does not exist") {
		t.Errorf("an interface landing on a network prod lacks: exit %d, %q", r.code, r.err)
	}
	// The share by its name, or with its kind, as --interface names a
	// machine.
	for _, share := range []string{"files", "fs/files", "fileshare/files"} {
		r = w.run("", "move", "fs/files", "--to", "prod", "--dry-run", "--share-network", share+":back=store")
		if r.code != cli.ExitError || !strings.Contains(r.err, "file share files is not on network back; it is on default") {
			t.Errorf("a share network of %s the share is not on: exit %d, %q", share, r.code, r.err)
		}
	}
}

// TestMoveUsage: a malformed command line is a usage error, naming what is
// wrong, and asks the server nothing.
func TestMoveUsage(t *testing.T) {
	w := newWorld(t)
	w.as("alice@example.com")
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"no object", []string{"move", "--to", "prod"}, "usage: hangar move KIND/NAME... --to PROJECT"},
		{"no kind", []string{"move", "db", "--to", "prod"}, `"db": name each object as KIND/NAME`},
		{"an unknown kind", []string{"move", "widget/x", "--to", "prod"}, `unknown kind "widget"`},
		{"a kind that does not move", []string{"move", "secret/x", "--to", "prod"}, "secrets cannot be moved"},
		{"no target", []string{"move", "vm/db"}, "--to: name the project to move to"},
		{"an interface without one", []string{"move", "vm/db", "--to", "prod", "--interface", "vm/db=back"}, `--interface "vm/db=back": want KIND/NAME:IFACE=NETWORK`},
		{"an interface without a network", []string{"move", "vm/db", "--to", "prod", "--interface", "vm/db:eth0="}, `--interface "vm/db:eth0=": want`},
		{"an empty security group", []string{"move", "vm/db", "--to", "prod", "--interface", "vm/db:eth0=back:a,"}, `--interface "vm/db:eth0=back:a,": want`},
		{"an interface of a disk", []string{"move", "vm/db", "--to", "prod", "--interface", "dk/data:eth0=back"}, "only virtual machines and containers have interfaces"},
		{"a share network without its network", []string{"move", "fs/files", "--to", "prod", "--share-network", "files=store"}, `--share-network "files=store": want SHARE:NETWORK=TARGET_NETWORK`},
		{"a share network without a target", []string{"move", "fs/files", "--to", "prod", "--share-network", "files:back="}, `--share-network "files:back=": want`},
		{"another output", []string{"move", "vm/db", "--to", "prod", "-o", "yaml"}, `move prints json, not "yaml"`},
		{"a dry run that moves", []string{"move", "vm/db", "--to", "prod", "--dry-run", "--yes"}, "--dry-run only previews"},
		{"a dry run held to a preview", []string{"move", "vm/db", "--to", "prod", "--dry-run", "--preview", "abc"}, "--dry-run only previews"},
		{"a name with a slash", []string{"move", "dk/data/x", "--to", "prod"}, `"dk/data/x": "data/x" is not a name`},
		{"an interface onto a project's network", []string{"move", "ct/api", "--to", "prod", "--interface", "ct/api:eth0=prod/default"}, `--interface "ct/api:eth0=prod/default": "prod/default" is not a name`},
		{"an interface in a group with a slash", []string{"move", "ct/api", "--to", "prod", "--interface", "ct/api:eth0=back:web/db"}, `--interface "ct/api:eth0=back:web/db": "web/db" is not a name`},
		{"an interface of a machine not named", []string{"move", "vm/db", "--to", "prod", "--interface", "vm/other:eth0=back"}, `--interface "vm/other:eth0=back": virtualmachine/other is not among what this moves`},
		{"a share network of a share not named", []string{"move", "vm/db", "--to", "prod", "--share-network", "files:back=store"}, `--share-network "files:back=store": fileshare/files is not among what this moves`},
		{"a share network of a container", []string{"move", "fs/files", "--to", "prod", "--share-network", "ct/api:back=store"}, `--share-network "ct/api:back=store": container/api is not a file share`},
		{"a share network onto a project's network", []string{"move", "fs/files", "--to", "prod", "--share-network", "files:back=prod/store"}, `--share-network "files:back=prod/store": "prod/store" is not a name`},
		{"a share network onto a network with a colon", []string{"move", "fs/files", "--to", "prod", "--share-network", "files:back=store:x"}, `--share-network "files:back=store:x": want SHARE:NETWORK=TARGET_NETWORK`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if r := w.run("", tt.args...); r.code != cli.ExitUsage || !strings.Contains(r.err, tt.want) {
				t.Errorf("exit %d, %q; want exit 2 saying %q", r.code, r.err, tt.want)
			}
		})
	}
	// Each spelling of a kind names it.
	r := w.run("", "move", "vm/a", "virtualmachines/b", "ct/c", "Container/d", "dk/e", "fs/f", "--to", "web", "--dry-run")
	if r.code == cli.ExitUsage {
		t.Errorf("kinds by short, plural and capitalized names: %q", r.err)
	}
}

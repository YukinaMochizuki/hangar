package cli_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/internal/cli"
)

// fakeUsage answers ProjectUsage of project web with res.
type fakeUsage struct {
	tenancyv1alpha1connect.UnimplementedProjectCapabilityServiceHandler
	res *tenancyv1alpha1.ProjectUsageResponse
	// then are the later messages of a watch, whose first is res, and whole
	// what ProjectUsage answers during it, if not res.
	then  []*tenancyv1alpha1.ProjectUsageResponse
	whole *tenancyv1alpha1.ProjectUsageResponse
}

func (f fakeUsage) WatchProjectUsage(_ context.Context, _ *connect.Request[tenancyv1alpha1.WatchProjectUsageRequest], stream *connect.ServerStream[tenancyv1alpha1.WatchProjectUsageResponse]) error {
	for _, res := range append([]*tenancyv1alpha1.ProjectUsageResponse{f.res}, f.then...) {
		if err := stream.Send(&tenancyv1alpha1.WatchProjectUsageResponse{Usage: res, Interval: durationpb.New(2 * time.Second)}); err != nil {
			return err
		}
	}
	return connect.NewError(connect.CodePermissionDenied, errors.New("no longer"))
}

func (f fakeUsage) ProjectUsage(_ context.Context, req *connect.Request[tenancyv1alpha1.ProjectUsageRequest]) (*connect.Response[tenancyv1alpha1.ProjectUsageResponse], error) {
	if req.Msg.GetProject() != "web" {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(cmp.Or(f.whole, f.res)), nil
}

func runUsage(t *testing.T, res *tenancyv1alpha1.ProjectUsageResponse, args ...string) (int, string, string) {
	t.Helper()
	return runUsageOf(t, fakeUsage{res: res}, args...)
}

func runUsageOf(t *testing.T, usage fakeUsage, args ...string) (int, string, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(tenancyv1alpha1connect.NewProjectCapabilityServiceHandler(usage))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	config := filepath.Join(t.TempDir(), "config.yaml")
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := cli.Run(t.Context(), args, cli.IO{In: strings.NewReader(""), Out: &out, Err: &errb, Env: func(k string) string {
			if k == "HANGAR_CONFIG" {
				return config
			}
			return ""
		}}, cli.Options{Now: func() time.Time { return logT0.Add(8 * time.Second) }})
		return code, out.String(), errb.String()
	}
	if code, _, e := run("config", "set-context", "dev", "--endpoint", srv.URL, "--auth", "dev", "--user", "alice@example.com", "--project", "web", "--use"); code != 0 {
		t.Fatal(e)
	}
	return run(append([]string{"project", "usage"}, args...)...)
}

func total(v float64, machines, nodes int32) *tenancyv1alpha1.ProjectUsageTotal {
	return &tenancyv1alpha1.ProjectUsageTotal{Value: &v, MachinesMissing: machines, NodesMissing: nodes}
}

// webUsage is a project's usage: a container and a VM, two machines more
// unnamed, and two minutes, one with no CPU known.
func webUsage() *tenancyv1alpha1.ProjectUsageResponse {
	return &tenancyv1alpha1.ProjectUsageResponse{
		Points: []*tenancyv1alpha1.ProjectUsagePoint{
			{Time: timestamppb.New(logT0.Add(-2 * time.Minute)), Cpus: total(1, 0, 0), DiskReadBytes: total(1<<20, 0, 0)},
			{Time: timestamppb.New(logT0.Add(-time.Minute)), Cpus: &tenancyv1alpha1.ProjectUsageTotal{MachinesMissing: 2}, DiskReadBytes: total(3<<20, 0, 0)},
		},
		Latest: &tenancyv1alpha1.ProjectUsagePoint{
			Time: timestamppb.New(logT0), Machines: 4, Cpus: total(0.7, 1, 1), Vcpus: total(5, 0, 1),
			GuestUsedMemory: total(300<<20, 0, 0), GuestUsedMemoryLimit: total(1<<30, 0, 0),
			DiskReadBytes: total(2<<20, 0, 0), IoPressure: total(0.125, 2, 0),
		},
		Machines: []*tenancyv1alpha1.ProjectMachine{
			{Kind: "Container", Name: "api", Vcpus: 2, MemoryLimitBytes: 1 << 30, Latest: &tenancyv1alpha1.ProjectMachinePoint{
				Time: timestamppb.New(logT0), Cpu: proto.Float64(0.25), MemoryBytes: proto.Int64(300 << 20),
				Disk: &tenancyv1alpha1.ProjectMachineDiskIO{ReadBytes: 2 << 20}, Network: &tenancyv1alpha1.ProjectMachineNetworkIO{ReceiveBytes: 512, TransmitBytes: 2048},
				Pressure: &tenancyv1alpha1.ProjectMachinePressure{Cpu: 0.01, Io: 0.125},
			}},
			{Kind: "VirtualMachine", Name: "vm", Vcpus: 1, MemoryLimitBytes: 4 << 30},
		},
		Other:       &tenancyv1alpha1.ProjectUsagePoint{Machines: 2, Cpus: total(0.2, 0, 0), Vcpus: total(2, 0, 0)},
		NodesUnread: 1,
	}
}

// TestProjectUsage: the table shows the project's last sample, its hour's
// mean and most over the minutes that have the value, what a value leaves
// out and what nothing says, then each machine, the unnamed summed.
func TestProjectUsage(t *testing.T) {
	code, out, errs := runUsage(t, webUsage())
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	const want = `project web: 4 machines running, sampled 8s ago; 1 node could not be read

USAGE                  NOW         OF        HOUR MEAN   HOUR MAX    LEFT OUT
cpu                    0.70        5 vCPUs   1.00        1.00        1 machine, 1 node
container memory       300.0 MiB   1.0 GiB   ?           ?           -
vm memory              ?           ?         ?           ?           -
disk read              2.0 MiB/s   -         2.0 MiB/s   3.0 MiB/s   -
disk write             ?           -         ?           ?           -
network in             ?           -         ?           ?           -
network out            ?           -         ?           ?           -
container disk space   ?           ?         ?           ?           -
other disk space       ?           ?         ?           ?           -
cpu pressure           ?           -         ?           ?           -
memory pressure        ?           -         ?           ?           -
io pressure            12.5%       -         ?           ?           2 machines

MACHINE             CPU               MEMORY                 DISK READ   DISK WRITE   NET IN    NET OUT     PRESSURE CPU/MEM/IO
container/api       0.50 of 2 vCPUs   300.0 MiB of 1.0 GiB   2.0 MiB/s   0 B/s        512 B/s   2.0 KiB/s   1.0% / 0.0% / 12.5%
virtualmachine/vm   ? of 1 vCPU       ? of 4.0 GiB           ?           ?            ?         ?           -
(2 machines more)   0.20 of 2 vCPUs   ? + ?                  ?           ?            ?         ?           ? / ? / ?
`
	if out != want {
		t.Errorf("the table is\n%s\nwant\n%s", out, want)
	}

	code, out, errs = runUsage(t, &tenancyv1alpha1.ProjectUsageResponse{}, "web")
	if code != 0 || !strings.HasPrefix(out, "project web: no sample yet\n") || strings.Contains(out, "MACHINE") {
		t.Errorf("a project with no sample: exit %d %q\n%s", code, errs, out)
	}
}

// TestProjectUsageAsJSON: -o json is the answer whole, a zero count
// written, a value nothing says absent.
func TestProjectUsageAsJSON(t *testing.T) {
	code, out, errs := runUsage(t, webUsage(), "-o", "json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var doc struct {
		Points []struct {
			Cpus map[string]any `json:"cpus"`
		} `json:"points"`
		NodesUnread int `json:"nodesUnread"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Points) != 2 || doc.NodesUnread != 1 || doc.Points[0].Cpus["value"] != 1.0 || doc.Points[0].Cpus["machinesMissing"] != 0.0 {
		t.Errorf("the json is %+v", doc)
	}
	if _, ok := doc.Points[1].Cpus["value"]; ok {
		t.Errorf("a value nothing says is written: %v", doc.Points[1].Cpus)
	}
	if code, _, errs := runUsage(t, webUsage(), "-o", "name"); code != cli.ExitUsage || !strings.Contains(errs, "json or yaml") {
		t.Errorf("-o name: exit %d %q", code, errs)
	}
	if code, _, errs := runUsage(t, webUsage(), "absent"); code == 0 || !strings.Contains(errs, "not_found") {
		t.Errorf("an absent project: exit %d %q", code, errs)
	}
}

// TestWatchProjectUsage: --watch prints the table again with each message,
// its hour made of every message's minutes, read again whole once a node
// that was not read is, but for the minutes that then lack more, and says
// how often one comes; with -o json, each message is a line. It ends with
// why the watch did.
func TestWatchProjectUsage(t *testing.T) {
	// The first message lacks a node in its second minute, and the others
	// none; read again, the first minute lacks one, which restarted.
	first, whole := webUsage(), webUsage()
	first.Points[1].Cpus.NodesMissing = 1
	whole.NodesUnread = 0
	whole.Points[0].Cpus, whole.Points[1].Cpus = total(100, 0, 1), total(5, 0, 0)
	usage := fakeUsage{res: first, whole: whole, then: []*tenancyv1alpha1.ProjectUsageResponse{
		{Points: []*tenancyv1alpha1.ProjectUsagePoint{{Time: timestamppb.New(logT0), Cpus: total(3, 0, 0)}}, Latest: webUsage().GetLatest()},
		{Latest: webUsage().GetLatest()},
	}}
	code, out, errs := runUsageOf(t, usage, "--watch")
	if code == 0 || !strings.Contains(errs, "no longer") {
		t.Errorf("exit %d %q, want why the watch ended", code, errs)
	}
	tables := strings.Split(out, "every 2s, project web: 4 machines running")
	if len(tables) != 4 || tables[0] != "" || strings.Contains(out, "\x1b") {
		t.Fatalf("%d tables, want 3, and no terminal's escapes:\n%s", len(tables)-1, out)
	}
	// A minute without the value is in no mean.
	for i, want := range []string{"", "1.00        1.00", "3.00        5.00", "3.00        5.00"} {
		if !strings.Contains(tables[i], want) {
			t.Errorf("table %d has no mean and most of %q:\n%s", i, want, tables[i])
		}
	}

	_, out, _ = runUsageOf(t, usage, "-w", "-o", "json")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var doc struct {
		Interval string `json:"interval"`
		Usage    struct {
			Points []any `json:"points"`
		} `json:"usage"`
	}
	if len(lines) != 3 {
		t.Fatalf("%d lines of json, want 3:\n%s", len(lines), out)
	}
	if err := json.Unmarshal([]byte(lines[1]), &doc); err != nil || doc.Interval != "2s" || len(doc.Usage.Points) != 1 {
		t.Errorf("the second line is %+v (%v), want the second message", doc, err)
	}
	if code, _, errs := runUsageOf(t, usage, "-w", "-o", "yaml"); code != cli.ExitUsage || !strings.Contains(errs, "not yaml") {
		t.Errorf("--watch -o yaml: exit %d %q", code, errs)
	}
}

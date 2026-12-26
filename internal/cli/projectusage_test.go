package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/internal/cli"
)

// fakeUsage answers ProjectUsage of project web with res.
type fakeUsage struct {
	tenancyv1alpha1connect.UnimplementedProjectCapabilityServiceHandler
	res *tenancyv1alpha1.ProjectUsageResponse
}

func (f fakeUsage) ProjectUsage(_ context.Context, req *connect.Request[tenancyv1alpha1.ProjectUsageRequest]) (*connect.Response[tenancyv1alpha1.ProjectUsageResponse], error) {
	if req.Msg.GetProject() != "web" {
		return nil, connect.NewError(connect.CodeNotFound, nil)
	}
	return connect.NewResponse(f.res), nil
}

func runUsage(t *testing.T, res *tenancyv1alpha1.ProjectUsageResponse, args ...string) (int, string, string) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(tenancyv1alpha1connect.NewProjectCapabilityServiceHandler(fakeUsage{res: res}))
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

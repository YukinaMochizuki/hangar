package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/internal/apiserver/apiservertest"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

func (w *world) projectUsageClient() tenancyv1alpha1connect.ProjectCapabilityServiceClient {
	return tenancyv1alpha1connect.NewProjectCapabilityServiceClient(apiservertest.DevUser(apiservertest.Root), w.env.URL)
}

// TestProjectUsage: a running container's CPU reaches its project's usage;
// and an agent that has run none of the project's machines since it started
// still counts what they hold on the storage, a stopped container's root
// disk and its Disk.
func TestProjectUsage(t *testing.T) {
	t.Parallel()
	w := newIdleWorld(t)
	w.usagePoll = 50 * time.Millisecond
	w.startAgent()
	c := w.projectUsageClient()
	latest := func(what string, ok func(*tenancyv1alpha1.ProjectUsagePoint) bool) {
		t.Helper()
		testutil.Eventually(t, what, func() (bool, string) {
			res, err := c.ProjectUsage(context.Background(), connect.NewRequest(&tenancyv1alpha1.ProjectUsageRequest{Project: project}))
			if err != nil {
				return false, err.Error()
			}
			return ok(res.Msg.GetLatest()), fmt.Sprint(res.Msg)
		})
	}

	w.applyDisk("data", "1Gi")
	w.apply(withData("api"))
	w.waitReason("api", "Running")
	disk := w.waitDisk("data", "a volume of api", func(d *storagev1alpha1.Disk) bool {
		return d.GetStatus().GetAttachment().GetName() == "api"
	})
	uid := w.machine("api").GetMetadata().GetUid()
	if err := w.host.SpinCPU(uid, 0.5); err != nil {
		t.Fatal(err)
	}
	latest("the container's CPU in its project's", func(l *tenancyv1alpha1.ProjectUsagePoint) bool {
		return l.GetMachines() == 1 && l.GetCpus().GetValue() > 0
	})

	stopped := withData("api")
	stopped.Spec.RunState = computev1alpha1.ContainerRunState_CONTAINER_RUN_STATE_STOPPED
	w.apply(stopped)
	w.waitReason("api", "Stopped")
	w.stopAgent()
	w.host.HoldSpace(uid, 1000)
	w.host.HoldSpace(disk.GetMetadata().GetUid(), 20)
	w.startAgent()
	latest("the storage of the stopped container and the Disk", func(l *tenancyv1alpha1.ProjectUsagePoint) bool {
		return l.GetMachines() == 0 && l.GetStorageUsed().GetValue() == 1020
	})
}

// TestWatchProjectUsageFast: a watch of a project whose setting allows it has
// the node sample its machines apart from its own passes, of which the test
// has none.
func TestWatchProjectUsageFast(t *testing.T) {
	t.Parallel()
	w := newIdleWorld(t)
	w.usagePoll = time.Hour
	w.startAgent()
	obj, err := w.root.Get(context.Background(), registry.Project, client.Key{Name: project})
	if err != nil {
		t.Fatal(err)
	}
	p := obj.(*tenancyv1alpha1.Project)
	p.Spec.FastUsageSampling = proto.Bool(true)
	p.Metadata.ResourceVersion = 0
	if _, err := w.root.Apply(context.Background(), registry.Project, p); err != nil {
		t.Fatal(err)
	}
	w.apply(container("api", "nginx"))
	w.waitReason("api", "Running")
	if err := w.host.SpinCPU(w.machine("api").GetMetadata().GetUid(), 0.5); err != nil {
		t.Fatal(err)
	}
	// Two fast passes, two seconds apart, and the message after them.
	ctx, cancel := context.WithTimeout(context.Background(), 3*testutil.Wait)
	defer cancel()
	stream, err := w.projectUsageClient().WatchProjectUsage(ctx, connect.NewRequest(&tenancyv1alpha1.WatchProjectUsageRequest{Project: project}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for stream.Receive() {
		if stream.Msg().GetUsage().GetLatest().GetCpus().GetValue() > 0 {
			return
		}
	}
	t.Fatalf("the watch ended with no sample of the container's CPU: %v", stream.Err())
}

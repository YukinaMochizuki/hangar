package apiserver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// statusWorld is the stopped VM db with its dependents (withDependents),
// and, stored as their controllers and nodes would have them, an object of
// each other kind whose status a move reads: in web, the stopped container
// idle, the file share spare, the custom image img and the endpoint
// service svc; in ops, the network endpoint git, on default, with no
// address yet. Custom domain example says it is not verified, which a
// move does not read. It waits until nothing changes what a preview reads
// any more, and answers the request previewing db's move.
func statusWorld(t *testing.T) (s *Server, system, user context.Context, req *tenancyv1alpha1.MoveRequest) {
	t.Helper()
	s, system, user = moving(t)
	stoppedTPMVM(t, s, system, user)
	withDependents(t, s, system, user)
	d := getIn[*networkv1alpha1.CustomDomain](t, s, system, registry.CustomDomain, "", "example")
	d.Status = &networkv1alpha1.CustomDomainStatus{Conditions: []*metav1.Condition{
		{Type: CustomDomainVerified, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: "NotFound"},
	}}
	stored(t, s, system, registry.CustomDomain, d)
	stored(t, s, system, registry.Container, &computev1alpha1.Container{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: "idle"},
		Spec:     &computev1alpha1.ContainerSpec{Image: "nginx:1", RunState: ctrStopped},
		Status:   &computev1alpha1.ContainerStatus{Disk: "10Gi"},
	})
	stored(t, s, system, registry.FileShare, &storagev1alpha1.FileShare{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: "spare"},
		Spec:     &storagev1alpha1.FileShareSpec{Size: "1Gi"},
		Status: &storagev1alpha1.FileShareStatus{Node: "n1", Size: "1Gi",
			Addresses: []*storagev1alpha1.FileShareAddress{{Network: computeapi.DefaultNetwork, Address: "10.0.0.50"}}},
	})
	stored(t, s, system, registry.CustomImage, &storagev1alpha1.CustomImage{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: "img"},
		Spec: &storagev1alpha1.CustomImageSpec{Source: &storagev1alpha1.CustomImageSource{
			Source: &storagev1alpha1.CustomImageSource_Disk{Disk: &storagev1alpha1.CustomImageDiskSource{Name: "elsewhere"}},
		}},
		Status: &storagev1alpha1.CustomImageStatus{DiskSize: "1Gi", UsedSize: "1Gi", VirtualSize: 1 << 30, Conditions: []*metav1.Condition{
			{Type: computeapi.CustomImageSnapshotted, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Snapshotted"},
			{Type: computeapi.CustomImageReady, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Ready"},
		}},
	})
	svc := service("svc", "idle", networkv1alpha1.Protocol_PROTOCOL_TCP, 80, "")
	svc.Status = &networkv1alpha1.EndpointServiceStatus{Machine: machineName("idle")}
	stored(t, s, system, registry.EndpointService, svc)
	stored(t, s, system, registry.NetworkEndpoint, &networkv1alpha1.NetworkEndpoint{
		Metadata: &metav1.ObjectMeta{Project: "ops", Name: "git"},
		Spec:     &networkv1alpha1.NetworkEndpointSpec{Network: computeapi.DefaultNetwork, Service: "git"},
	})
	req = dependentsReq(true)
	last, since := "", time.Time{}
	testutil.Eventually(t, "what a preview reads settled", func() (bool, string) {
		res, err := callMove(s, user, req)
		if err != nil {
			return false, err.Error()
		}
		if res.GetPreview() == "" {
			return false, fmt.Sprint(res.GetRefusals())
		}
		if res.GetPreview() != last {
			last, since = res.GetPreview(), time.Now()
			return false, "changed"
		}
		return time.Since(since) >= 300*time.Millisecond, "unchanged"
	})
	return s, system, user, req
}

// TestAPreviewHoldsWhatTheMoveReadsOfAStatus: each status field a move
// reads, changed after a preview, makes a move held to it stale (Aborted);
// a status write it does not read leaves the preview standing.
func TestAPreviewHoldsWhatTheMoveReadsOfAStatus(t *testing.T) {
	t.Parallel()
	true_ := metav1.ConditionStatus_CONDITION_STATUS_TRUE
	false_ := metav1.ConditionStatus_CONDITION_STATUS_FALSE
	for _, tc := range []struct {
		name         string
		r            registry.Resource
		project, obj string
		change       func(proto.Message)
		read         bool
	}{
		{"a machine's phase", registry.Machine, "web", "vm-db", func(o proto.Message) {
			o.(*computev1alpha1.Machine).Status.Phase = computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING
		}, true},
		{"a machine's observed generation", registry.Machine, "web", "vm-db", func(o proto.Message) {
			o.(*computev1alpha1.Machine).Status.ObservedGeneration--
		}, true},
		{"a machine's CPU credits", registry.Machine, "web", "vm-db", func(o proto.Message) {
			o.(*computev1alpha1.Machine).Status.CpuCredits = &computev1alpha1.MachineCPUCredits{Balance: 12}
		}, false},
		{"an address's IPv6 address", registry.Address, "web", "db-ip", func(o proto.Message) {
			o.(*networkv1alpha1.Address).Status.Ipv6 = "2001:db8:0:1::9/128"
		}, true},
		{"an address's machine", registry.Address, "web", "db-ip", func(o proto.Message) {
			o.(*networkv1alpha1.Address).Status.Machine = ""
		}, true},
		{"a port forward's port", registry.PortForward, "web", "db-ssh", func(o proto.Message) {
			o.(*networkv1alpha1.PortForward).Status.Port++
		}, true},
		{"a port forward's machine", registry.PortForward, "web", "db-ssh", func(o proto.Message) {
			o.(*networkv1alpha1.PortForward).Status.Machine = ""
		}, true},
		{"a port forward's node", registry.PortForward, "web", "db-ssh", func(o proto.Message) {
			o.(*networkv1alpha1.PortForward).Status.Node = "n2"
		}, true},
		{"a public endpoint's machine", registry.PublicEndpoint, "web", "db-web", func(o proto.Message) {
			o.(*networkv1alpha1.PublicEndpoint).Status.Machine = ""
		}, true},
		{"a public endpoint's condition", registry.PublicEndpoint, "web", "db-web", func(o proto.Message) {
			st := o.(*networkv1alpha1.PublicEndpoint).Status
			st.Conditions = append(st.Conditions, &metav1.Condition{Type: "Ready", Status: true_, Reason: "Served"})
		}, false},
		{"an endpoint service's machine", registry.EndpointService, "web", "svc", func(o proto.Message) {
			o.(*networkv1alpha1.EndpointService).Status.Machine = ""
		}, true},
		{"a network endpoint's IPv4 address", registry.NetworkEndpoint, "ops", "git", func(o proto.Message) {
			ne := o.(*networkv1alpha1.NetworkEndpoint)
			ne.Status = &networkv1alpha1.NetworkEndpointStatus{Ipv4: "10.0.0.3"}
		}, true},
		{"a network endpoint's hostname", registry.NetworkEndpoint, "ops", "git", func(o proto.Message) {
			ne := o.(*networkv1alpha1.NetworkEndpoint)
			ne.Status = &networkv1alpha1.NetworkEndpointStatus{Hostname: "git.ops"}
		}, false},
		{"a file share's node", registry.FileShare, "web", "spare", func(o proto.Message) {
			o.(*storagev1alpha1.FileShare).Status.Node = "n2"
		}, true},
		{"a file share's addresses", registry.FileShare, "web", "spare", func(o proto.Message) {
			o.(*storagev1alpha1.FileShare).Status.Addresses[0].Address = "10.0.0.51"
		}, true},
		{"a file share's size", registry.FileShare, "web", "spare", func(o proto.Message) {
			o.(*storagev1alpha1.FileShare).Status.Size = "2Gi"
		}, true},
		{"a file share's phase", registry.FileShare, "web", "spare", func(o proto.Message) {
			o.(*storagev1alpha1.FileShare).Status.Phase = storagev1alpha1.FileSharePhase(99)
		}, false},
		{"a disk's size", registry.Disk, "web", "data", func(o proto.Message) {
			o.(*storagev1alpha1.Disk).Status.Size = "20Gi"
		}, true},
		{"a disk's phase", registry.Disk, "web", "data", func(o proto.Message) {
			o.(*storagev1alpha1.Disk).Status.Phase = storagev1alpha1.DiskPhase(99)
		}, false},
		{"a container's disk", registry.Container, "web", "idle", func(o proto.Message) {
			o.(*computev1alpha1.Container).Status.Disk = "20Gi"
		}, true},
		{"a container's conditions", registry.Container, "web", "idle", func(o proto.Message) {
			st := o.(*computev1alpha1.Container).Status
			st.Conditions = append(st.Conditions, &metav1.Condition{Type: "Probe", Status: true_, Reason: "Probed"})
		}, false},
		{"a custom image's Snapshotted", registry.CustomImage, "web", "img", func(o proto.Message) {
			setCondition(o.(*storagev1alpha1.CustomImage).Status.Conditions, computeapi.CustomImageSnapshotted, false_, "")
		}, true},
		{"a custom image's Ready", registry.CustomImage, "web", "img", func(o proto.Message) {
			setCondition(o.(*storagev1alpha1.CustomImage).Status.Conditions, computeapi.CustomImageReady, false_, "")
		}, true},
		{"a custom image's Ready reason", registry.CustomImage, "web", "img", func(o proto.Message) {
			setCondition(o.(*storagev1alpha1.CustomImage).Status.Conditions, computeapi.CustomImageReady, true_, "Other")
		}, true},
		{"a custom image's disk size", registry.CustomImage, "web", "img", func(o proto.Message) {
			o.(*storagev1alpha1.CustomImage).Status.DiskSize = "2Gi"
		}, true},
		{"a custom image's used size", registry.CustomImage, "web", "img", func(o proto.Message) {
			o.(*storagev1alpha1.CustomImage).Status.UsedSize = "2Gi"
		}, true},
		{"a custom image's virtual size", registry.CustomImage, "web", "img", func(o proto.Message) {
			o.(*storagev1alpha1.CustomImage).Status.VirtualSize = 2 << 30
		}, true},
		{"a custom image's received bytes", registry.CustomImage, "web", "img", func(o proto.Message) {
			o.(*storagev1alpha1.CustomImage).Status.ReceivedBytes = 7
		}, false},
		{"a custom domain's Verified", registry.CustomDomain, "", "example", func(o proto.Message) {
			setCondition(o.(*networkv1alpha1.CustomDomain).Status.Conditions, CustomDomainVerified, true_, "Found")
		}, false},
		{"a custom domain's challenge target", registry.CustomDomain, "", "example", func(o proto.Message) {
			o.(*networkv1alpha1.CustomDomain).Status.ChallengeTarget = "elsewhere.example.net"
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, system, user, req := statusWorld(t)
			preview, err := callMove(s, user, req)
			if err != nil {
				t.Fatal(err)
			}
			obj, err := s.get(system, tc.r, resource.Key{Project: tc.project, Name: tc.obj})
			if err != nil || obj == nil {
				t.Fatalf("%s %s: %v", tc.r.Kind, tc.obj, err)
			}
			obj = proto.Clone(obj)
			tc.change(obj)
			stored(t, s, system, tc.r, obj)
			held := proto.Clone(req).(*tenancyv1alpha1.MoveRequest)
			held.Preview = preview.GetPreview()
			_, err = callMove(s, user, held)
			if tc.read {
				wantCodeOf(t, err, connect.CodeAborted, "a move held to a preview older than a change of "+tc.name)
			} else if err != nil {
				t.Errorf("a move held to a preview older than a change of %s: %v", tc.name, err)
			}
		})
	}
}

// setCondition sets the condition of type typ among conds.
func setCondition(conds []*metav1.Condition, typ string, status metav1.ConditionStatus, reason string) {
	for _, c := range conds {
		if c.GetType() == typ {
			c.Status = status
			if reason != "" {
				c.Reason = reason
			}
		}
	}
}

// TestANetworkEndpointsAddressHoldsAPreview: a network endpoint of the
// target given the address the preview drew for a moved machine makes the
// preview stale; previewed again, the machine draws the next one.
func TestANetworkEndpointsAddressHoldsAPreview(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	stored(t, s, system, registry.NetworkEndpoint, &networkv1alpha1.NetworkEndpoint{
		Metadata: &metav1.ObjectMeta{Project: "ops", Name: "git"},
		Spec:     &networkv1alpha1.NetworkEndpointSpec{Network: computeapi.DefaultNetwork, Service: "git"},
	})
	objs := []string{"VirtualMachine/db", "Disk/db-root", "Disk/data"}
	preview, err := callMove(s, user, moveReq(true, objs...))
	if err != nil {
		t.Fatal(err)
	}
	if c := changeOf(preview, "IPv4 address of eth0"); c.GetNewValue() != "10.0.0.3/24" {
		t.Fatalf("the preview's IPv4 change %v, want to 10.0.0.3/24", c)
	}
	ne := getIn[*networkv1alpha1.NetworkEndpoint](t, s, system, registry.NetworkEndpoint, "ops", "git")
	ne.Status = &networkv1alpha1.NetworkEndpointStatus{Ipv4: "10.0.0.3"}
	stored(t, s, system, registry.NetworkEndpoint, ne)
	held := moveReq(true, objs...)
	held.Preview = preview.GetPreview()
	_, err = callMove(s, user, held)
	wantCodeOf(t, err, connect.CodeAborted, "a move held to a preview older than a network endpoint taking its address")
	again, err := callMove(s, user, moveReq(true, objs...))
	if err != nil {
		t.Fatal(err)
	}
	if c := changeOf(again, "IPv4 address of eth0"); c.GetNewValue() != "10.0.0.4/24" {
		t.Errorf("a new preview's IPv4 change %v, want to 10.0.0.4/24", c)
	}
}

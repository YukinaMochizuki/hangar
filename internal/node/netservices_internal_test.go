package node

import (
	"testing"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/internal/node/metadata"
)

// TestOnlyItsNodeServesAGuestsData: a node serves a machine's cloud-init
// data, its instance id and the Secrets it names, only if the machine is a
// VM's on it. The apiserver keeps cloud-init data from other nodes; a
// machine of another node that holds it anyway, so read whole, is served
// as a machine without it. A container's machine reads no Secret from the
// metadata service, whatever its spec names.
func TestOnlyItsNodeServesAGuestsData(t *testing.T) {
	a := &Agent{cfg: Config{Name: "n1"}}
	m := func(node string) *computev1alpha1.Machine {
		return &computev1alpha1.Machine{
			Metadata: &metav1.ObjectMeta{Uid: "machine-uid", Project: "web", Name: "vm-web"},
			Spec: &computev1alpha1.MachineSpec{
				Node: node,
				Boot: &computev1alpha1.MachineSpec_Firmware{Firmware: &computev1alpha1.FirmwareBoot{
					RootDisk:  "root",
					CloudInit: &computev1alpha1.MachineCloudInit{InstanceId: "vm-uid", UserData: "secret", VendorData: "keys"},
					Secrets:   []string{"db", "api"},
				}},
			},
		}
	}
	ctr := &computev1alpha1.Machine{
		Metadata: &metav1.ObjectMeta{Uid: "ctr-uid", Project: "web", Name: "ct-app"},
		Spec: &computev1alpha1.MachineSpec{Node: "n1", Boot: &computev1alpha1.MachineSpec_Container{Container: &computev1alpha1.ContainerBoot{
			Image: "nginx", Secrets: []*computev1alpha1.ContainerSecret{{Source: "db", Target: "db", Mode: 0o400}},
		}}},
	}
	for _, tc := range []struct {
		what string
		m    *computev1alpha1.Machine
		want metadata.Instance
	}{
		{"a VM's on n1", m("n1"), metadata.Instance{UID: "vm-uid", Hostname: "web", UserData: "secret", VendorData: "keys",
			Project: "web", Machine: "vm-web", Secrets: "db\napi\n"}},
		{"a VM's on n2", m("n2"), metadata.Instance{UID: "machine-uid", Hostname: "web"}},
		{"a container's on n1", ctr, metadata.Instance{UID: "ctr-uid", Hostname: "web"}},
	} {
		if got := a.instance(tc.m, "web"); got != tc.want {
			t.Errorf("%s is served as %+v, want %+v", tc.what, got, tc.want)
		}
	}
}

// TestAShareServerIsNotServed: a network's services name a container's
// machine after its container, and serve it; a file share's server, though
// its share may share the name, is named in NAT logs by its own machine's
// name, and is not served: no name, lease or metadata, and no group.
func TestAShareServerIsNotServed(t *testing.T) {
	owned := func(name, kind, owner string, boot *computev1alpha1.MachineSpec) *computev1alpha1.Machine {
		return &computev1alpha1.Machine{
			Metadata: &metav1.ObjectMeta{Name: name, OwnerReferences: []*metav1.OwnerReference{{Kind: kind, Name: owner, Controller: true}}},
			Spec:     boot,
		}
	}
	ctr := owned("ct-data", "Container", "data", &computev1alpha1.MachineSpec{
		Boot: &computev1alpha1.MachineSpec_Container{Container: &computev1alpha1.ContainerBoot{Image: "nginx"}},
	})
	server := owned("fs-data", "FileShare", "data", &computev1alpha1.MachineSpec{
		Boot: &computev1alpha1.MachineSpec_FileShareServer{FileShareServer: &computev1alpha1.FileShareServerBoot{FileShare: "data", Size: "1Gi"}},
	})
	if name, served := servedAs(ctr); name != "data" || !served {
		t.Errorf("a container's machine is %q, served %t", name, served)
	}
	if name, served := servedAs(server); name != "fs-data" || served {
		t.Errorf("a share's server is %q, served %t", name, served)
	}
}

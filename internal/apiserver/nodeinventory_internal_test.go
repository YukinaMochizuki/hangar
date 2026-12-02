package apiserver

import (
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// TestANodeIsToldWhatIsBoundToIt: a node this apiserver runs is told the
// uids of the machines placed on it and of the disks and file shares bound
// to it, in every project and deleting or not, and what the disks not
// being deleted, bound to it or to none, are made from, at the store's
// revision; no one else is told anything.
func TestANodeIsToldWhatIsBoundToIt(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, func(c *Config) { c.Nodes = []string{"n1", "n2"} })
	ctx := t.Context()
	put := func(r registry.Resource, project, name string, m proto.Message) {
		t.Helper()
		data, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.Create(ctx, store.Key{Kind: r.Kind, Project: project, Name: name}, data); err != nil {
			t.Fatal(err)
		}
	}
	vm := func(uid, node string, deleting bool) *computev1alpha1.Machine {
		m := &computev1alpha1.Machine{Metadata: &metav1.ObjectMeta{Uid: uid}, Spec: &computev1alpha1.MachineSpec{Node: node}}
		if deleting {
			m.Metadata.DeleteTime = timestamppb.Now()
		}
		return m
	}
	disk := func(uid, node string) *storagev1alpha1.Disk {
		return &storagev1alpha1.Disk{Metadata: &metav1.ObjectMeta{Uid: uid}, Status: &storagev1alpha1.DiskStatus{Node: node}}
	}
	// imageDisk is a disk made from catalogue image image, or admitted from
	// custom image ci, with spec.source naming it in project web.
	imageDisk := func(uid, node, image, ci string, deleting bool) *storagev1alpha1.Disk {
		d := disk(uid, node)
		src := &storagev1alpha1.ImageSource{Name: image}
		if ci != "" {
			src = &storagev1alpha1.ImageSource{Project: "web", Name: "captured"}
			d.Metadata.Annotations = map[string]string{computeapi.CustomImageOf: ci}
		}
		d.Spec = &storagev1alpha1.DiskSpec{Source: &storagev1alpha1.DiskSource{Source: &storagev1alpha1.DiskSource_Image{Image: src}}}
		if deleting {
			d.Metadata.DeleteTime = timestamppb.Now()
		}
		return d
	}
	share := func(uid, node string) *storagev1alpha1.FileShare {
		return &storagev1alpha1.FileShare{Metadata: &metav1.ObjectMeta{Uid: uid}, Status: &storagev1alpha1.FileShareStatus{Node: node}}
	}
	put(registry.Machine, "web", "a", vm("m-a", "n1", false))
	put(registry.Machine, "other", "b", vm("m-b", "n1", true))
	put(registry.Machine, "web", "c", vm("m-c", "n2", false))
	put(registry.Machine, "web", "d", vm("m-d", "", false))
	put(registry.Disk, "web", "a", disk("d-a", "n1"))
	put(registry.Disk, "other", "b", disk("d-b", "n2"))
	put(registry.Disk, "web", "c", disk("d-c", ""))
	put(registry.Disk, "web", "i-here", imageDisk("i-here", "n1", "debian", "", false))
	put(registry.Disk, "web", "i-here-deleting", imageDisk("i-here-deleting", "n1", "debian", "", true))
	put(registry.Disk, "web", "i-n2", imageDisk("i-n2", "n2", "debian", "", false))
	put(registry.Disk, "other", "i-nowhere", imageDisk("i-nowhere", "", "", "ci-1", false))
	put(registry.Disk, "other", "i-nowhere-deleting", imageDisk("i-nowhere-deleting", "", "", "ci-2", true))
	put(registry.FileShare, "other", "a", share("f-a", "n1"))
	put(registry.FileShare, "web", "b", share("f-b", ""))
	rev, err := s.store.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}

	h := nodeInventory{s}
	ask := func(ctx context.Context) (*nodev1.GetNodeInventoryResponse, error) {
		res, err := h.GetNodeInventory(ctx, connect.NewRequest(&nodev1.GetNodeInventoryRequest{}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	sorted := func(s []string) []string { return slices.Sorted(slices.Values(s)) }
	for _, c := range []struct {
		node                               string
		machines, disks, share, imageDisks []string
	}{
		{"n1", []string{"m-a", "m-b"}, []string{"d-a", "i-here", "i-here-deleting"}, []string{"f-a"},
			[]string{"i-here debian ", "i-nowhere  ci-1"}},
		{"n2", []string{"m-c"}, []string{"d-b", "i-n2"}, nil,
			[]string{"i-n2 debian ", "i-nowhere  ci-1"}},
	} {
		got, err := ask(asNode(user, c.node))
		if err != nil {
			t.Fatalf("node %s: %v", c.node, err)
		}
		if got.GetRevision() != rev {
			t.Errorf("node %s: told revision %d, want %d", c.node, got.GetRevision(), rev)
		}
		if m := sorted(got.GetMachineUids()); !slices.Equal(m, c.machines) {
			t.Errorf("node %s: told machines %v, want %v", c.node, m, c.machines)
		}
		if d := sorted(got.GetDiskUids()); !slices.Equal(d, c.disks) {
			t.Errorf("node %s: told disks %v, want %v", c.node, d, c.disks)
		}
		if f := sorted(got.GetFileShareUids()); !slices.Equal(f, c.share) {
			t.Errorf("node %s: told file shares %v, want %v", c.node, f, c.share)
		}
		var imageDisks []string
		for _, d := range got.GetImageDisks() {
			imageDisks = append(imageDisks, d.GetUid()+" "+d.GetImage()+" "+d.GetCustomImageUid())
		}
		if i := sorted(imageDisks); !slices.Equal(i, c.imageDisks) {
			t.Errorf("node %s: told image disks %q, want %q", c.node, i, c.imageDisks)
		}
	}
	// In a transaction, the answer is the transaction's.
	err = s.atomically(system, func(ctx context.Context) error {
		data, err := proto.Marshal(vm("m-e", "n2", false))
		if err != nil {
			return err
		}
		if _, err := s.store.Create(ctx, store.Key{Kind: registry.Machine.Kind, Project: "web", Name: "e"}, data); err != nil {
			return err
		}
		got, err := ask(auth.WithPrincipal(ctx, auth.Principal{Type: auth.Node, ID: "n2"}))
		if err != nil {
			return err
		}
		if m := sorted(got.GetMachineUids()); !slices.Equal(m, []string{"m-c", "m-e"}) || got.GetRevision() != rev+1 {
			t.Errorf("in a transaction that placed a machine: told %v at %d, want [m-c m-e] at %d", m, got.GetRevision(), rev+1)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for what, ctx := range map[string]context.Context{
		"a node this apiserver does not run": asNode(user, "n3"),
		"a project's owner":                  user,
		"the system":                         system,
		"a service token named as the node":  auth.WithPrincipal(user, auth.Principal{Type: auth.ServiceToken, ID: "n1"}),
	} {
		if got, err := ask(ctx); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s: %v %v, want denied", what, got, err)
		}
	}
}

package apiserver

import (
	"context"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// nodeInventory serves NodeInventoryService to node agents.
type nodeInventory struct{ s *Server }

// GetNodeInventory answers a node this apiserver runs, about itself alone,
// from one store snapshot (docs/decisions/project-move.md).
func (h nodeInventory) GetNodeInventory(ctx context.Context, _ *connect.Request[nodev1.GetNodeInventoryRequest]) (*connect.Response[nodev1.GetNodeInventoryResponse], error) {
	s := h.s
	p, ok := auth.FromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrNoCredentials)
	}
	if p.Type != auth.Node || !slices.Contains(s.cfg.Nodes, p.ID) {
		return nil, denied("%s is not a node agent this apiserver accepts", p)
	}
	res := &nodev1.GetNodeInventoryResponse{}
	// each calls fn with every object of kind r.
	each := func(r store.Reader, kind registry.Resource, fn func(proto.Message)) error {
		objs, err := r.List(ctx, store.ListOptions{Kind: kind.Kind})
		if err != nil {
			return err
		}
		for _, o := range objs {
			m := kind.Message.New().Interface()
			if err := proto.Unmarshal(o.Data, m); err != nil {
				return err
			}
			fn(m)
		}
		return nil
	}
	rev, err := s.store.Snapshot(ctx, func(r store.Reader) error {
		if err := each(r, registry.Machine, func(o proto.Message) {
			if m := o.(*computev1alpha1.Machine); m.GetSpec().GetNode() == p.ID {
				res.MachineUids = append(res.MachineUids, m.GetMetadata().GetUid())
			}
		}); err != nil {
			return err
		}
		if err := each(r, registry.Disk, func(o proto.Message) {
			d := o.(*storagev1alpha1.Disk)
			node := d.GetStatus().GetNode()
			if node == p.ID {
				res.DiskUids = append(res.DiskUids, d.GetMetadata().GetUid())
			}
			if (node != "" && node != p.ID) || d.GetMetadata().GetDeleteTime() != nil {
				return
			}
			var image string
			if src := d.GetSpec().GetSource().GetImage(); src.GetProject() == "" {
				image = src.GetName()
			}
			custom := d.GetMetadata().GetAnnotations()[computeapi.CustomImageOf]
			if image != "" || custom != "" {
				res.ImageDisks = append(res.ImageDisks, &nodev1.NodeInventoryDisk{
					Uid: d.GetMetadata().GetUid(), Image: image, CustomImageUid: custom,
				})
			}
		}); err != nil {
			return err
		}
		return each(r, registry.FileShare, func(o proto.Message) {
			if fs := o.(*storagev1alpha1.FileShare); fs.GetStatus().GetNode() == p.ID {
				res.FileShareUids = append(res.FileShareUids, fs.GetMetadata().GetUid())
			}
		})
	})
	if err != nil {
		return nil, apiError(err)
	}
	res.Revision = rev
	return connect.NewResponse(res), nil
}

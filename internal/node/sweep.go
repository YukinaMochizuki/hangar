package node

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// bound is what the store binds to this node at one revision
// (GetNodeInventory): its machines, disks and shares by uid, and the disks
// that may be still to be made here, with what they are made from.
type bound struct {
	machines, disks, shares map[string]bool
	imageDisks              []*nodev1.NodeInventoryDisk
}

// readBound reads what is bound to this node at one revision, which alone
// says an object is gone (docs/decisions/project-move.md).
func (a *Agent) readBound(ctx context.Context) (bound, error) {
	res, err := a.inventory.GetNodeInventory(ctx, connect.NewRequest(&nodev1.GetNodeInventoryRequest{}))
	if err != nil {
		return bound{}, err
	}
	set := func(uids []string) map[string]bool {
		m := make(map[string]bool, len(uids))
		for _, uid := range uids {
			m[uid] = true
		}
		return m
	}
	return bound{
		machines:   set(res.Msg.GetMachineUids()),
		disks:      set(res.Msg.GetDiskUids()),
		shares:     set(res.Msg.GetFileShareUids()),
		imageDisks: res.Msg.GetImageDisks(),
	}, nil
}

// sweep removes what no machine on this node accounts for, and volumes no
// Disk or FileShare bound to it does, then networks nothing uses, and the
// container images nothing uses past the image cache's bounds
// (docs/decisions/node-agent.md). What is bound to the node is read once,
// at one revision (readBound), and is all it removes by. A list it could
// not read stops whatever depends on it: a failed list is never an empty
// one.
// A VM is stopped off the host lock, and what its machine has left goes at
// the first sweep after its stop.
func (a *Agent) sweep(ctx context.Context) error {
	a.host.Lock()
	defer a.host.Unlock()
	// The uploads are read before the custom images are listed: the node
	// takes an upload only of an image it has read, so an upload read here
	// whose image the list does not show is of an image gone.
	var expecting, staged []string
	var serr error
	if a.stager != nil {
		expecting = a.stager.expecting()
		staged, serr = a.stager.staged()
	}
	// The images are listed before what is bound is read: a disk is
	// admitted only from an image not being deleted, so a disk of an image
	// these lists no longer show was stored before them, and the read has
	// it, bound here, or nowhere yet and so to be bound after it.
	images, _, ierr := a.api.ListAll(ctx, registry.Image, client.ListOptions{})
	customImages, _, cerr := a.api.ListAll(ctx, registry.CustomImage, client.ListOptions{})
	b, err := a.readBound(ctx)
	if err != nil {
		return fmt.Errorf("reading what is bound to the node: %w", err)
	}
	mine := b.machines
	pulling := a.puller.keep(mine)
	for uid := range a.netChecked {
		if !mine[uid] {
			delete(a.netChecked, uid)
		}
	}
	for uid := range a.guests.slow {
		if !mine[uid] {
			a.forgetGuest(uid)
		}
	}
	for uid := range a.stops.ended {
		if !mine[uid] {
			delete(a.stops.ended, uid)
		}
	}
	for uid := range a.memoryShares {
		if !mine[uid] {
			a.trackMemory(uid, nil)
		}
	}
	// A ledger its machine's reconcile kept, as the machine had moved, and
	// that no reconcile at the machine's new key took on, as it was gone by
	// then.
	a.credits.keep(mine)
	// A machine being stopped is passed by: its VM still uses its disk and
	// interfaces, and its stop must be the only one.
	gone := func(uid string) bool { return !mine[uid] && !a.stops.running[uid] }

	d := a.cfg.Drivers
	var errs []error
	keep := func(err error) bool {
		errs = append(errs, err)
		return err == nil
	}
	if vms, err := d.Hypervisor.VMs(ctx); keep(err) {
		a.deflateLeft(ctx, vms)
		listed := map[string]bool{}
		for _, vm := range vms {
			listed[vm.MachineUID] = true
			if gone(vm.MachineUID) && !a.backingOff(vm.MachineUID) {
				a.cfg.Log.Info("stopping a VM no machine accounts for", "machine_uid", vm.MachineUID)
				a.beginStop(ctx, vm.MachineUID)
			}
		}
		for uid := range a.stops.failed {
			if !mine[uid] && !listed[uid] {
				delete(a.stops.failed, uid)
			}
		}
	}
	// A pool's slice goes with the last VM in it, whoever stopped it.
	keep(d.Hypervisor.SweepMemoryPools(ctx))
	// A failed stop leaves the VM listed, and DeleteLogs refuses it.
	if logs, err := d.Hypervisor.Logs(ctx); keep(err) {
		for _, uid := range logs {
			if gone(uid) {
				a.cfg.Log.Info("removing a console log no machine accounts for", "machine_uid", uid)
				keep(d.Hypervisor.DeleteLogs(ctx, uid))
			}
		}
	}
	// The TPM key of a machine gone, with no stop of it under way, goes; a
	// stopped machine's is its own reconcile's to remove (stop).
	if keys, err := d.Hypervisor.TPMKeys(ctx); keep(err) {
		for _, uid := range keys {
			if gone(uid) {
				a.cfg.Log.Info("removing a TPM key no machine accounts for", "machine_uid", uid)
				keep(d.Hypervisor.RemoveTPMKey(ctx, uid))
			}
		}
	}
	if ifaces, err := d.Network.Interfaces(ctx); keep(err) {
		done := map[string]bool{}
		for _, i := range ifaces {
			if gone(i.MachineUID) && !done[i.MachineUID] {
				done[i.MachineUID] = true
				a.cfg.Log.Info("removing interfaces no machine accounts for", "machine_uid", i.MachineUID)
				keep(d.Network.DeleteInterfaces(ctx, i.MachineUID))
			}
		}
	}
	if roots, err := d.Storage.Roots(ctx); keep(err) {
		for _, r := range roots {
			if gone(r.MachineUID) {
				a.cfg.Log.Info("removing a root disk no machine accounts for", "machine_uid", r.MachineUID)
				keep(d.Storage.DeleteRoot(ctx, r.MachineUID))
			}
		}
	}

	// A volume is a Disk's, not a machine's: it goes once its Disk is gone.
	// The disk controller removes a deleted Disk's own. A disk image's base
	// goes once no volume is cloned from it, no disk still to be made here
	// is made from it, and no Image not being deleted names its digest: a
	// catalogued image stays ready for its next disk. A CustomImage's goes
	// once no volume is cloned from it, no disk still to be made here was
	// admitted from it, and the image is gone; its capture
	// ends with it, and the snapshot it was captured from goes once the
	// capture no longer needs it.
	if vols, err := d.Storage.Volumes(ctx); keep(err) {
		used := map[string]bool{}
		for _, v := range vols {
			if !b.disks[v.DiskUID] {
				a.cfg.Log.Info("removing a volume no disk accounts for", "disk_uid", v.DiskUID)
				keep(d.Storage.DeleteVolume(ctx, v.DiskUID))
			}
		}
		// Read again: a volume that would not go still holds its base.
		if vols, err := d.Storage.Volumes(ctx); keep(err) && keep(ierr) && keep(cerr) {
			made := map[string]bool{}
			for _, v := range vols {
				made[v.DiskUID] = true
				used[v.Digest] = true
			}
			digests := map[string]string{}
			for _, o := range images {
				img := o.(*storagev1alpha1.Image)
				digest := "sha256:" + img.GetSpec().GetSha256()
				digests[img.GetMetadata().GetName()] = digest
				if img.GetMetadata().GetDeleteTime() == nil {
					used[digest] = true
				}
			}
			// A disk still to be made, bound here or nowhere yet, keeps the
			// base of what it is made from, a custom image's after the image
			// is gone: a disk of a custom image can be made only on the node
			// the image lives on.
			for _, disk := range b.imageDisks {
				if made[disk.GetUid()] {
					continue
				}
				if image := disk.GetImage(); image != "" {
					used[digests[image]] = true
				}
				if ci := disk.GetCustomImageUid(); ci != "" {
					used[driver.CustomImageBase(ci)] = true
				}
			}
			for digest := range a.images.keep(used) {
				used[digest] = true
			}
			live, captured := map[string]bool{}, map[string]bool{}
			for _, o := range customImages {
				ci := o.(*storagev1alpha1.CustomImage)
				if ci.GetMetadata().GetDeleteTime() != nil {
					continue
				}
				uid := ci.GetMetadata().GetUid()
				live[uid], used[driver.CustomImageBase(uid)] = true, true
				captured[uid] = computeapi.CustomImageReadyNow(ci) || computeapi.CustomImageFailed(ci)
			}
			if a.converts != nil {
				a.inspects.keep(live)
				a.converts.keep(live)
			}
			// A deleted image's upload goes, with any chunk being
			// written; its conversion has ended above.
			if a.stager != nil {
				for _, uid := range expecting {
					if !live[uid] {
						a.stager.stop(uid)
					}
				}
				if keep(serr) {
					for _, uid := range staged {
						if !live[uid] {
							a.cfg.Log.Info("removing an upload no custom image accounts for", "image_uid", uid)
							keep(a.stager.remove(uid))
						}
					}
				}
			}
			capturing := a.captures.keep(live)
			if captures, err := d.Storage.Captures(ctx); keep(err) {
				for _, c := range captures {
					if (!live[c.ImageUID] || captured[c.ImageUID]) && !capturing[c.ImageUID] {
						a.cfg.Log.Info("removing a snapshot no custom image needs", "image_uid", c.ImageUID, "disk_uid", c.DiskUID)
						keep(d.Storage.DeleteCapture(ctx, c.ImageUID))
					}
				}
			}
			if bases, err := d.Storage.ImageBases(ctx); keep(err) {
				for _, b := range bases {
					if !used[b] && keep(d.Storage.DeleteImageBase(ctx, b)) {
						a.images.forget(b)
					}
				}
			}
		}
	}

	// A share's volume goes once no share bound to this node is its: a
	// share outlives its server, which holds it. The share controller
	// removes a deleted share's own.
	if vols, err := d.Storage.ShareVolumes(ctx); keep(err) {
		for _, v := range vols {
			if !b.shares[v.ShareUID] {
				a.cfg.Log.Info("removing a volume no file share accounts for", "share_uid", v.ShareUID)
				keep(d.Storage.DeleteShareVolume(ctx, v.ShareUID))
			}
		}
	}

	// What is shared goes once nothing on the host uses it, judged from
	// lists read after the removals above.
	if ifaces, err := d.Network.Interfaces(ctx); keep(err) {
		used := map[string]bool{}
		for _, i := range ifaces {
			used[i.NetworkUID] = true
		}
		if nets, err := d.Network.Networks(ctx); keep(err) {
			onHost := map[string]bool{}
			for _, n := range nets {
				onHost[n.UID] = true
				if !used[n.UID] {
					// Its services go first. One reopened before the
					// network goes is closed by the keep below.
					a.netsvc.services.Close(n.UID)
					if keep(d.Network.DeleteNetwork(ctx, n.UID)) {
						delete(onHost, n.UID)
					}
				}
			}
			a.netsvc.keep(onHost)
		}
	}
	if roots, err := d.Storage.Roots(ctx); keep(err) {
		used := map[string]bool{}
		for _, r := range roots {
			used[r.Digest] = true
		}
		for digest := range pulling {
			used[digest] = true
		}
		_, err := a.evictImages(ctx, used, nil)
		keep(err)
	}
	return errors.Join(errs...)
}

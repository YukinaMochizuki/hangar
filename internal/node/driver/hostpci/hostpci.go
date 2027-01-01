// Package hostpci finds the host's PCI devices its administrator offers VMs,
// and says which can be given to one now (docs/decisions/pci-passthrough.md).
// It reads sysfs alone: every open of a device through VFIO resets it.
package hostpci

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// DefaultSysfs and DefaultIDs are where a host has its devices and their
// models' names.
const (
	DefaultSysfs = "/sys"
	DefaultIDs   = "/usr/share/misc/pci.ids"
)

// vfioDriver is the kernel driver that hands a device to a VM.
const vfioDriver = "vfio-pci"

// bridgeClass starts a PCI bridge's class: one may share a device's IOMMU
// group, and keeps the host's driver.
const bridgeClass = "0x0604"

var (
	addressRE = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	nameRE    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// Offer is a device the administrator offers: the name it goes by and the
// PCI address of the function that names it.
type Offer struct{ Name, Address string }

// ParseOffer parses NAME=ADDRESS, such as gpu0=0000:01:00.0.
func ParseOffer(v string) (Offer, error) {
	name, addr, ok := strings.Cut(v, "=")
	if !ok || !nameRE.MatchString(name) || !IsAddress(addr) {
		return Offer{}, fmt.Errorf("%q is not NAME=ADDRESS, a DNS label and a PCI address in full, such as gpu0=0000:01:00.0", v)
	}
	return Offer{name, addr}, nil
}

// IsAddress reports whether a is a PCI address in full.
func IsAddress(a string) bool { return addressRE.MatchString(a) }

// Host finds a host's offered devices.
type Host struct {
	offers     []Offer
	sysfs, ids string

	mu sync.Mutex
	// models are the names found, by vendor and device id.
	models map[string]string
}

var _ driver.HostDevices = (*Host)(nil)

// New finds the devices offers names, in their order. Empty sysfs and ids
// are DefaultSysfs and DefaultIDs.
func New(offers []Offer, sysfs, ids string) (*Host, error) {
	for i, o := range offers {
		for _, p := range offers[:i] {
			if p.Name == o.Name || p.Address == o.Address {
				return nil, fmt.Errorf("the PCI devices %s=%s and %s=%s are not two", p.Name, p.Address, o.Name, o.Address)
			}
		}
	}
	return &Host{offers: slices.Clone(offers), sysfs: cmp.Or(sysfs, DefaultSysfs), ids: cmp.Or(ids, DefaultIDs), models: map[string]string{}}, nil
}

// HostDevices implements driver.HostDevices.
func (h *Host) HostDevices(context.Context) ([]driver.HostDevice, error) {
	out := make([]driver.HostDevice, 0, len(h.offers))
	for i, o := range h.offers {
		d := driver.HostDevice{PCIDevice: driver.PCIDevice{Name: o.Name, Addresses: []string{o.Address}}}
		if _, err := os.Stat(devicePath(h.sysfs, o.Address)); err != nil {
			d.Problem = fmt.Sprintf("the host has no PCI device at %s", o.Address)
			out = append(out, d)
			continue
		}
		d.Model = h.model(o.Address)
		group, err := Group(h.sysfs, o.Address)
		if err == nil {
			d.Addresses = group.Addresses
			for _, p := range h.offers[:i] {
				if slices.Contains(group.Addresses, p.Address) {
					err = fmt.Errorf("%s is in the IOMMU group of %s, so the two go to one VM: offer one of them alone", o.Address, p.Name)
				}
			}
		}
		if err == nil {
			err = Check(h.sysfs, group.Addresses)
		}
		if err != nil {
			d.Problem = err.Error()
		}
		out = append(out, d)
	}
	return out, nil
}

// IOMMUGroup is the devices only isolated from the host together.
type IOMMUGroup struct {
	// Number names its VFIO device, /dev/vfio/Number.
	Number string
	// Addresses are its functions but bridges.
	Addresses []string
}

// Group reads the IOMMU group of the device at address, which comes first.
func Group(sysfs, address string) (IOMMUGroup, error) {
	link, err := os.Readlink(filepath.Join(devicePath(sysfs, address), "iommu_group"))
	if errors.Is(err, os.ErrNotExist) {
		return IOMMUGroup{}, fmt.Errorf("%s has no IOMMU group: turn the IOMMU on in the host's firmware", address)
	}
	if err != nil {
		return IOMMUGroup{}, err
	}
	entries, err := os.ReadDir(filepath.Join(devicePath(sysfs, address), "iommu_group", "devices"))
	if err != nil {
		return IOMMUGroup{}, err
	}
	g := IOMMUGroup{Number: filepath.Base(link), Addresses: []string{address}}
	for _, e := range entries {
		class, err := attribute(sysfs, e.Name(), "class")
		if err != nil {
			return IOMMUGroup{}, err
		}
		if e.Name() != address && !strings.HasPrefix(class, bridgeClass) {
			g.Addresses = append(g.Addresses, e.Name())
		}
	}
	return g, nil
}

// Check says why no VM can have the device whose functions are addresses, the
// one that names it first: nil if one can.
func Check(sysfs string, addresses []string) error {
	for _, a := range addresses {
		link, err := os.Readlink(filepath.Join(devicePath(sysfs, a), "driver"))
		switch {
		case errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("%s has no driver, not %s: set the host up again and restart it", a, vfioDriver)
		case err != nil:
			return err
		case filepath.Base(link) != vfioDriver:
			return fmt.Errorf("%s is the host's %s driver's, not %s's: set the host up again and restart it", a, filepath.Base(link), vfioDriver)
		}
		answers, err := answers(sysfs, a)
		if err != nil {
			return err
		}
		if !answers {
			return fmt.Errorf("%s does not answer, as a device its reset did not bring back: power the host off and on again", a)
		}
	}
	if len(addresses) == 0 {
		return errors.New("no device")
	}
	// Without one, what a VM did to the device stays for the next.
	if how, err := attribute(sysfs, addresses[0], "reset_method"); err != nil || how == "" {
		return fmt.Errorf("the host cannot reset %s", addresses[0])
	}
	return nil
}

// answers reports whether the device's configuration space reads: one fallen
// off its bus reads all ones.
func answers(sysfs, address string) (bool, error) {
	f, err := os.Open(filepath.Join(devicePath(sysfs, address), "config"))
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	id := make([]byte, 4)
	if _, err := io.ReadFull(f, id); err != nil {
		return false, fmt.Errorf("%s's configuration space: %w", address, err)
	}
	return !bytes.Equal(id, []byte{0xff, 0xff, 0xff, 0xff}), nil
}

func devicePath(sysfs, address string) string {
	return filepath.Join(sysfs, "bus/pci/devices", address)
}

func attribute(sysfs, address, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(devicePath(sysfs, address), name))
	return strings.TrimSpace(string(b)), err
}

// model names the device at address: as pci.ids does, else by its ids.
func (h *Host) model(address string) string {
	vendor, verr := attribute(h.sysfs, address, "vendor")
	device, derr := attribute(h.sysfs, address, "device")
	if verr != nil || derr != nil {
		return ""
	}
	vendor, device = strings.TrimPrefix(vendor, "0x"), strings.TrimPrefix(device, "0x")
	key := vendor + ":" + device
	h.mu.Lock()
	defer h.mu.Unlock()
	if m, ok := h.models[key]; ok {
		return m
	}
	m := "PCI device " + key
	if f, err := os.Open(h.ids); err == nil {
		m = cmp.Or(modelIn(f, vendor, device), m)
		_ = f.Close()
	}
	h.models[key] = m
	return m
}

// modelIn looks a model up in a pci.ids, whose vendors' lines are
// "10de  NVIDIA Corporation", each followed by its devices', a tab before
// them: "NVIDIA Corporation GB206 [GeForce RTX 5060 Ti]".
func modelIn(r io.Reader, vendor, device string) string {
	var maker string
	for sc := bufio.NewScanner(r); sc.Scan(); {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "#") || line == "":
		case !strings.HasPrefix(line, "\t"):
			if maker != "" {
				return ""
			}
			if name, ok := strings.CutPrefix(line, vendor+"  "); ok {
				maker = name
			}
		case maker != "":
			if name, ok := strings.CutPrefix(line, "\t"+device+"  "); ok {
				return maker + " " + name
			}
		}
	}
	return ""
}

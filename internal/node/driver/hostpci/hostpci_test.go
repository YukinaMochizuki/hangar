package hostpci_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostpci"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostpci/hostpcitest"
)

const pciIDs = `# a comment
1022  Advanced Micro Devices, Inc. [AMD]
	2d04  Not this one
10de  NVIDIA Corporation
	22eb  GB206 High Definition Audio Controller
	2d04  GB206 [GeForce RTX 5060 Ti]
		1043 8a11  A board of it [Not this one either]
10ec  Realtek Semiconductor Co., Ltd.
	2d04  Nor this one
`

func find(t *testing.T, root string, offers ...hostpci.Offer) []driver.HostDevice {
	t.Helper()
	ids := filepath.Join(t.TempDir(), "pci.ids")
	if err := os.WriteFile(ids, []byte(pciIDs), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := hostpci.New(offers, root, ids)
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.HostDevices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

var gpu0 = hostpci.Offer{Name: "gpu0", Address: "0000:01:00.0"}

// TestADeviceIsItsWholeGroup: an offered device comes with the rest of its
// IOMMU group, itself first, whichever function names it, but not with the
// bridge above it, which keeps its own driver.
func TestADeviceIsItsWholeGroup(t *testing.T) {
	root := t.TempDir()
	bridge := hostpcitest.Function{Address: "0000:00:01.1", Group: "13", Driver: "pcieport", Class: "0x060400"}
	audio := hostpcitest.Audio
	audio.ResetMethod = "bus"
	hostpcitest.Put(t, root, bridge, hostpcitest.GPU, audio)
	want := []driver.HostDevice{{PCIDevice: driver.PCIDevice{Name: "gpu0", Addresses: []string{"0000:01:00.0", "0000:01:00.1"}}, Model: "NVIDIA Corporation GB206 [GeForce RTX 5060 Ti]"}}
	if got := find(t, root, gpu0); !reflect.DeepEqual(got, want) {
		t.Errorf("found %+v, want %+v", got, want)
	}
	got := find(t, root, hostpci.Offer{Name: "a", Address: "0000:01:00.1"})[0]
	if want := []string{"0000:01:00.1", "0000:01:00.0"}; !reflect.DeepEqual(got.Addresses, want) || got.Problem != "" || got.Model != "NVIDIA Corporation GB206 High Definition Audio Controller" {
		t.Errorf("found %+v, want %q", got, want)
	}
}

// TestADeviceThatCannotBeGivenSaysWhy: each thing that keeps a device from
// every VM is its problem, in words that say what to do about it.
func TestADeviceThatCannotBeGivenSaysWhy(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(gpu, audio *hostpcitest.Function)
		says   string
	}{
		"no IOMMU":              {func(g, _ *hostpcitest.Function) { g.Group = "" }, "turn the IOMMU on"},
		"the host's driver":     {func(g, _ *hostpcitest.Function) { g.Driver = "nouveau" }, "0000:01:00.0 is the host's nouveau driver's"},
		"the other function's":  {func(_, a *hostpcitest.Function) { a.Driver = "snd_hda_intel" }, "0000:01:00.1 is the host's snd_hda_intel driver's"},
		"no driver":             {func(g, _ *hostpcitest.Function) { g.Driver = "" }, "0000:01:00.0 has no driver"},
		"fallen off the bus":    {func(g, _ *hostpcitest.Function) { g.Config = []byte{0xff, 0xff, 0xff, 0xff} }, "power the host off"},
		"its other function so": {func(_, a *hostpcitest.Function) { a.Config = []byte{0xff, 0xff, 0xff, 0xff} }, "0000:01:00.1 does not answer"},
		"no reset":              {func(g, _ *hostpcitest.Function) { g.ResetMethod = "" }, "cannot reset 0000:01:00.0"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			gpu, audio := hostpcitest.GPU, hostpcitest.Audio
			tt.change(&gpu, &audio)
			hostpcitest.Put(t, root, gpu, audio)
			got := find(t, root, gpu0)
			if len(got) != 1 || !strings.Contains(got[0].Problem, tt.says) || got[0].Model == "" {
				t.Errorf("found %+v, want a problem saying %q", got, tt.says)
			}
		})
	}
}

// TestOffersThatAreNotTwo: a device missing from the host is listed with its
// problem, and two offers of one group are one device's, the first's.
func TestOffersThatAreNotTwo(t *testing.T) {
	root := t.TempDir()
	hostpcitest.Put(t, root, hostpcitest.GPU, hostpcitest.Audio)
	got := find(t, root, gpu0, hostpci.Offer{Name: "gpu1", Address: "0000:01:00.1"}, hostpci.Offer{Name: "gpu2", Address: "0000:02:00.0"})
	if len(got) != 3 || got[0].Problem != "" || !strings.Contains(got[1].Problem, "of gpu0") || !strings.Contains(got[2].Problem, "no PCI device at 0000:02:00.0") {
		t.Errorf("found %+v", got)
	}
	if _, err := hostpci.New([]hostpci.Offer{gpu0, {Name: "gpu1", Address: gpu0.Address}}, root, ""); err == nil {
		t.Error("one address is two devices")
	}
	if _, err := hostpci.New([]hostpci.Offer{gpu0, {Name: "gpu0", Address: "0000:02:00.0"}}, root, ""); err == nil {
		t.Error("one name is two devices")
	}
}

// TestAModelNoListNames: a device no pci.ids names is its ids.
func TestAModelNoListNames(t *testing.T) {
	root := t.TempDir()
	gpu := hostpcitest.GPU
	gpu.Device = "0x9999"
	hostpcitest.Put(t, root, gpu)
	if got := find(t, root, gpu0)[0].Model; got != "PCI device 10de:9999" {
		t.Errorf("model %q", got)
	}
}

func TestParseOffer(t *testing.T) {
	if got, err := hostpci.ParseOffer("gpu0=0000:01:00.0"); err != nil || got != gpu0 {
		t.Errorf("parsed %+v, %v", got, err)
	}
	for _, v := range []string{"", "gpu0", "gpu0=", "=0000:01:00.0", "gpu0=01:00.0", "GPU=0000:01:00.0", "gpu0=0000:01:00.8", "gpu0=0000:01:00.0/..", "a b=0000:01:00.0"} {
		if got, err := hostpci.ParseOffer(v); err == nil {
			t.Errorf("%q parsed as %+v", v, got)
		}
	}
}

package zfsstore

import (
	"reflect"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// TestSpaceIsWhatEachVolumeHolds: each machine's root disk and each Disk's
// volume is listed with its size and logicalreferenced, by the uid it is
// marked with; a volume of neither, or marked as another's, is not.
func TestSpaceIsWhatEachVolumeHolds(t *testing.T) {
	f := newFakeZFS(t)
	f.dataset("hangar/roots/m1", propMachine, "m1", "volsize", itoa(10*gib), "referenced", itoa(gib), "logicalreferenced", itoa(3*gib))
	f.dataset("hangar/disks/d1", propDisk, "d1", "volsize", itoa(20*gib), "logicalreferenced", itoa(5*gib))
	f.dataset("hangar/disks/d2", propDisk, "d2", "volsize", itoa(gib), "logicalreferenced", "0")
	// Listed after the one it is marked as.
	f.dataset("hangar/disks/e1", propDisk, "d1", "volsize", itoa(gib), "logicalreferenced", itoa(gib))
	f.dataset("hangar/disks/stray", "volsize", itoa(gib), "logicalreferenced", itoa(gib))
	got, err := f.s.Space(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := driver.Space{
		Roots:   map[string]driver.DiskSpace{"m1": {Size: 10 * gib, Used: 3 * gib}},
		Volumes: map[string]driver.DiskSpace{"d1": {Size: 20 * gib, Used: 5 * gib}, "d2": {Size: gib}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("space %+v, want %+v", got, want)
	}
}

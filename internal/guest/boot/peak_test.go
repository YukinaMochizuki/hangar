package boot

import (
	"errors"
	"testing"
	"time"
)

// fsAt is a filesystem that reads as u, or fails with err, on a clock the
// test moves.
type fsAt struct {
	u   Usage
	err error
	t   time.Time
}

func (f *fsAt) stat() (Usage, error) { return f.u, f.err }

func (f *fsAt) peak() *Peak {
	p := NewPeak(f.stat)
	p.now = func() time.Time { return f.t }
	return p
}

// sample reads u at the clock moved on by d.
func (f *fsAt) sample(p *Peak, d time.Duration, u Usage) {
	f.t = f.t.Add(d)
	f.u = u
	p.Sample()
}

func (f *fsAt) read(t *testing.T, p *Peak, d time.Duration) Usage {
	t.Helper()
	f.t = f.t.Add(d)
	u, err := p.Read()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// The failed box's /workspace: 2.9G of ext4, 196,608 inodes, 113,282 used.
func workspace(used, filesUsed uint64) Usage {
	return Usage{Size: 2970 << 20, Used: used, Files: 196608, FilesUsed: filesUsed}
}

var (
	before = workspace(2<<30, 113282)
	full   = workspace(2<<30+300<<20, 196608)
)

// TestPeakSaysABurstBetweenAsks: a burst of files that runs the
// filesystem out of inodes and is removed between two of the node's asks
// still says it was full, so the disk grows (the go mod download of
// arx-os-lab, 127,449 files into 83,326 free inodes).
func TestPeakSaysABurstBetweenAsks(t *testing.T) {
	f := &fsAt{u: before, t: time.Unix(0, 0)}
	p := f.peak()
	if got := f.read(t, p, 0); got != before {
		t.Fatalf("the first ask: %+v, want %+v", got, before)
	}
	f.sample(p, 5*time.Second, full)
	f.sample(p, 2*time.Second, before)
	if got := f.read(t, p, 8*time.Second); got != full {
		t.Errorf("the ask after the burst: %+v, want the burst's %+v", got, full)
	}
}

// TestPeakIsSaidAgain: an ask's answer the node drops, as before its disk
// settled or when it cannot write what it asks, is said again at its next
// ask; after twice PeakHold it is said no more.
func TestPeakIsSaidAgain(t *testing.T) {
	f := &fsAt{u: before, t: time.Unix(0, 0)}
	p := f.peak()
	f.sample(p, 0, full)
	f.u = before
	for i, d := range []time.Duration{15 * time.Second, 15 * time.Second} {
		if got := f.read(t, p, d); got != full {
			t.Errorf("ask %d after the burst: %+v, want %+v", i+1, got, full)
		}
	}
	for range 8 {
		f.sample(p, 5*time.Second, before)
	}
	if got := f.read(t, p, 0); got != before {
		t.Errorf("an ask %v after the burst: %+v, want %+v", 2*PeakHold+10*time.Second, got, before)
	}
}

// TestPeakAfterSilence: a burst read last more than twice PeakHold ago,
// with nothing read since, is said no more.
func TestPeakAfterSilence(t *testing.T) {
	f := &fsAt{u: before, t: time.Unix(0, 0)}
	p := f.peak()
	f.sample(p, 0, full)
	f.u = before
	if got := f.read(t, p, 2*PeakHold); got != before {
		t.Errorf("an ask %v after the burst: %+v, want %+v", 2*PeakHold, got, before)
	}
}

// TestPeakOfAGrownFilesystem: a filesystem grown since, in bytes or in
// inodes alone, starts over, so it is judged as it is, not by how full it
// was at its old size.
func TestPeakOfAGrownFilesystem(t *testing.T) {
	for what, grown := range map[string]Usage{
		"bytes and inodes": {Size: 6900 << 20, Used: 2 << 30, Files: 458752, FilesUsed: 113282},
		"bytes alone":      {Size: 6900 << 20, Used: 2 << 30, Files: 196608, FilesUsed: 113282},
		"inodes alone":     {Size: 2970 << 20, Used: 2 << 30, Files: 458752, FilesUsed: 113282},
	} {
		t.Run(what, func(t *testing.T) {
			f := &fsAt{u: before, t: time.Unix(0, 0)}
			p := f.peak()
			f.sample(p, time.Second, full)
			f.u = grown
			if got := f.read(t, p, time.Second); got != grown {
				t.Errorf("the ask once grown: %+v, want %+v", got, grown)
			}
		})
	}
}

// TestPeakOfAFailedRead: a sample that cannot read holds nothing and
// drops nothing held; an ask that cannot read says why.
func TestPeakOfAFailedRead(t *testing.T) {
	f := &fsAt{u: before, t: time.Unix(0, 0)}
	p := f.peak()
	f.sample(p, 0, full)
	f.err = errors.New("statfs: EIO")
	f.sample(p, time.Second, Usage{})
	if _, err := p.Read(); err == nil {
		t.Error("an ask that cannot read: no error")
	}
	f.err = nil
	f.u = before
	if got := f.read(t, p, time.Second); got != full {
		t.Errorf("the ask after a failed read: %+v, want the burst's %+v", got, full)
	}
}

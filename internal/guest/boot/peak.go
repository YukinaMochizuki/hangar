package boot

import (
	"sync"
	"time"
)

// PeakEvery is how often hangar-init reads each filesystem between the
// node's asks, which a burst of files filled and emptied in two seconds
// slips between (docs/decisions/disk-autogrow.md).
const PeakEvery = 250 * time.Millisecond

// PeakHold is how long a reading counts toward what Read says: at least
// this long, at most twice it. Two of the node's asks at the least, so an
// answer it drops, or reads before its disk settled, is said again.
const PeakHold = 30 * time.Second

// Peak is a filesystem's usage as the node asks for it: how large it is
// now, and the most of its bytes and of its inodes used in the last
// PeakHold or so. Reading it changes nothing.
type Peak struct {
	stat func() (Usage, error)
	now  func() time.Time
	mu   sync.Mutex
	// cur holds the readings since since; prev, if hasPrev, those of the
	// PeakHold before it. Both are of the filesystem at cur's size.
	cur, prev Usage
	since     time.Time
	held      bool
	hasPrev   bool
}

// NewPeak holds the peak usage of the filesystem stat reads.
func NewPeak(stat func() (Usage, error)) *Peak { return &Peak{stat: stat, now: time.Now} }

// Sample reads the filesystem now. A read that fails holds nothing.
func (p *Peak) Sample() {
	u, err := p.stat()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hold(u, p.now())
}

// Read says the filesystem as it is now, with the most it used in the
// readings held.
func (p *Peak) Read() (Usage, error) {
	u, err := p.stat()
	if err != nil {
		return Usage{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hold(u, p.now())
	out := p.cur
	if p.hasPrev {
		out.Used = max(out.Used, p.prev.Used)
		out.FilesUsed = max(out.FilesUsed, p.prev.FilesUsed)
	}
	return out, nil
}

// hold adds u, read at t. A filesystem grown since starts over, as what
// filled it before says nothing of it now. The caller holds mu.
func (p *Peak) hold(u Usage, t time.Time) {
	switch age := t.Sub(p.since); {
	case !p.held || u.Size != p.cur.Size || u.Files != p.cur.Files:
		p.cur, p.since, p.held, p.hasPrev = u, t, true, false
	case age >= PeakHold:
		p.prev, p.hasPrev = p.cur, age < 2*PeakHold
		p.cur, p.since = u, t
	default:
		p.cur.Used = max(p.cur.Used, u.Used)
		p.cur.FilesUsed = max(p.cur.FilesUsed, u.FilesUsed)
	}
}

// SamplePeaks samples each of peaks every interval, for good.
func SamplePeaks(every time.Duration, peaks []*Peak) {
	t := time.NewTicker(every)
	defer t.Stop()
	for range t.C {
		for _, p := range peaks {
			p.Sample()
		}
	}
}

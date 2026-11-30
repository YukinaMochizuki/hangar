//go:build testbed

package vms

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/node"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/squeeze"
)

const (
	hostPoolCgroup = "/sys/fs/cgroup/hangar.slice/hangar-hostpool.slice"
	machinesCgroup = "/sys/fs/cgroup/hangar.slice"
)

// hostOOMKills is the host's count of the processes any OOM killer of its
// kernel killed, guests' own excluded.
func hostOOMKills(t *testing.T) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/vmstat")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "oom_kill "); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			return n
		}
	}
	return -1
}

// sliceStat is what the host pool's slice holds, anonymous and file
// memory, in MiB, and each unit's memory.current.
func sliceStat() string {
	var parts []string
	if b, err := os.ReadFile(filepath.Join(hostPoolCgroup, "memory.stat")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(l, " "); ok && (k == "anon" || k == "file" || k == "kernel" || k == "shmem") {
				n, _ := strconv.ParseInt(v, 10, 64)
				parts = append(parts, fmt.Sprintf("%s %d", k, n>>20))
			}
		}
	}
	for _, uid := range []string{"hp-a", "hp-b"} {
		parts = append(parts, fmt.Sprintf("%s %d", uid, readMiB(filepath.Join(hostPoolCgroup, "hangar-vm-"+uid+".service"), "memory.current")))
	}
	return strings.Join(parts, ", ")
}

// gatedStart starts spec's VM through the host pool's gate, trying again
// each 200 ms while it waits, and waits for its process's "ready". It
// returns how long the gate held it, and what the host pool's guests had
// of their memory together, each its memory less its balloon, as it was
// let in.
func gatedStart(t *testing.T, h *host, pools *node.MemoryPools, spec driver.VMSpec, hostPool map[string]int64) (time.Duration, int64) {
	t.Helper()
	ctx := context.Background()
	before := strings.Count(stdoutOf(t, spec.MachineUID), "ready\n")
	start := time.Now()
	why := ""
	for {
		ok, w, err := pools.Start(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			break
		}
		if why == "" {
			why = w
			t.Logf("%s waits: %s", spec.MachineUID, why)
		}
		if time.Since(start) > 3*time.Minute {
			t.Fatalf("%s still waits after 3 minutes: %s", spec.MachineUID, w)
		}
		time.Sleep(200 * time.Millisecond)
	}
	waited := time.Since(start)
	var had int64
	for uid, memory := range hostPool {
		had += sizeOf(h, uid, memory)
	}
	ready(t, spec.MachineUID)
	waitReady(t, spec.MachineUID, before+1)
	return waited, had
}

// TestTheHostPoolTakesOnlyRoomNoOneHolds: on a host of 8 GiB for guests,
// two burstable containers of 4 GiB, 2 GiB of each reserved, of two
// tenants, share the host pool beside a Standard one of 2 GiB, the agent's
// memory pools keeping them (node.MemoryPools). (a) The burstable ones
// write and read files at disk speed while the Standard one takes 1.5 GiB:
// they grow past their reservations into the 2 GiB no one reserved, what
// the host pool's guests have and the Standard memory never pass 8 GiB, no
// VM is killed, nor any guest's process, and the host pool never reaches
// its slice's limit. (c) Meanwhile the Standard one's vCPUs never wait more
// than 100 ms. (b) With the burstable ones reading on, a second Standard
// one of 2 GiB starts where only that room is free: it waits until their
// balloons have taken them down to their reservations, then boots and takes
// its memory, with no OOM kill anywhere on the host and no guest's process
// killed.
func TestTheHostPoolTakesOnlyRoomNoOneHolds(t *testing.T) {
	h := newHost(t)
	ctx := context.Background()
	const allocMiB = 8192
	burst := []string{"hp-a", "hp-b"}
	hostPool := map[string]int64{"hp-a": 4096, "hp-b": 4096}
	specs := map[string]driver.VMSpec{}
	for _, uid := range burst {
		spec := poolMachine(t, h, uid, 6)
		spec.VCPUs, spec.MemoryMiB, spec.MemoryPool, spec.ReservedMiB = 2, 4096, &driver.MemoryPool{Name: driver.HostPool}, 2048
		specs[uid] = spec
	}
	for _, uid := range []string{"hp-d", "hp-e"} {
		spec := poolMachine(t, h, uid, 3)
		spec.VCPUs, spec.MemoryMiB = 2, 2048
		specs[uid] = spec
	}
	t.Cleanup(func() {
		for uid := range specs {
			_ = h.hv.Stop(ctx, uid)
		}
		_ = h.hv.SweepMemoryPools(ctx)
	})

	pools := node.NewMemoryPools(h.hv, allocMiB, slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	pools.Want("hp-d", "", 0, 2048, 2048)
	for _, uid := range burst {
		pools.Want(uid, driver.HostPool, 0, 4096, 2048)
	}
	wctx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { pools.Run(wctx) })
	defer func() { stop(); wg.Wait() }()
	for _, uid := range []string{"hp-d", "hp-a", "hp-b"} {
		if waited, _ := gatedStart(t, h, pools, specs[uid], hostPool); waited > time.Second {
			t.Errorf("%s waited %v to start, with room for it", uid, waited)
		}
	}
	for _, uid := range burst {
		t.Logf("%s's process started with %d MiB, after %s", uid, sizeOf(h, uid, 4096), balloonWait(t, uid))
	}

	// What the host pool's guests have and the Standard memory running, at
	// most, every 200 ms.
	var outside, most atomic.Int64
	outside.Store(2048)
	sizes := map[string]*atomic.Int64{"hp-a": {}, "hp-b": {}}
	sample, stopSample := context.WithCancel(ctx)
	var sampled sync.WaitGroup
	sampled.Go(func() {
		for sample.Err() == nil {
			a, b := sizeOf(h, "hp-a", 4096), sizeOf(h, "hp-b", 4096)
			if a >= 0 && b >= 0 {
				most.Store(max(most.Load(), a+b+outside.Load()))
				sizes["hp-a"].Store(max(sizes["hp-a"].Load(), a))
				sizes["hp-b"].Store(max(sizes["hp-b"].Load(), b))
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
	defer func() { stopSample(); sampled.Wait() }()
	// The least room the host pool's slice had under its limit, every 20 ms,
	// and what it held and was held to whenever it reached it.
	var headroom atomic.Int64
	headroom.Store(1 << 40)
	sampled.Go(func() {
		maxes := int64(0)
		for sample.Err() == nil {
			cur, limit := readMiB(hostPoolCgroup, "memory.current"), readMiB(hostPoolCgroup, "memory.max")
			if cur >= 0 && limit >= 0 && limit-cur < headroom.Load() {
				headroom.Store(limit - cur)
				if limit-cur < 64 {
					t.Logf("the host pool's slice %d MiB under its limit, %d of %d; %s", limit-cur, cur, limit, sliceStat())
				}
			}
			if ev, err := os.ReadFile(filepath.Join(hostPoolCgroup, "memory.events")); err == nil {
				for _, l := range strings.Split(string(ev), "\n") {
					if v, ok := strings.CutPrefix(l, "max "); ok {
						if n, _ := strconv.ParseInt(v, 10, 64); n > maxes {
							maxes = n
							t.Logf("the host pool's slice reached its limit: %d MiB held of %d; a %d, b %d MiB; %s", cur, limit, sizeOf(h, "hp-a", 4096), sizeOf(h, "hp-b", 4096), sliceStat())
						}
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	oomBefore := hostOOMKills(t)
	sliceBefore := cgroupEvents(t, machinesCgroup)

	// (a), (c): disk-speed page cache in the burstable ones, anonymous
	// memory in the Standard one, a ticker on each vCPU.
	offsets := map[string]int{}
	killsBefore := map[string]string{}
	for _, uid := range []string{"hp-a", "hp-b", "hp-d"} {
		for _, cpu := range []string{"0", "1"} {
			inBackground(t, uid, "taskset -c "+cpu+" memhog tick || memhog tick")
		}
		offsets[uid] = len(stdoutOf(t, uid))
		killsBefore[uid] = guestOOMKills(t, h, uid)
	}
	start := time.Now()
	inBackground(t, "hp-d", "memhog 1500")
	var fills sync.WaitGroup
	for _, uid := range burst {
		fills.Go(func() {
			inGuest(t, uid, "dd if=/dev/zero of=/cache bs=1M count=3500 2>/dev/null && sync && echo 3 > /proc/sys/vm/drop_caches && "+
				"cat /cache >/dev/null && cat /cache >/dev/null", 10*time.Minute)
		})
	}
	fills.Wait()
	took := time.Since(start)
	time.Sleep(2 * node.DefaultSqueezePoll)
	ev := cgroupEvents(t, hostPoolCgroup)
	late := map[string]int{}
	for _, uid := range []string{"hp-a", "hp-b", "hp-d"} {
		late[uid] = mostLate(stdoutOf(t, uid)[offsets[uid]:])
	}
	t.Logf("(a) the burstable ones wrote and read 3500 MiB twice in %v: at most a %d, b %d MiB; with the Standard memory at most %d MiB of %d; host pool %d MiB, its slice's peak %d, events %v; ticks late at most %v ms",
		took.Round(time.Second), sizes["hp-a"].Load(), sizes["hp-b"].Load(), most.Load(), allocMiB, pools.HostPoolSizeMiB(),
		readMiB(hostPoolCgroup, "memory.peak"), ev, late)
	for _, uid := range burst {
		if sizes[uid].Load() <= 2048+squeeze.DeadbandMiB {
			t.Errorf("(a) %s had at most %d MiB, never past its reservation into the room no one reserved", uid, sizes[uid].Load())
		}
	}
	if most.Load() > allocMiB {
		t.Errorf("(a) the host pool's guests and the Standard memory reached %d MiB, past the host's %d", most.Load(), allocMiB)
	}
	if ev["max"] != 0 || ev["oom"] != 0 || ev["oom_group_kill"] != 0 {
		t.Errorf("(a) the host pool reached its slice's limit: %v", ev)
	}
	for _, uid := range []string{"hp-a", "hp-b", "hp-d"} {
		if !unitActive(uid) {
			t.Fatalf("(a) %s's VM is gone", uid)
		}
		if k := guestOOMKills(t, h, uid); k != killsBefore[uid] {
			t.Errorf("(a) %s's guest killed: %s, before %s", uid, k, killsBefore[uid])
		}
	}
	if late["hp-d"] < 0 || late["hp-d"] > 100 {
		t.Errorf("(c) the Standard one's vCPUs waited up to %d ms, want at most 100", late["hp-d"])
	}

	// (b) The burstable ones reading on, a second Standard one starts.
	for _, uid := range burst {
		inBackground(t, uid, "while [ ! -e /dev/shm/stop ]; do cat /cache >/dev/null; done")
	}
	time.Sleep(2 * node.DefaultSqueezePoll)
	from := sizeOf(h, "hp-a", 4096) + sizeOf(h, "hp-b", 4096)
	pools.Want("hp-e", "", 0, 2048, 2048)
	waited, had := gatedStart(t, h, pools, specs["hp-e"], hostPool)
	outside.Store(4096)
	t.Logf("(b) the second Standard one waited %v, the host pool's guests from %d to %d MiB as it was let in; host pool %d MiB",
		waited.Round(100*time.Millisecond), from, had, pools.HostPoolSizeMiB())
	if had > allocMiB-4096 {
		t.Errorf("(b) let in with the host pool's guests at %d MiB, past the %d left", had, allocMiB-4096)
	}
	inBackground(t, "hp-e", "memhog 1500")
	deadline := time.Now().Add(2 * time.Minute)
	for !strings.Contains(stdoutOf(t, "hp-e"), "held 1500") {
		if time.Now().After(deadline) || !unitActive("hp-e") {
			t.Fatalf("(b) the second Standard one never held its 1500 MiB (VM up: %t)", unitActive("hp-e"))
		}
		time.Sleep(500 * time.Millisecond)
	}
	time.Sleep(2 * node.DefaultSqueezePoll)
	for _, uid := range burst {
		inGuest(t, uid, "touch /dev/shm/stop", time.Minute)
	}
	stopSample()
	sampled.Wait()
	ev = cgroupEvents(t, hostPoolCgroup)
	slice := cgroupEvents(t, machinesCgroup)
	t.Logf("(b) with both Standard ones: a %d, b %d MiB; at most %d MiB of %d; the host pool's slice at least %d MiB under its limit, events %v; hangar.slice events %v (before %v); host OOM kills %d (before %d)",
		sizeOf(h, "hp-a", 4096), sizeOf(h, "hp-b", 4096), most.Load(), allocMiB, headroom.Load(), ev, slice, sliceBefore, hostOOMKills(t), oomBefore)
	if most.Load() > allocMiB {
		t.Errorf("(b) the host pool's guests and the Standard memory reached %d MiB, past the host's %d", most.Load(), allocMiB)
	}
	if ev["max"] != 0 || ev["oom"] != 0 || ev["oom_group_kill"] != 0 {
		t.Errorf("(b) the host pool reached its slice's limit: %v", ev)
	}
	if slice["oom_kill"] != sliceBefore["oom_kill"] || slice["oom_group_kill"] != sliceBefore["oom_group_kill"] || hostOOMKills(t) != oomBefore {
		t.Errorf("(b) an OOM kill on the host: hangar.slice %v (before %v), host %d (before %d)", slice, sliceBefore, hostOOMKills(t), oomBefore)
	}
	for _, uid := range []string{"hp-a", "hp-b", "hp-d", "hp-e"} {
		if !unitActive(uid) {
			t.Errorf("(b) %s's VM is gone", uid)
			continue
		}
		if k, was := guestOOMKills(t, h, uid), killsBefore[uid]; uid != "hp-e" && k != was {
			t.Errorf("(b) %s's guest killed: %s, before %s", uid, k, was)
		}
	}
}

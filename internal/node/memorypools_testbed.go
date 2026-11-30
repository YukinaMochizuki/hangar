//go:build testbed

package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jonboulle/clockwork"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/squeeze"
)

// MemoryPools runs the agent's memory pools and the host pool's gate with
// no apiserver, for the L4 tests; hangar-node is never built with the
// testbed tag.
type MemoryPools struct{ a *Agent }

// NewMemoryPools keeps the memory pools of hv, a host of memoryMiB for
// guests.
func NewMemoryPools(hv driver.Hypervisor, memoryMiB int64, log *slog.Logger) *MemoryPools {
	a := &Agent{
		cfg: Config{
			Name: "testbed", Clock: clockwork.NewRealClock(), Log: log, SqueezePoll: DefaultSqueezePoll,
			Drivers: &Drivers{Hypervisor: hv},
			Host: func() (*computev1alpha1.NodeResources, error) {
				return &computev1alpha1.NodeResources{Cpu: "1", Memory: fmt.Sprintf("%dMi", memoryMiB)}, nil
			},
			Reserved: &computev1alpha1.NodeResources{},
		},
		memoryShares: map[string]memoryShare{}, squeezer: squeeze.NewSqueezer(), gate: newHostGate(),
		poolReads: &poolReads{pools: map[string]poolRead{}}, metrics: newAgentMetrics(),
	}
	return &MemoryPools{a: a}
}

// Want has the machine uid wanted running with memoryMiB, reservedMiB of it
// reserved, in pool: none for "", the host pool for driver.HostPool, or a
// tenant's of sizeMiB.
func (p *MemoryPools) Want(uid, pool string, sizeMiB, memoryMiB, reservedMiB int64) {
	s := memoryShare{key: controller.Key{Project: "testbed", Name: uid}, memoryMiB: memoryMiB, reservedMiB: reservedMiB}
	if pool != "" {
		s.pool = &driver.MemoryPool{Name: pool, SizeMiB: sizeMiB}
	}
	p.a.host.Lock()
	defer p.a.host.Unlock()
	p.a.trackMemory(uid, &s)
}

// Forget has the machine uid wanted running no more.
func (p *MemoryPools) Forget(uid string) {
	p.a.host.Lock()
	defer p.a.host.Unlock()
	p.a.trackMemory(uid, nil)
}

// Start starts spec's VM as the agent does, through the host pool's gate:
// false, and why, while it waits for its room.
func (p *MemoryPools) Start(ctx context.Context, spec driver.VMSpec) (bool, string, error) {
	p.a.host.Lock()
	defer p.a.host.Unlock()
	obs, err := p.a.admitStart(ctx, &spec, nil)
	if errors.Is(err, controller.ErrWaiting) && obs != nil && len(obs.conds) > 0 {
		return false, obs.conds[0].GetReason() + ": " + obs.conds[0].GetMessage(), nil
	}
	if err != nil {
		return false, "", err
	}
	err = p.a.cfg.Drivers.Hypervisor.Start(ctx, spec)
	p.a.gate.started(spec.MachineUID)
	return err == nil, "", err
}

// Run squeezes the pools as the agent does until ctx ends.
func (p *MemoryPools) Run(ctx context.Context) { p.a.squeezeLoop(ctx) }

// HostPoolSizeMiB is the host pool's size as the last squeeze worked it out.
func (p *MemoryPools) HostPoolSizeMiB() int64 {
	p.a.gate.mu.Lock()
	defer p.a.gate.mu.Unlock()
	return p.a.gate.sizeMiB
}

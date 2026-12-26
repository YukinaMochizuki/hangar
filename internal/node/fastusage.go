package node

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// fastUsagePoll is how often the machines of a project asked for fast are
// sampled, and fastUsageKept how long after the last such ask they still
// are: an asker that is gone, however it went, ends the sampling by no
// longer asking.
const (
	fastUsagePoll = 2 * time.Second
	fastUsageKept = 10 * time.Second
)

// fastUsage is a second sampler, of the projects asked for fast alone. It
// keeps its own usages, so neither a machine's own usage nor the CPU pools
// nor the credits are read any differently for it.
type fastUsage struct {
	mu sync.Mutex
	// projects are those asked for fast lately.
	projects map[string]*fastProject
	// usages is what its passes read, of those projects; empty when none is
	// asked for.
	usages *usages
	// asked wakes fastUsageLoop.
	asked chan struct{}
}

type fastProject struct {
	// until is when it is sampled fast no longer.
	until time.Time
	// passes is how many passes it was sampled in: the first has only what
	// a rate is measured from.
	passes int
}

func newFastUsage() *fastUsage {
	return &fastUsage{projects: map[string]*fastProject{}, usages: newUsages(), asked: make(chan struct{}, 1)}
}

// ask has project sampled fast until fastUsageKept after at.
func (f *fastUsage) ask(project string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.projects[project]
	if p == nil {
		p = &fastProject{}
		f.projects[project] = p
	}
	p.until = at.Add(fastUsageKept)
	select {
	case f.asked <- struct{}{}:
	default:
	}
}

// due is the projects to sample at, and the usages to sample them into:
// new ones once there is no project left to.
func (f *fastUsage) due(at time.Time) ([]string, *usages) {
	f.mu.Lock()
	defer f.mu.Unlock()
	maps.DeleteFunc(f.projects, func(_ string, p *fastProject) bool { return !at.Before(p.until) })
	if len(f.projects) == 0 {
		f.usages = newUsages()
	}
	return slices.Collect(maps.Keys(f.projects)), f.usages
}

// passed records that projects were sampled once more.
func (f *fastUsage) passed(projects []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, name := range projects {
		if p := f.projects[name]; p != nil {
			p.passes++
		}
	}
}

// ready is what project was sampled into, once a pass of it measured a
// rate; else nil.
func (f *fastUsage) ready(project string) *usages {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.projects[project]; p == nil || p.passes < 2 {
		return nil
	}
	return f.usages
}

// fastUsageLoop samples the projects asked for fast, every fastUsagePoll
// for as long as any is.
func (a *Agent) fastUsageLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.fast.asked:
		}
		ticker := a.cfg.Clock.NewTicker(fastUsagePoll)
		for a.sampleFastUsage(ctx) {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return
			case <-ticker.Chan():
			}
		}
		ticker.Stop()
	}
}

// sampleFastUsage samples the machines of the projects asked for fast, and
// says whether there are any such projects.
func (a *Agent) sampleFastUsage(ctx context.Context) bool {
	projects, u := a.fast.due(a.cfg.Clock.Now())
	if len(projects) == 0 {
		return false
	}
	u.only(projects, a.usages)
	if a.sampleInto(ctx, u, fastUsagePoll, func(vm driver.VM) bool { return slices.Contains(projects, projectOf(vm)) }) {
		a.fast.passed(projects)
	}
	return true
}

// only has u count nothing but projects, with their disks and the space of
// each as from has them: the storage is not asked more often for a project
// sampled fast.
func (u *usages) only(projects []string, from *usages) {
	from.mu.Lock()
	space, spaceAt, owners := from.space, from.spaceAt, maps.Clone(from.owners)
	from.mu.Unlock()
	maps.DeleteFunc(owners, func(_ string, o diskOwner) bool { return !slices.Contains(projects, o.project) })
	u.mu.Lock()
	defer u.mu.Unlock()
	u.space, u.spaceAt, u.owners = space, spaceAt, owners
	maps.DeleteFunc(u.projects, func(name string, _ *projectUsage) bool { return !slices.Contains(projects, name) })
}

// projectOf is the project of vm's machine.
func projectOf(vm driver.VM) string {
	project, _, _ := strings.Cut(vm.Machine, "/")
	return project
}

// sampledFast is res, a project's usage, with the latest of it and of its
// machines as fast, the fast sampler's, has them.
func sampledFast(res, fast *nodev1.ProjectUsageResponse) *nodev1.ProjectUsageResponse {
	if fast.GetLatest() == nil {
		return res
	}
	res.Latest = fast.GetLatest()
	have := map[string]*nodev1.ProjectMachineUsage{}
	for _, m := range res.GetMachines() {
		m.Latest = nil
		have[m.GetMachineUid()] = m
	}
	for _, m := range fast.GetMachines() {
		m.Points = nil
		if old := have[m.GetMachineUid()]; old != nil {
			old.Latest = m.GetLatest()
			continue
		}
		res.Machines = append(res.Machines, m)
	}
	return res
}

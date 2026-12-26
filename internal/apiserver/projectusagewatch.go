package apiserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/auth"
)

const (
	// usageWatchInterval is how often a watch of a project's usage answers,
	// as often as the nodes sample; fastUsageWatchInterval in a project
	// whose spec.fast_usage_sampling is set, whose machines the nodes
	// sample that often for as long as they are asked to.
	usageWatchInterval     = 10 * time.Second
	fastUsageWatchInterval = 2 * time.Second
	// usageNodeQuiet is how long a watch does not ask a node again that let
	// an ask run out its time, so one that hangs does not hold up every
	// message.
	usageNodeQuiet = 10 * time.Second
)

// WatchProjectUsage answers ProjectUsage again at each interval, each
// message with the minutes finished since the last. The project is read
// again for each: a change of its setting holds from the next message, and
// so does one of its machines or of what the caller may get.
func (h projectCapabilities) WatchProjectUsage(ctx context.Context, req *connect.Request[tenancyv1alpha1.WatchProjectUsageRequest], stream *connect.ServerStream[tenancyv1alpha1.WatchProjectUsageResponse]) error {
	s := h.s
	name := req.Msg.GetProject()
	p, project, err := s.projectToRead(ctx, name)
	if err != nil {
		return err
	}
	auth.Recheck(ctx, func(ctx context.Context) error {
		_, err := s.mayReadProjectUsage(ctx, name)
		return err
	})
	w := &usageWatch{
		s: s, p: p, tenant: project.GetSpec().GetTenant(), project: name,
		calls: map[string]*nodeCall{}, quietUntil: map[string]time.Time{},
	}
	defer w.release()
	var (
		since    *timestamppb.Timestamp
		interval time.Duration
	)
	ticker := s.clock.NewTicker(usageWatchInterval)
	defer ticker.Stop()
	for {
		every := usageWatchInterval
		if project.GetSpec().GetFastUsageSampling() {
			every = fastUsageWatchInterval
		}
		if every != interval {
			ticker.Reset(every)
		}
		first := interval == 0
		interval = every
		view, err := s.projectView(ctx, name)
		if err != nil {
			return apiError(err)
		}
		view.nodes, err = w.ask(ctx, &nodev1.ProjectUsageRequest{
			Project: name, Since: since, Fast: interval == fastUsageWatchInterval,
		}, min(interval, s.projectUsageTimeout))
		if err != nil && (first || ctx.Err() != nil) {
			// Once it is open, a watch the tenant has no call left for at one
			// node goes on without that node.
			return err
		}
		usage := view.answer(func(kind string) bool { return s.readsKindIn(p, kind, name) })
		if n := len(usage.GetPoints()); n > 0 {
			since = usage.GetPoints()[n-1].GetTime()
		}
		if err := stream.Send(&tenancyv1alpha1.WatchProjectUsageResponse{Usage: usage, Interval: durationpb.New(interval)}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.Chan():
		}
		if p, project, err = s.projectToRead(ctx, name); err != nil {
			return err
		}
	}
}

// usageWatch is one watch of a project's usage: the call it holds at each
// node connected, one of the tenant's machine_calls, for as long as it
// lasts.
type usageWatch struct {
	s               *Server
	p               auth.Principal
	tenant, project string

	// mu guards the maps, by node. quietUntil is when a node that let an
	// ask run out its time is asked again.
	mu         sync.Mutex
	calls      map[string]*nodeCall
	quietUntil map[string]time.Time
}

// ask asks every node for req, given timeout each.
func (w *usageWatch) ask(ctx context.Context, req *nodev1.ProjectUsageRequest, timeout time.Duration) (map[string]*nodev1.ProjectUsageResponse, error) {
	return w.s.askNodesProjectUsage(ctx, w.project, projectUsageAsks, func(node string) (*nodev1.ProjectUsageResponse, error) {
		call, err := w.call(ctx, node)
		if err != nil {
			return nil, err
		}
		used, err := call.projectUsage(ctx, req, timeout)
		if connect.CodeOf(err) == connect.CodeDeadlineExceeded && ctx.Err() == nil {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.quietUntil[node] = w.s.clock.Now().Add(usageNodeQuiet)
		}
		return used, err
	})
}

// call is the call the watch holds at node, begun again if the node's
// connection dropped.
func (w *usageWatch) call(ctx context.Context, node string) (*nodeCall, error) {
	w.mu.Lock()
	held, quiet := w.calls[node], w.s.clock.Now().Before(w.quietUntil[node])
	w.mu.Unlock()
	if quiet {
		return nil, errors.New("the node let the last ask run out its time")
	}
	if held != nil && !held.tunnel.Closed() {
		return held, nil
	}
	if held != nil {
		held.release()
	}
	call, err := w.s.callNode(ctx, w.p, w.tenant, node, usageOfProject(w.project))
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		delete(w.calls, node)
		return nil, err
	}
	w.calls[node] = call
	return call, nil
}

func (w *usageWatch) release() {
	for _, call := range w.calls {
		call.release()
	}
}

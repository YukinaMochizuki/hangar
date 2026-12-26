package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"sigs.k8s.io/yaml"

	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
)

func (a *app) projectUsageCmd() *cobra.Command {
	var (
		output string
		watch  bool
	)
	cmd := &cobra.Command{
		Use:   "usage [NAME]",
		Short: "Show what a project's machines and disks use now, and used over the last hour",
		Long: `Show what a project's machines and disks use, the context's project when NAME
is not given: CPU, memory, disk and network throughput, disk space and
pressure, for the project and for each running machine.

NOW is the last sample, taken every ten seconds, and HOUR MEAN and HOUR MAX
are of the last hour's minutes, those of machines stopped or deleted since
included. LEFT OUT says how many running machines, or nodes, the NOW value
does not count, as they do not say theirs; a ? is a value nothing says.

A container's memory and disk space are what its guest says it uses. A
virtual machine's are what it holds on its host and on the storage, its page
cache and what it deleted included, and it has no pressure. Network counts
traffic between the project's own machines too, once sent and once received.
Pressure is the share of the time some task waited, of the machine that
waited the most.

-o json prints the answer whole, every minute's point included.

--watch prints it again with each new sample until interrupted: every ten
seconds, or every two in a project a platform administrator has set
spec.fastUsageSampling on, whose machines are sampled that often while
someone watches. With -o json it prints one JSON object a line, the first
with the whole hour and each later one with the minutes finished since.`,
		Example: "  hangar project usage\n  hangar project usage web -o json\n  hangar project usage web --watch",
		Args:    args(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "" && output != "json" && output != "yaml" {
				return usageErr("usage prints a table, json or yaml, not %q", output)
			}
			if watch && output == "yaml" {
				return usageErr("--watch prints a table or json, not yaml")
			}
			c, err := a.current()
			if err != nil {
				return err
			}
			name, err := a.limitsProject(args, c)
			if err != nil {
				return err
			}
			creds, err := a.credentials(c)
			if err != nil {
				return err
			}
			hc, base := a.httpClient(c)
			usage := tenancyv1alpha1connect.NewProjectCapabilityServiceClient(hc, base, connect.WithInterceptors(creds))
			if watch {
				return a.watchProjectUsage(cmd, usage, name, output == "json")
			}
			res, err := usage.ProjectUsage(cmd.Context(), connect.NewRequest(&tenancyv1alpha1.ProjectUsageRequest{Project: name}))
			if err != nil {
				return err
			}
			if output != "" {
				return printMessage(cmd.OutOrStdout(), output, res.Msg)
			}
			return printProjectUsage(cmd.OutOrStdout(), name, res.Msg, a.opts.Now())
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "json or yaml")
	cmd.Flags().BoolVarP(&watch, "watch", "w", false, "print it again with each new sample, until interrupted")
	return cmd
}

// clearScreen has a terminal start over at its top.
const clearScreen = "\x1b[H\x1b[2J"

func (a *app) watchProjectUsage(cmd *cobra.Command, usage tenancyv1alpha1connect.ProjectCapabilityServiceClient, name string, js bool) error {
	stream, err := usage.WatchProjectUsage(cmd.Context(), connect.NewRequest(&tenancyv1alpha1.WatchProjectUsageRequest{Project: name}))
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	out := cmd.OutOrStdout()
	between := "\n"
	if _, ok := terminalOf(out); ok {
		between = clearScreen
	}
	var (
		hour []*usagePoint
		// unread is how many nodes hour is without.
		unread int32
	)
	for first := true; stream.Receive(); first = false {
		m := stream.Msg()
		if js {
			raw, err := protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(m)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, string(raw)); err != nil {
				return err
			}
			continue
		}
		if !first || between == clearScreen {
			if _, err := io.WriteString(out, between); err != nil {
				return err
			}
		}
		if n := m.GetUsage().GetNodesUnread(); n >= unread {
			unread = n
		} else if whole, err := usage.ProjectUsage(cmd.Context(), connect.NewRequest(&tenancyv1alpha1.ProjectUsageRequest{Project: name})); err == nil {
			// A node is read again, whose minutes no message has. If this
			// fails, the next message tries again.
			hour, unread = fuller(hour, whole.Msg.GetPoints()), whole.Msg.GetNodesUnread()
		}
		hour = withMinutes(hour, m.GetUsage().GetPoints())
		m.GetUsage().Points = hour
		if _, err := fmt.Fprintf(out, "every %s, ", m.GetInterval().AsDuration()); err != nil {
			return err
		}
		if err := printProjectUsage(out, name, m.GetUsage(), a.opts.Now()); err != nil {
			return err
		}
	}
	return stream.Err()
}

// withMinutes is hour with the points later than its own, its last 60: a
// watch's messages after the first have only the minutes since.
func withMinutes(hour, later []*usagePoint) []*usagePoint {
	for _, p := range later {
		if n := len(hour); n == 0 || p.GetTime().AsTime().After(hour[n-1].GetTime().AsTime()) {
			hour = append(hour, p)
		}
	}
	return hour[max(0, len(hour)-60):]
}

// fuller is the minutes of either, oldest first, each as the one that leaves
// out fewer nodes has it: a node that restarted no longer has what it said
// before.
func fuller(hour, again []*usagePoint) []*usagePoint {
	minutes := map[time.Time]*usagePoint{}
	for _, p := range slices.Concat(hour, again) {
		at := p.GetTime().AsTime()
		if have := minutes[at]; have == nil || p.GetCpus().GetNodesMissing() <= have.GetCpus().GetNodesMissing() {
			minutes[at] = p
		}
	}
	var out []*usagePoint
	for _, at := range slices.SortedFunc(maps.Keys(minutes), time.Time.Compare) {
		out = append(out, minutes[at])
	}
	return out
}

// printMessage prints a message that is no object, as json or yaml, its
// zero counts written so a script reads 0 rather than null.
func printMessage(w io.Writer, output string, m proto.Message) error {
	raw, err := protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(m)
	if err != nil {
		return err
	}
	if output == "yaml" {
		if raw, err = yaml.JSONToYAML(raw); err != nil {
			return err
		}
		_, err = w.Write(raw)
		return err
	}
	js, err := json.MarshalIndent(json.RawMessage(raw), "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(js))
	return err
}

type (
	usagePoint = tenancyv1alpha1.ProjectUsagePoint
	usageTotal = tenancyv1alpha1.ProjectUsageTotal
)

// usageRow is one value of a project's usage as it prints: used, of size if
// it is of anything.
type usageRow struct {
	name string
	used func(*usagePoint) *usageTotal
	text func(float64) string

	size     func(*usagePoint) *usageTotal
	sizeText func(float64) string
}

var usageRows = []usageRow{
	{"cpu", (*usagePoint).GetCpus, cpusText, (*usagePoint).GetVcpus, vcpusText},
	{"container memory", (*usagePoint).GetGuestUsedMemory, bytesText, (*usagePoint).GetGuestUsedMemoryLimit, bytesText},
	{"vm memory", (*usagePoint).GetHostHeldMemory, bytesText, (*usagePoint).GetHostHeldMemoryLimit, bytesText},
	{"disk read", (*usagePoint).GetDiskReadBytes, rateText, nil, nil},
	{"disk write", (*usagePoint).GetDiskWriteBytes, rateText, nil, nil},
	{"network in", (*usagePoint).GetNetworkReceiveBytes, rateText, nil, nil},
	{"network out", (*usagePoint).GetNetworkTransmitBytes, rateText, nil, nil},
	{"container disk space", (*usagePoint).GetFilesystemUsed, bytesText, (*usagePoint).GetFilesystemSize, bytesText},
	{"other disk space", (*usagePoint).GetStorageUsed, bytesText, (*usagePoint).GetStorageSize, bytesText},
	{"cpu pressure", (*usagePoint).GetCpuPressure, shareText, nil, nil},
	{"memory pressure", (*usagePoint).GetMemoryPressure, shareText, nil, nil},
	{"io pressure", (*usagePoint).GetIoPressure, shareText, nil, nil},
}

func cpusText(v float64) string  { return fmt.Sprintf("%.2f", v) }
func vcpusText(v float64) string { return countOf(int32(v), "vCPU") }
func bytesText(v float64) string { return humanBytes(int64(v)) }
func rateText(v float64) string  { return humanBytes(int64(v)) + "/s" }
func shareText(v float64) string { return fmt.Sprintf("%.1f%%", 100*v) }

// known is a value as it prints, "?" when nothing says it.
func known(t *usageTotal, text func(float64) string) string {
	if t == nil || t.Value == nil {
		return "?"
	}
	return text(t.GetValue())
}

// countOf is n things in words, such as 2 machines.
func countOf(n int32, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// leftOut is what a total does not count, "-" for nothing.
func leftOut(t *usageTotal) string {
	var parts []string
	if n := t.GetMachinesMissing(); n > 0 {
		parts = append(parts, countOf(n, "machine"))
	}
	if n := t.GetNodesMissing(); n > 0 {
		parts = append(parts, countOf(n, "node"))
	}
	return dash(strings.Join(parts, ", "))
}

// overHour is the mean and the most of a value over the minutes that have
// it, unset when none does.
func overHour(points []*usagePoint, of func(*usagePoint) *usageTotal) (mean, most *usageTotal) {
	sum, high, n := 0.0, 0.0, 0
	for _, p := range points {
		if t := of(p); t != nil && t.Value != nil {
			sum, high, n = sum+t.GetValue(), max(high, t.GetValue()), n+1
		}
	}
	if n == 0 {
		return nil, nil
	}
	sum /= float64(n)
	return &usageTotal{Value: &sum}, &usageTotal{Value: &high}
}

func printProjectUsage(w io.Writer, project string, res *tenancyv1alpha1.ProjectUsageResponse, now time.Time) error {
	l := res.GetLatest()
	state := "no sample yet"
	if l != nil {
		state = fmt.Sprintf("%s running, sampled %s ago", countOf(l.GetMachines(), "machine"), now.Sub(l.GetTime().AsTime()).Round(time.Second))
	}
	if n := res.GetNodesUnread(); n > 0 {
		state += fmt.Sprintf("; %s could not be read", countOf(n, "node"))
	}
	_, _ = fmt.Fprintf(w, "project %s: %s\n\n", project, state)
	tw := tabwriter.NewWriter(w, 0, 4, 3, ' ', 0)
	_, _ = fmt.Fprintln(tw, "USAGE\tNOW\tOF\tHOUR MEAN\tHOUR MAX\tLEFT OUT")
	for _, r := range usageRows {
		size := "-"
		if r.size != nil {
			size = known(r.size(l), r.sizeText)
		}
		mean, most := overHour(res.GetPoints(), r.used)
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.name, known(r.used(l), r.text), size, known(mean, r.text), known(most, r.text), leftOut(r.used(l)))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(res.GetMachines()) == 0 && res.GetOther() == nil {
		return nil
	}
	_, _ = fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 4, 3, ' ', 0)
	_, _ = fmt.Fprintln(tw, "MACHINE\tCPU\tMEMORY\tDISK READ\tDISK WRITE\tNET IN\tNET OUT\tPRESSURE CPU/MEM/IO")
	for _, m := range res.GetMachines() {
		_, _ = fmt.Fprintln(tw, strings.Join(machineUsageCells(m), "\t"))
	}
	if o := res.GetOther(); o != nil {
		// The memory of each kind apart, as they count different things.
		memory := known(o.GetGuestUsedMemory(), bytesText) + " + " + known(o.GetHostHeldMemory(), bytesText)
		_, _ = fmt.Fprintf(tw, "(%s more)\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", countOf(o.GetMachines(), "machine"),
			known(o.GetCpus(), cpusText)+" of "+known(o.GetVcpus(), vcpusText), memory,
			known(o.GetDiskReadBytes(), rateText), known(o.GetDiskWriteBytes(), rateText),
			known(o.GetNetworkReceiveBytes(), rateText), known(o.GetNetworkTransmitBytes(), rateText),
			known(o.GetCpuPressure(), shareText)+" / "+known(o.GetMemoryPressure(), shareText)+" / "+known(o.GetIoPressure(), shareText))
	}
	return tw.Flush()
}

// machineUsageCells is a machine's row: its name as kind/name, and its last
// sample.
func machineUsageCells(m *tenancyv1alpha1.ProjectMachine) []string {
	l := m.GetLatest()
	cell := func(said bool, text string) string {
		if !said {
			return "?"
		}
		return text
	}
	pressure := "-" // a virtual machine has none
	if m.GetKind() == registry.Container.Kind {
		p := l.GetPressure()
		pressure = cell(p != nil, shareText(p.GetCpu())+" / "+shareText(p.GetMemory())+" / "+shareText(p.GetIo()))
	}
	return []string{
		strings.ToLower(m.GetKind()) + "/" + m.GetName(),
		cell(l != nil && l.Cpu != nil, cpusText(l.GetCpu()*float64(m.GetVcpus()))) + " of " + vcpusText(float64(m.GetVcpus())),
		cell(l != nil && l.MemoryBytes != nil, humanBytes(l.GetMemoryBytes())) + " of " + humanBytes(m.GetMemoryLimitBytes()),
		cell(l.GetDisk() != nil, rateText(l.GetDisk().GetReadBytes())),
		cell(l.GetDisk() != nil, rateText(l.GetDisk().GetWriteBytes())),
		cell(l.GetNetwork() != nil, rateText(l.GetNetwork().GetReceiveBytes())),
		cell(l.GetNetwork() != nil, rateText(l.GetNetwork().GetTransmitBytes())),
		pressure,
	}
}

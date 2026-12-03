package cli

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
)

// movableKinds are the kinds hangar move names, as MoveService takes them.
var movableKinds = []registry.Resource{registry.VirtualMachine, registry.Container, registry.Disk, registry.FileShare}

// noteWidth is the column a preview wraps at off a terminal.
const noteWidth = 80

// moveCmd is "move": objects moved to another project of their tenant.
func (a *app) moveCmd() *cobra.Command {
	var (
		to, output, preview      string
		ifaces, shareNets        []string
		recreate, dryRun, assume bool
	)
	cmd := &cobra.Command{
		Use:   "move KIND/NAME... --to PROJECT",
		Short: "Move virtual machines, containers, disks and file shares to another project",
		Long: `Move virtual machines, containers, disks and file shares from their project
(--project, or the context's) to another project of the same tenant. Each
keeps its uid and its data: nothing is copied on the node.

What moves with what:
  - a virtual machine moves with its machine and the root disk made for it;
  - a container with its machine and the endpoints of its public ports;
    the secrets it names are copied, not moved;
  - a file share with its server;
  - with --recreate-dependents, the addresses, port forwards and public
    endpoints pointing at a moved machine move with it. An endpoint gets a
    new hostname, and its old URL stops working for good.
Every disk and file share a moved machine uses must be named too, and every
machine using a named disk or file share. Virtual machines and containers
must be stopped (hangar stop --wait) before they move.

An interface lands on the target's network "default" in its default
security group unless --interface names others; a file share's network
lands on "default" unless --share-network names another.

hangar move first previews the move and prints what it would change, and
what you must then do by hand ("You must:"). On a terminal it asks before
it moves; --yes moves without asking. Anywhere else it moves only with
--yes, and otherwise prints the preview and exits 2. --dry-run only
previews. What it moves is what the preview it printed says, or nothing:
if anything the move reads changes before it moves, nothing moves: it
exits 4, or 1 if what changed makes the move refused.

An agent previews with --dry-run -o json, reads the changes, and then moves
exactly what it read with --preview <digest> --yes: if anything changed in
between, nothing moves and hangar move exits 4.`,
		Example: `  hangar move virtualmachine/db disk/data --to prod
  hangar move vm/db dk/data --to prod --interface vm/db:eth0=back:db,ssh
  hangar move fs/files ct/app --to prod --share-network files:back=store
  hangar move ct/api --to prod --recreate-dependents --yes
  hangar move vm/db --to prod --dry-run -o json
  hangar move vm/db --to prod --preview 3f9c... --yes`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usageErr("usage: %s", cmd.UseLine())
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != "" && output != "json" {
				return usageErr("move prints json, not %q", output)
			}
			if to == "" {
				return usageErr("--to: name the project to move to")
			}
			if dryRun && (assume || preview != "") {
				return usageErr("--dry-run only previews; drop --yes and --preview")
			}
			req := &tenancyv1alpha1.MoveRequest{TargetProject: to, RecreateDependents: recreate, ValidateOnly: true}
			for _, arg := range args {
				o, err := moveObject(arg)
				if err != nil {
					return err
				}
				req.Objects = append(req.Objects, o)
			}
			named := func(kind, name string) bool {
				return slices.ContainsFunc(req.Objects, func(o *tenancyv1alpha1.MoveObject) bool { return o.GetKind() == kind && o.GetName() == name })
			}
			for _, s := range ifaces {
				nic, err := moveInterface(s)
				if err != nil {
					return err
				}
				if m := nic.GetMachine(); !named(m.GetKind(), m.GetName()) {
					return usageErr("--interface %q: %s is not among what this moves; name it too", s, moveName(m))
				}
				req.Interfaces = append(req.Interfaces, nic)
			}
			for _, s := range shareNets {
				sn, err := moveShareNetwork(s)
				if err != nil {
					return err
				}
				if !named(registry.FileShare.Kind, sn.GetFileShare()) {
					return usageErr("--share-network %q: fileshare/%s is not among what this moves; name it too", s, sn.GetFileShare())
				}
				req.FileShareNetworks = append(req.FileShareNetworks, sn)
			}
			c, err := a.current()
			if err != nil {
				return err
			}
			if req.SourceProject, err = a.projectFor(registry.VirtualMachine, c); err != nil {
				return err
			}
			mover, err := a.mover(c)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			width := a.width(out)
			res, err := mover.Move(cmd.Context(), connect.NewRequest(req))
			if err != nil {
				return err
			}
			pre := res.Msg
			if len(pre.GetRefusals()) > 0 {
				if output == "json" {
					if err := printMoveJSON(out, pre); err != nil {
						return err
					}
				}
				return &exitError{code: ExitError, err: fmt.Errorf("the move is refused:\n- %s", strings.Join(pre.GetRefusals(), "\n- "))}
			}
			// Held to a preview an agent read: anything else is not what it
			// decided on, shown or not.
			if preview != "" && preview != pre.GetPreview() {
				return staleSince(preview)
			}
			show := func() error {
				if output == "json" {
					return printMoveJSON(out, pre)
				}
				return printPreview(out, width, req, pre)
			}
			if dryRun {
				return show()
			}
			asked := false
			if !assume {
				if _, tty := a.opts.Terminal(a.io.In); !tty {
					if err := show(); err != nil {
						return err
					}
					return usageErr("nothing moved: pass --yes to move them, or --dry-run to only preview")
				}
				if err := show(); err != nil {
					return err
				}
				if !confirm(cmd.ErrOrStderr(), a.io.In, "Move these? [y/N] ") {
					_, err := fmt.Fprintln(cmd.ErrOrStderr(), "nothing moved")
					return err
				}
				asked = true
			}
			// What moves is what was previewed, or nothing.
			req.ValidateOnly = false
			req.Preview = pre.GetPreview()
			res, err = mover.Move(cmd.Context(), connect.NewRequest(req))
			if connect.CodeOf(err) == connect.CodeAborted {
				switch {
				case preview != "":
					return staleSince(preview)
				case asked:
					return &exitError{code: ExitConflict, err: errors.New("nothing moved: something the move reads changed while it waited for your answer; run it again to see what it would do now")}
				}
				return &exitError{code: ExitConflict, err: errors.New("nothing moved: something the move reads changed between its preview and the move; run it again")}
			}
			if err != nil {
				return err
			}
			if output == "json" {
				return printMoveJSON(out, res.Msg)
			}
			return printMoved(out, width, to, res.Msg)
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "the project to move to, of the same tenant")
	cmd.Flags().StringArrayVar(&ifaces, "interface", nil, "where an interface lands: KIND/NAME:IFACE=NETWORK[:GROUP,GROUP] (repeatable)")
	cmd.Flags().StringArrayVar(&shareNets, "share-network", nil, "where a file share's network lands: [fs/]SHARE:NETWORK=TARGET_NETWORK (repeatable)")
	cmd.Flags().BoolVar(&recreate, "recreate-dependents", false, "move the addresses, port forwards and public endpoints pointing at a moved machine with it")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "only preview: print what the move would change, and move nothing")
	cmd.Flags().BoolVarP(&assume, "yes", "y", false, "move without asking")
	cmd.Flags().StringVar(&preview, "preview", "", "move only if nothing changed since the preview with this digest (from --dry-run -o json)")
	cmd.Flags().StringVarP(&output, "output", "o", "", "json, the whole answer")
	return cmd
}

// staleSince is a move refused because what it reads changed since the
// preview the caller named.
func staleSince(digest string) error {
	return &exitError{code: ExitConflict, err: fmt.Errorf(
		"nothing moved: something the move reads changed since preview %s; preview it again (--dry-run) and decide on what it says now", digest)}
}

// width is the column a preview wraps at: out's terminal's, if it is one,
// else noteWidth.
func (a *app) width(out io.Writer) int {
	if r, ok := out.(io.Reader); ok {
		if t, ok := a.opts.Terminal(r); ok {
			if _, cols, err := t.Size(); err == nil && cols >= 40 {
				return int(cols)
			}
		}
	}
	return noteWidth
}

// mover is MoveService for c.
func (a *app) mover(c *Context) (tenancyv1alpha1connect.MoveServiceClient, error) {
	creds, err := a.credentials(c)
	if err != nil {
		return nil, err
	}
	hc, base := a.httpClient(c)
	return tenancyv1alpha1connect.NewMoveServiceClient(hc, base, connect.WithInterceptors(creds)), nil
}

// moveObject is arg, KIND/NAME, as a move names it.
func moveObject(arg string) (*tenancyv1alpha1.MoveObject, error) {
	kind, name, ok := strings.Cut(arg, "/")
	if !ok || kind == "" || name == "" {
		return nil, usageErr("%q: name each object as KIND/NAME, such as virtualmachine/db", arg)
	}
	if strings.Contains(name, "/") {
		return nil, usageErr("%q: %q is not a name: a name has no \"/\"", arg, name)
	}
	r, err := findKind(kind)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(movableKinds, func(m registry.Resource) bool { return m.Kind == r.Kind }) {
		return nil, usageErr("%s cannot be moved; virtual machines, containers, disks and file shares can", r.Plural)
	}
	return &tenancyv1alpha1.MoveObject{Kind: r.Kind, Name: name}, nil
}

// plainNames refuses, for flag's value s, any of names with a "/": a name,
// where a KIND/ prefix does not belong.
func plainNames(flag, s string, names ...string) error {
	for _, n := range names {
		if strings.Contains(n, "/") {
			return usageErr("%s %q: %q is not a name: a name has no \"/\"", flag, s, n)
		}
	}
	return nil
}

// moveInterface is s, KIND/NAME:IFACE=NETWORK[:GROUP,GROUP], as --interface
// takes it.
func moveInterface(s string) (*tenancyv1alpha1.MoveInterface, error) {
	bad := usageErr("--interface %q: want KIND/NAME:IFACE=NETWORK[:GROUP,GROUP], such as vm/db:eth0=back:db,ssh", s)
	lhs, rhs, ok := strings.Cut(s, "=")
	if !ok {
		return nil, bad
	}
	obj, iface, ok := strings.Cut(lhs, ":")
	if !ok || iface == "" {
		return nil, bad
	}
	o, err := moveObject(obj)
	if err != nil {
		return nil, err
	}
	if o.GetKind() != registry.VirtualMachine.Kind && o.GetKind() != registry.Container.Kind {
		return nil, usageErr("--interface %q: only virtual machines and containers have interfaces", s)
	}
	network, groups, hasGroups := strings.Cut(rhs, ":")
	if network == "" {
		return nil, bad
	}
	nic := &tenancyv1alpha1.MoveInterface{Machine: o, Interface: iface, Network: network}
	if hasGroups {
		for _, g := range strings.Split(groups, ",") {
			if g == "" {
				return nil, bad
			}
			nic.SecurityGroups = append(nic.SecurityGroups, g)
		}
	}
	if err := plainNames("--interface", s, append([]string{iface, network}, nic.SecurityGroups...)...); err != nil {
		return nil, err
	}
	return nic, nil
}

// moveShareNetwork is s, [fs/]SHARE:NETWORK=TARGET_NETWORK, as
// --share-network takes it. The share may be named as --interface names a
// machine, with its kind, which must be a file share's.
func moveShareNetwork(s string) (*tenancyv1alpha1.MoveFileShareNetwork, error) {
	lhs, target, ok := strings.Cut(s, "=")
	share, network, ok2 := strings.Cut(lhs, ":")
	if !ok || !ok2 || share == "" || network == "" || target == "" || strings.Contains(target, ":") {
		return nil, usageErr("--share-network %q: want SHARE:NETWORK=TARGET_NETWORK, such as files:back=store", s)
	}
	if strings.Contains(share, "/") {
		o, err := moveObject(share)
		if err != nil {
			return nil, err
		}
		if o.GetKind() != registry.FileShare.Kind {
			return nil, usageErr("--share-network %q: %s is not a file share", s, moveName(o))
		}
		share = o.GetName()
	}
	if err := plainNames("--share-network", s, network, target); err != nil {
		return nil, err
	}
	return &tenancyv1alpha1.MoveFileShareNetwork{FileShare: share, Network: network, TargetNetwork: target}, nil
}

// confirm asks question on w and reads the answer from in: true for y or
// yes, in any case; anything else, nothing and the end of the input too, is
// no. An answer the input ended without a newline after is ended on w.
func confirm(w io.Writer, in io.Reader, question string) bool {
	_, _ = fmt.Fprint(w, question)
	line, _ := bufio.NewReader(in).ReadString('\n')
	if !strings.HasSuffix(line, "\n") {
		_, _ = fmt.Fprintln(w)
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

func printMoveJSON(w io.Writer, res *tenancyv1alpha1.MoveResponse) error {
	js, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(res)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(js))
	return err
}

// moveName is o as the CLI names an object: "virtualmachine/db".
func moveName(o *tenancyv1alpha1.MoveObject) string {
	return strings.ToLower(o.GetKind()) + "/" + o.GetName()
}

// printPreview writes what a move would change: each named object in the
// order the answer gives, its changes beneath it, then each object it
// takes with it, indented, with that object's changes; each change's note
// beneath it; and last, what the user must do by hand. Lines wrap at width.
func printPreview(w io.Writer, width int, req *tenancyv1alpha1.MoveRequest, res *tenancyv1alpha1.MoveResponse) error {
	p := &printer{w: w, width: width}
	p.line(0, "Moving from project %s to project %s:", req.GetSourceProject(), req.GetTargetProject())
	changes := res.GetChanges()
	for i := 0; i < len(changes); {
		// The changes of one object come together.
		j := i + 1
		for j < len(changes) && moveName(changes[j].GetObject()) == moveName(changes[i].GetObject()) {
			j++
		}
		of := changes[i:j]
		indent := 0
		if owner := of[0].GetOwner(); owner != nil {
			indent = 2
		} else {
			p.blank()
		}
		head, rest := of[0], of[1:]
		switch head.GetType() {
		case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH:
			if owner := head.GetOwner(); owner != nil {
				p.wrap(indent, indent+4, moveName(head.GetObject())+" moves with "+moveName(owner))
			} else {
				p.wrap(indent, indent+4, moveName(head.GetObject())+" moves to project "+head.GetNewValue())
			}
			p.note(indent+4, head.GetNote())
		case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED,
			tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_REUSED,
			tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MISSING:
			p.wrap(indent, indent+4, moveName(head.GetObject())+" "+secretWords(head.GetType(), req.GetTargetProject()))
			p.note(indent+4, head.GetNote())
		default:
			p.wrap(indent, indent+4, moveName(head.GetObject()))
			rest = of
		}
		whatWidth := 0
		for _, c := range rest {
			whatWidth = max(whatWidth, columns(c.GetWhat()))
		}
		for _, c := range rest {
			p.change(indent+2, whatWidth, c)
			p.note(indent+6, c.GetNote())
		}
		i = j
	}
	p.musts(changes)
	p.blank()
	return p.err
}

// changeValue is what a change does to its value, in words.
func changeValue(c *tenancyv1alpha1.MoveChange) string {
	switch c.GetType() {
	case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_KEPT:
		return c.GetNewValue() + " (kept)"
	case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH:
		return "project " + c.GetOldValue() + " → " + c.GetNewValue()
	}
	return cmp.Or(c.GetOldValue(), "(none)") + " → " + cmp.Or(c.GetNewValue(), "(none)")
}

// secretWords says what happens to a Secret a moved container names.
func secretWords(t tenancyv1alpha1.MoveChangeType, target string) string {
	switch t {
	case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED:
		return "is copied to project " + target
	case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_REUSED:
		return "is not copied: project " + target + " has one"
	}
	return "is missing in both projects"
}

// printMoved writes what a move moved: each object named, then what it
// took with it, indented, the secrets it copied and those missing; and
// last, what the user must now do by hand. Lines wrap at width.
func printMoved(w io.Writer, width int, to string, res *tenancyv1alpha1.MoveResponse) error {
	p := &printer{w: w, width: width}
	for _, c := range res.GetChanges() {
		switch c.GetType() {
		case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH:
			if c.GetOwner() == nil {
				p.wrap(0, 4, moveName(c.GetObject())+" moved to project "+to)
			} else {
				p.wrap(2, 6, moveName(c.GetObject())+" moved with it")
			}
		case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED:
			p.wrap(2, 6, moveName(c.GetObject())+" copied to project "+to)
		case tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MISSING:
			p.wrap(2, 6, moveName(c.GetObject())+" is missing in both projects")
			p.note(6, c.GetNote())
		}
	}
	p.musts(res.GetChanges())
	return p.err
}

// printer writes indented lines wrapped at width, keeping the first error.
type printer struct {
	w     io.Writer
	width int
	err   error
}

func (p *printer) line(indent int, format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, "%s%s\n", strings.Repeat(" ", indent), fmt.Sprintf(format, args...))
	}
}

func (p *printer) blank() { p.line(0, "") }

// note writes text wrapped, each line indented.
func (p *printer) note(indent int, text string) { p.wrap(indent, indent, text) }

// wrap writes text at indent, its words wrapped onto lines at cont; a word
// longer than a line has a line of its own.
func (p *printer) wrap(indent, cont int, text string) { p.wrapAfter(indent, cont, "", text) }

// wrapAfter is wrap with the first line starting with lead, kept as it is,
// its spaces too.
func (p *printer) wrapAfter(indent, cont int, lead, text string) {
	line, at, words := lead, indent, 0
	for _, word := range strings.Fields(text) {
		if words > 0 && at+columns(line)+1+columns(word) > p.width {
			p.line(at, "%s", line)
			line, at, words = "", cont, 0
		}
		if words > 0 {
			line += " "
		}
		line += word
		words++
	}
	if line != "" {
		p.line(at, "%s", line)
	}
}

// change writes what c changes and its value, what padded to whatWidth,
// the value wrapped under itself; or, when its first word does not fit
// there, what alone and the value on the lines after, further in.
func (p *printer) change(indent, whatWidth int, c *tenancyv1alpha1.MoveChange) {
	lead := c.GetWhat() + strings.Repeat(" ", whatWidth-columns(c.GetWhat())) + "  "
	value := changeValue(c)
	cont := indent + columns(lead)
	if cont > p.width/2 {
		cont = indent + 4
	}
	if first := strings.Fields(value)[0]; indent+columns(lead)+columns(first) > p.width {
		p.line(indent, "%s", c.GetWhat())
		p.wrap(indent+4, indent+4, value)
		return
	}
	p.wrapAfter(indent, cont, lead, value)
}

// musts writes, if any of changes is for the user to act on, each under
// "You must:", with its note.
func (p *printer) musts(changes []*tenancyv1alpha1.MoveChange) {
	first := true
	for _, c := range changes {
		if !c.GetActionRequired() {
			continue
		}
		if first {
			p.blank()
			p.line(0, "You must:")
			first = false
		}
		p.wrap(2, 6, "- "+moveName(c.GetObject())+", "+c.GetWhat()+": "+changeValue(c))
		p.note(4, c.GetNote())
	}
}

// columns is how many columns s takes: one a rune, as the arrow in a
// change's value.
func columns(s string) int { return utf8.RuneCountInString(s) }

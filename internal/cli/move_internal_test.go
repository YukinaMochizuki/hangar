package cli

import (
	"bytes"
	"testing"

	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
)

// TestAPreviewSaysEachKindOfChange: a value kept is said kept; a Secret
// copied, reused or missing is said in words; what the user must do comes
// again at the end, a VM's address and fstab as an endpoint's URL.
func TestAPreviewSaysEachKindOfChange(t *testing.T) {
	vm := &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: "db"}
	ct := &tenancyv1alpha1.MoveObject{Kind: "Container", Name: "api"}
	change := func(o, owner *tenancyv1alpha1.MoveObject, typ tenancyv1alpha1.MoveChangeType, what, was, now, note string, must bool) *tenancyv1alpha1.MoveChange {
		return &tenancyv1alpha1.MoveChange{Object: o, Owner: owner, Type: typ, What: what, OldValue: was, NewValue: now, Note: note, ActionRequired: must}
	}
	const (
		changed = tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_CHANGED
		kept    = tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_KEPT
		moves   = tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH
	)
	secret := func(name string, typ tenancyv1alpha1.MoveChangeType) *tenancyv1alpha1.MoveChange {
		return change(&tenancyv1alpha1.MoveObject{Kind: "Secret", Name: name}, ct, typ, "secret "+name, "", "", "", false)
	}
	res := &tenancyv1alpha1.MoveResponse{Changes: []*tenancyv1alpha1.MoveChange{
		change(vm, nil, moves, "project", "web", "prod", "", false),
		change(vm, nil, changed, "IPv4 address of eth0", "10.0.0.2/24", "10.0.0.4/24", "Change it in the guest if it sets it itself.", true),
		change(vm, nil, kept, "IPv6 address of eth0", "2001:db8::5/128", "2001:db8::5/128", "", false),
		change(vm, nil, changed, "mount of file share files", "10.0.0.10:/", "10.0.0.3:/", "Change its fstab.", true),
		change(&tenancyv1alpha1.MoveObject{Kind: "Disk", Name: "db-root"}, vm, moves, "project", "web", "prod", "", false),
		change(ct, nil, moves, "project", "web", "prod", "", false),
		secret("regcred", tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED),
		secret("theirs", tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_REUSED),
		secret("gone", tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MISSING),
	}}
	var b bytes.Buffer
	if err := printPreview(&b, 80, &tenancyv1alpha1.MoveRequest{SourceProject: "web", TargetProject: "prod"}, res); err != nil {
		t.Fatal(err)
	}
	want := `Moving from project web to project prod:

virtualmachine/db moves to project prod
  IPv4 address of eth0       10.0.0.2/24 → 10.0.0.4/24
      Change it in the guest if it sets it itself.
  IPv6 address of eth0       2001:db8::5/128 (kept)
  mount of file share files  10.0.0.10:/ → 10.0.0.3:/
      Change its fstab.
  disk/db-root moves with virtualmachine/db

container/api moves to project prod
  secret/regcred is copied to project prod
  secret/theirs is not copied: project prod has one
  secret/gone is missing in both projects

You must:
  - virtualmachine/db, IPv4 address of eth0: 10.0.0.2/24 → 10.0.0.4/24
    Change it in the guest if it sets it itself.
  - virtualmachine/db, mount of file share files: 10.0.0.10:/ → 10.0.0.3:/
    Change its fstab.

`
	if got := b.String(); got != want {
		t.Errorf("printed:\n%s\nwant:\n%s", got, want)
	}
}

// TestAPreviewWrapsAtItsWidth: a change's value too long for the line goes
// on under itself, or under what changes when that is too far in; what
// the user must do wraps too.
func TestAPreviewWrapsAtItsWidth(t *testing.T) {
	ep := &tenancyv1alpha1.MoveObject{Kind: "PublicEndpoint", Name: "web"}
	res := &tenancyv1alpha1.MoveResponse{Changes: []*tenancyv1alpha1.MoveChange{
		{Object: ep, Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH, What: "project", OldValue: "a", NewValue: "b"},
		{Object: ep, Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_CHANGED, What: "URL",
			OldValue: "https://web-a.hangarlab.dev", NewValue: "https://web-b.hangarlab.dev", ActionRequired: true},
		{Object: ep, Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_KEPT, What: "a hostname under a custom domain of a long name",
			OldValue: "www.example.com", NewValue: "www.example.com"},
	}}
	var b bytes.Buffer
	if err := printPreview(&b, 50, &tenancyv1alpha1.MoveRequest{SourceProject: "a", TargetProject: "b"}, res); err != nil {
		t.Fatal(err)
	}
	want := `Moving from project a to project b:

publicendpoint/web moves to project b
  URL
      https://web-a.hangarlab.dev →
      https://web-b.hangarlab.dev
  a hostname under a custom domain of a long name
      www.example.com (kept)

You must:
  - publicendpoint/web, URL:
      https://web-a.hangarlab.dev →
      https://web-b.hangarlab.dev

`
	if got := b.String(); got != want {
		t.Errorf("printed:\n%s\nwant:\n%s", got, want)
	}
}

// TestAMoveSaysWhatTheUserMustDoAfterIt: after the move, what moved, the
// secrets missing in both projects, and what the user must now do.
func TestAMoveSaysWhatTheUserMustDoAfterIt(t *testing.T) {
	ct := &tenancyv1alpha1.MoveObject{Kind: "Container", Name: "api"}
	ep := &tenancyv1alpha1.MoveObject{Kind: "PublicEndpoint", Name: "api-http"}
	res := &tenancyv1alpha1.MoveResponse{Changes: []*tenancyv1alpha1.MoveChange{
		{Object: ct, Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH, What: "project", OldValue: "web", NewValue: "prod"},
		{Object: ep, Owner: ct, Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH, What: "project", OldValue: "web", NewValue: "prod"},
		{Object: ep, Owner: ct, Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_CHANGED, What: "URL",
			OldValue: "https://a", NewValue: "https://b", Note: "The old URL stops working.", ActionRequired: true},
		{Object: &tenancyv1alpha1.MoveObject{Kind: "Secret", Name: "gone"}, Owner: ct, Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MISSING,
			What: "secret gone", Note: "Neither project has it."},
	}}
	var b bytes.Buffer
	if err := printMoved(&b, 80, "prod", res); err != nil {
		t.Fatal(err)
	}
	want := `container/api moved to project prod
  publicendpoint/api-http moved with it
  secret/gone is missing in both projects
      Neither project has it.

You must:
  - publicendpoint/api-http, URL: https://a → https://b
    The old URL stops working.
`
	if got := b.String(); got != want {
		t.Errorf("printed:\n%s\nwant:\n%s", got, want)
	}
}

// TestALineFitsByColumns: the arrow takes one column, not its three bytes,
// so a line that fits by columns is not wrapped.
func TestALineFitsByColumns(t *testing.T) {
	var b bytes.Buffer
	p := &printer{w: &b, width: 10}
	p.change(2, 1, &tenancyv1alpha1.MoveChange{What: "a", OldValue: "x", NewValue: "y", Type: tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_CHANGED})
	if got, want := b.String(), "  a  x → y\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
}

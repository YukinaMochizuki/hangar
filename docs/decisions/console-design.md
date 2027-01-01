# The console: how it looks, how it reaches the API, how it is served

Status: accepted, 2026-10. The visual direction was settled on a proof of
concept with mock data; the rest with the first version on real data.

## Context

People use Hangar through the CLI and, for seeing what runs and changing it
by hand, a web console. The console must sign in with Hangar's own browser
sessions (`authentication.md`), must not widen what a stolen page, a
cross-site request or a framed page can do with them, and must be served by
the front door (`front-door.md`) from the same release as the binaries.

## Decision

### Stack

- Vite, React and TypeScript in `web/`, a pnpm workspace package beside
  `gen/ts`. TanStack Router for pages; the API through the generated
  protobuf-es code in `gen/ts` and connect-query (TanStack Query) over
  connect-web. Tailwind with components in the shadcn/ui style, written in
  the repo. Fonts (Geist, Geist Mono) come from npm and are served with the
  console's files: nothing is loaded from another origin.
- `pnpm --dir web typecheck`, `lint` and `build` are what CI runs on it.
- **The build targets Baseline widely available** (`build.target` in
  `web/vite.config.ts`, the list Vite 7 uses by default), not Vite 6's
  ES2020-era default. For an older target esbuild lowers newer syntax while
  it minifies, and esbuild 0.25's lowering of a logical assignment (`||=`)
  in xterm.js's DECRQM handler assigned to an undeclared variable: the first
  `CSI ? Ps $ p` a program sent (vim 9.1 sends one as it starts) threw in
  the parser and the terminal drew nothing more.
  `web/src/components/xterm-build.test.ts` builds the console and asks the
  emitted xterm chunk a mode. The list is what the build lowers to, not the
  browsers the console supports: Tailwind 4's CSS already needs newer ones
  (Safari 16.4, Chrome 111, Firefox 128).

### Look

- **A precise instrument, with hardware in three places.** Neutral greys,
  thin borders, few shadows, dense information; IDs, addresses and sizes in
  the monospace face. Something closer to a consumer product only on the
  size cards when creating a machine, the "where it runs" panel of a
  machine, and the host card of the Overview. At most one illustration a
  page; list pages are data alone. Each action shows its equivalent CLI or
  YAML, copyable.
- **Light and dark themes**, following the system unless chosen. The tokens
  are CSS variables in `web/src/styles.css`, switched by `data-theme` on
  `<html>`.
- **The accent is aviation orange**, and only buttons, the selection, links
  and LEDs take it. States (ok, pending, failed, off) have colours of their
  own that the accent is never confused with. The accent is one set of
  variables per theme, so it can change in one place. A bar filled with
  pending or failed takes its own, darker shade in the dark theme
  (`--pending-fill`, `--fail-fill`): the text's shade, bright enough to
  read on a dark ground, glared across a whole bar (the owner, 2026-12-02).
- **A sponsor is badged in the sidebar's foot**: a "Sponsor" pill in an
  amber-to-rose gradient after their name, the console's one gradient,
  shown when `WhoAmI`'s platform roles include `platform.sponsor`. No ring
  on the avatar and nothing in the logo's corner: settled with the owner on
  screenshots, a ring and a pill together were too much. The badge follows
  a `platform.sponsor` binding, not what is held: root holds what a sponsor
  does without funding anything, so root alone, like a member, gets none,
  and someone bound both is badged.
  The badge says who someone is and decides no control, which
  `TestPermissions` does (`tenancy-and-iam.md`).
- **Hosts are line drawings**, monochrome, seen from below in perspective,
  one per chassis model (`web/src/components/chassis-art.tsx`); only LEDs
  are coloured. A host is described by its placement alone (region, site,
  CPU model and generation, memory, storage, network, chassis) and by what
  the project itself runs on it, summed in the console; never by core
  counts, clocks, memory size or how loaded the whole host is. A chassis the console has no drawing of is drawn as a
  generic server.
- **The mark** is a fighter shelter, a low wide arch, with a swept tail fin
  in the accent standing in it (`web/src/components/marks.tsx`).
- **Taxi lines** guide and show progress, and are never decoration: the way
  covered is solid, the way ahead dashed. They show a machine's lifecycle
  on its page, folded to one line once it runs, and run into the mark's
  shelter on an empty list (`web/src/components/taxiway.tsx`). Their
  motion stops under `prefers-reduced-motion`.
- **Notices sit in two places only**: next to the action that would fail
  (above a form's submit button, and on the option that causes it), or as a
  page banner under the top bar for the state of a whole project or host
  (`web/src/components/notice.tsx`).
- **Pages are built from one kit** in `web/src/components/`: the page
  frame (`page.tsx`), the list table (`table.tsx`), an object's cards
  (`object.tsx`), form fields (`form.tsx`) and delete by typed name
  (`delete-dialog.tsx`). Text fields ask browsers and password managers
  not to fill them (`autocomplete="off"`, `data-1p-ignore`): they hold
  names, addresses and other systems' logins. Only the signup form's
  fields, the person's own account, are left to them. A select is drawn as
  a text field with a chevron, not as the browser's own control.
- **Creating an object is a page, not a dialog**: a dialog shows too
  little, and a field labelled "Name" in one makes password managers offer
  a person's name. A create page (`web/src/components/form-page.tsx`)
  has numbered sections on the left and, on the right, staying in view, a
  Summary card with what stops it being sent, the API's error, the submit
  button and Cancel, then the manifest it amounts to and its command. Its
  name field is named for the kind ("Disk name", "Network name"). Each
  kind's page is at `/projects/<project>/new/<kind>` (`disk`, `network`,
  `address`, `public-endpoint`, `port-forward`, `secret`, `service-token`,
  `security-group`; machines at
  `/new`; a tenant's custom domains at `/tenants/<tenant>/new/custom-domain`),
  not `/<plural>/new`, where an object named `new` has its own
  page. Creating opens the new object in the create page's place in
  history; Cancel goes back to the list. The list's "New …" button and
  its empty state link to the page, and the list's old `?new=1` redirects
  to it, replacing the entry. A create page whose permission the answer
  says the caller lacks states it ("This account's roles do not include
  creating disks in this project."); it shows nothing while the answer is
  unknown, and the error when asking failed; once its form is shown, a
  later answer does not take it away. Confirmations and one-field changes
  (delete, grow, rotate, bind, move, unbind, public or private, remove
  member) stay dialogs, as do Add member and, until they move, a security
  group's create and rules.
- **A new container's process is a folded Advanced section**
  (`web/src/components/container-advanced.tsx`), the image's own
  defaults counting until it is changed: entrypoint, command, restart and
  environment, in Compose's words. Compose's `entrypoint` is the API's
  `spec.command` and its `command` the API's `spec.args`, so each field
  names the API field beside it. Each is typed as one line and split as a
  shell splits it (quotes and backslashes only, `web/src/lib/shell-words.ts`),
  with the words shown under it; an unclosed quote is refused. Restart is
  `always`, `on-failure` or `no`, `always` being the API's default and
  left out of the manifest. Folded, it shows what was changed. An env
  var takes a value or, by a value | secret switch, a key of one of the
  project's opaque secrets, picked from the secret's `status.keys`; a
  Secrets block lists `spec.secrets` (source, key, target, mode) as the
  volume picker lists volumes, each row saying where it is under
  `/run/secrets`. Both are drawn only for `secrets.secrets.use`, show the
  secrets' names and keys and never a value, and say when the project has
  no opaque secret (linking New secret on one, in a new tab, for whoever
  may create it) or none of the name given. Changing either restarts the
  container, as the edit's changes say; a container's page lists its
  secrets by reference and says which env vars hold an older value than
  their secret's files, from `status.secrets`, until it restarts
  (`workload-secrets.md`). Ports are
  not on it: a port that is not public opens nothing (who may reach a
  container is its security groups'), and a public one is a PRIVATE
  endpoint, which a form would have to say plainly before it offers them.
- **Copy states facts.** No "next step", no imperative sentences: "Q7 needs
  3 vCPU; 1 vCPU of 5 vCPU is left." Buttons are named for what they do.
- **Copy says only what the screen cannot.** A page head says what the
  kind is in a few words, or nothing; an empty list is its title, one or
  two sentences on what the kind is and does, and its create button; a
  field or section hint states a constraint the field
  cannot show, in one short sentence. What a design shows (a range on a
  ruler, a lock on a field, a value no one can choose) is not also
  written, and nothing explains how Hangar works or what other features
  exist. A fact the person needs before acting stays: what a delete takes
  with it, that growing restarts a machine.
- **Copy describes what people can see and do, not how Hangar is built.**
  It says what a container or a virtual machine is to its user (an image
  from a registry, a full operating system, exec and logs, SSH) and never
  names the mechanism underneath: microVMs, firmware, the hypervisor.
- **Quota is not shown when creating a machine.** The form warns only when
  this creation would go past a limit, never when a limit is near: creating
  is not to be discouraged. Editing or resizing a machine warns the same
  way, on what the change adds to the project, never on the machine's whole
  size. The Overview shows usage against limits.
- **A project's tiles say what it may still get.** Its limits are its
  tenant's plan, shared with the tenant's other projects, unless its own are
  smaller, so "0 / 48 GiB" alone read as all of it free. Each of a project's
  four tiles keeps its "used / limit" and adds, from `status.available`
  (`tenancy-and-iam.md`), what is left beside the number, in the longest of
  "38 GiB left · shared", "38 left" or nothing that fits ("· shared" while
  other projects hold part of the limit), muted, amber from a fifth of the
  limit left and red at none. Its bar hatches what other projects hold of
  the limit after the project's own use, and its colour counts both; the
  whole sentence is the tile's title. In a memory pool the Memory tile says
  what is left only in its title and, on a narrow tile, under its bar; the
  vCPU tile of a CPU pool says "can add 62", vCPUs sharing the plan's
  CPUs, within its plan or past it, slowed or not; neither is hatched
  ("Memory pools"). A tenant whose Plan is missing reads "0 left"
  everywhere, as admission refuses every create. The
  tenant's Overview is as before. Settled with the owner on mock screens
  (2026-11-29), over making what is left the headline, or a limit that
  moved with other projects' use.
- **On a phone a tile's note goes under its bar.** Under 640 px two tiles
  share a row and the note beside the number had room for little or
  nothing, so there it is its own line under the bar, measured as before,
  and the tiles are a line taller than on a wider screen (the owner's call
  on mock screens, 2026-12-02). A note is the longest of its words that
  fits, measured rather than set by width
  (`web/src/components/fitting-text.tsx`), and measured again whenever its
  row's width differs from the one it measured at, and once fonts finish
  loading: measured only on a width change, it kept a longer note cut
  short ("…· sh…") where the row had settled before its observer started,
  or the web font came in wider.

### Pages and gating

Every page is behind `AccountService.WhoAmI`:

| WhoAmI | Page |
|---|---|
| Unauthenticated | Signed out, with a link to `/auth/login?return=<this page>` |
| A person not invited | Waiting: who is signed in, and that no invitation exists; asked again every 30 s |
| Invited, no User | Signup: a username checked with `NameService.CheckName`, then `AccountService.SignUp` |
| A member | The console |

The project is in the path, `/projects/<project>/…`, so a link names its
project; `/` opens the project used last, or the first one. The console
shows only what works. The sidebar lists only pages that exist, a kind
joining it when its page does. Beside each of a project's kinds it counts
what the project holds, from the kind's own list; none, or a list not
loaded or not the caller's to read, shows no number. Images (the
platform's) and Members (whose list holds only the project's own
bindings) are not counted. The Overview counts nothing the sidebar does:
it shows what the project holds against its limits, and under that a row of
what it uses now ("A project's usage" below).

### The command palette

- **⌘K or Ctrl+K, or the search control in the top bar, opens one field
  that finds things and starts things** (`web/src/components/command-palette.tsx`).
  On a phone the control is an icon and the palette fills the screen.
- **It finds, by name or ID**: the current project's objects of every kind
  the console has a page for (images included, each opening this project's
  page of it), the people bound at the current project or tenant (by
  username or email, opening Members), the projects and tenants the picker
  lists, and the console's pages. On a tenant's pages it finds the
  tenant's custom domains (by domain or name), its members, the projects,
  tenants and pages. It searches nothing
  on the server and no other project's objects. An exact name ranks above
  a prefix, a prefix above a match inside; the section holding the best
  match comes first. Choosing a result opens it.
- **With nothing typed it offers actions and pages.** The actions are the
  "New …" flows (each opens its create page), Add
  member (Members with `?new=1`, which opens the Add member dialog), New
  project, and Switch project, which opens the picker; on a tenant's
  pages, New custom domain. Each "New …" and
  Add member shows only when TestPermissions holds its permission at the
  project, New custom domain `network.customdomains.apply` at the tenant,
  and New project where the caller may create one in some
  tenant, as on the pages: hidden while unknown or failed, with nothing
  said. Closing a dialog opened by
  `?new=1` takes the parameter away, so going back or reloading does not
  open it again; a list whose create is a page redirects `?new=1` to that
  page. No action in the palette destroys anything.
- **It reads the lists the pages read**, through the same hooks and query
  keys, without fetching again on opening what the cache holds; a list not
  yet fetched is fetched then. A list still loading or failed is stated
  under the results, one line each, with the API's error; nothing is said
  to match nothing until every list has answered.
- Arrows move through the results, Enter opens, Escape closes, and Tab
  stays inside; focus returns to where it was. The field is a combobox over
  a listbox, the active result its active descendant.

### Tenants and projects

- **A tenant has pages of its own, apart from any project's**, at
  `/tenants/<tenant>/…`, with a sidebar of their own: an Overview (its plan,
  what all its projects hold against the plan's limits, and each project
  with what it holds), its Domains and its Members. Tenant settings stay out of a
  project's pages, so a project's Members lists the project's people
  alone. Someone whose roles do not include reading the tenant sees that
  stated, and the tenant's projects they hold a role in.
- **Where the console is, is chosen in a picker**: a dialog listing every
  tenant the member sees (those it may list and those of its projects, so
  a tenant with no project too) with its projects under it, filtered by name or
  ID, opened from the switcher at the top of the sidebar. A tenant's row
  opens its pages, a project's row the project. The top bar's tenant crumb
  opens the tenant's pages too.
- **The platform is a place too**, beside the tenants rather than one of
  them: a Platform button beside New project in the picker's title opens
  the platform's pages, drawn only to whoever holds
  `platform.monitoring.read` at the platform. No project's or tenant's
  sidebar lists a platform page, so a project's sidebar holds the project
  alone. Its icon is Layers wherever the platform is named. Settled with
  the owner on screenshots: a row among the tenants read as one of them.
- **A new project** is made from the picker or a tenant's Overview. Its
  name is global and never reused, so it is suggested from the display
  name as `hangar create` suggests it (the same slug and six random
  digits), checked with `NameService.CheckName`, and can be changed before
  creating. The project is made with a create-only apply, so a name taken
  after the check is refused and the other project left as it was. Only
  the tenants the caller may create a project in are offered, and New
  project is drawn only when there is one. When the tenant
  already holds as many projects as its plan allows, that is stated above
  the button, which is disabled.
- **A project's own limits** (`tenancy-and-iam.md`) are changed in Edit
  limits, a dialog opened from the project's Overview and from the project's
  row menu on its tenant's Overview, drawn only where TestPermissions holds
  `tenancy.projects.apply` at the tenant, the grant the API requires
  (`web/src/components/project-limits-dialog.tsx`,
  `web/src/lib/project-limits.ts`). One field a limit the project may set,
  each beside what the project uses and the plan's limit; an empty field is
  no limit of its own, so the plan's holds. A value above the plan's is
  stated and not sent. The dialog shows the `hangar project set-limits`
  command for its changes, and applies the project as it opened, at its
  resource version. The usage controller writes a project's status whenever
  what its tenant holds changes, which moves that version, so on Aborted the
  dialog reads the project again and, when its own limits are as they were,
  makes the change on it; when they changed, it says so and Reload starts it
  again from them. The tenant's Projects table shows a project's own limit
  after what it uses, as `1 / 2`, for the four that size machines. Settled
  with the owner on screenshots: a column of limits in words beside an Edit
  button in every row read as clutter.
- **Rename and Delete a project** sit in the "..." after the Overview's
  head buttons (Edit limits, New machine), and in the project's row menu on
  its tenant's Overview after Edit limits
  (`web/src/components/project-actions.tsx`). Both are asked of the
  project, not the tenant, as its owner holds `tenancy.projects.apply` and
  `.delete` there with no role at the tenant; each row asks its own.
  Rename changes the display name alone: the name is the project's ID,
  global and never changed. It applies the project as it opened, at its
  resource version, with its limits sent back as they were, which needs no
  grant at the tenant; on Aborted it makes the change on the project read
  anew when its display name is as it was, and otherwise says it was
  renamed, with Reload. Delete is the typed-name dialog every kind has,
  saying what goes with the project, each kind it holds any of counted
  (its endpoint services too, which have no page), and "anything else in
  it" for a kind whose list did not answer; that its ID is never used
  again; and how many of its machines are running or starting, which are
  stopped, or that this could not be read. Only the machines' answer not
  having come yet holds the delete back, as the API holds back none. Once
  taken, the console goes to the tenant's Overview. Settled with the
  owner on screenshots: Rename and Delete as buttons beside New machine
  were too much for something seldom done.

### Members

- A project's or a tenant's Members page lists the people bound at exactly
  that scope, through `MemberService`, one row a person, in a table like
  the other lists: the person with their username under their email, their
  role and their menu, three columns that fit a phone, filtered by email or
  username. A person who is not a platform member
  yet is shown with that alone ("Not signed up yet"),
  never with whether they were invited (`tenancy-and-iam.md`).
- Roles are changed in the row, added in a dialog with what each role
  holds, and removed after the dialog says what ends and what stays (a
  project role ends; a tenant role stays). The API's refusal, such as a
  tenant left without an owner, is shown where it was asked for.
- A project's page states, under its list, how many people hold a role
  there through the tenant, linking to the tenant's Members; when the
  caller may not list the tenant's members, it states only that the
  tenant's roles hold there too.

### What a control is shown for

A page asks `AccountService.TestPermissions` which of the permissions its
controls need the caller holds at the scope, in one call a scope (an
image's page asks the project and the platform)
(`web/src/lib/permissions.ts`), and shows a control only when the answer
holds its permission: adding a member and changing a role need
`iam.rolebindings.apply`, removing one `iam.rolebindings.delete`, and a new
project `tenancy.projects.apply` in its tenant. While the answer loads, or
when it failed, nothing is held, so a control appears once it is known to
work; a refusal is stated only when the answer came and said so. On a
page, a failed answer hides the controls and states nothing; a form that
cannot go on without the answer (New project, a create page) shows the
failure as the error it is. The answer only decides what is drawn: the
API still checks every call, and a refusal is shown like any error. Pages whose controls
do not ask yet show them to everyone and show the API's refusal in place.
New project asks once per tenant the member sees, which is every tenant
for a platform administrator; at today's size that is a handful of calls.

### An object's actions: its page's head and its row's menu

Settled with the owner on screenshots before the dialogs sent anything.

- **A row's "..." menu holds its object page's actions**, no more and no
  fewer: the head's, in the head's order, with Edit labels before Delete.
  Each kind makes them in one hook (`useDiskActions`, `useNetworkActions`
  and the like, on `web/src/components/object-actions.tsx`) that the head
  and the menu both draw, so they open the same dialogs and cannot drift
  apart. Every list of a project's objects has the menu (`RowMenu`,
  `web/src/components/menu.tsx`), in its desktop table and its phone list;
  the File shares list, one table that scrolls sideways, has it there.
  The built-in `default` security groups, which are no objects, have none.
- **What a page's head does seldom sits in a "..." after its buttons**:
  a VM's Create image (an action marked `more`) and its serial console
  (`docs/decisions/serial-console.md`), and a project's Rename and Delete
  on its Overview. A row's menu holds Create image
  as it holds every action; the serial console is the page's alone.
- **A page's head buttons move as one row**: beside the name while the
  name keeps 20rem, below it otherwise (where a phone too narrow for the
  row wraps it), never split into rows beside the name and never folded
  into the "..." for want of room, so every action stays in sight at every
  width. Every object's page draws its head with `DetailHead`
  (`web/src/components/page.tsx`); a machine's Terminal is in the same row.
  Settled with the owner on screenshots of a head whose buttons wrapped
  beside the name, at widths just past the phone layout and the sidebar's.
- **Both are gated by one answer**: a kind's list and its page each ask
  TestPermissions one question at the project (its apply and delete
  permissions; for a network also `storage.fileshares.apply`, for its
  page's New file share; for containers and VMs both kinds' at once), and
  hand the answer to its rows' menus and its head, which ask nothing of
  their own, so a page or list asks once, even when the answer fails. An
  image's asks the project about New disk from it and the platform about
  its labels. A page asks with its list, so its controls come with it. An
  action whose permission the answer does not hold is in neither the head
  nor the menu, as "What a control is shown for" says. A row the caller
  may do nothing to has no "..." button.
- **An object being deleted** offers nothing that changes it: its row's
  menu says "Being deleted: nothing to change." and holds no action, its
  page's head draws its buttons off, and its page offers no Edit labels.
- **Edit labels is one dialog for every kind**
  (`web/src/components/labels-dialog.tsx`), opened from beside the labels
  on the object's page and from the row's menu, where the kind's apply
  permission is held. It edits rows of key and value and checks them as
  the apiserver does (`checkMetaKeys` in `internal/apiserver/admission.go`,
  `web/src/lib/labels.ts`): a key of 1 to 317 bytes, a value of at most
  63, no key twice, and no key under `hangarlab.cloud/` or a subdomain of
  it unless the object already holds it with that value. The system's
  labels are shown locked and sent back as they are; an empty row is no
  label. Lengths are counted in bytes, as the API counts them, and said so.
  It says what applying does ("Adds team · Changes tier"), or "No
  change" with Apply off, and shows the manifest and `hangar apply`. It
  applies the object as it read it with only `metadata.labels` changed, at
  the resource version read (`web/src/lib/object-kinds.ts`). A newer object
  makes the API answer Aborted: the dialog says "NAME changed since this
  dialog opened." with Reload, which reads the object and starts the rows
  again from it; nothing is read again or applied by itself. Images, which
  are the platform's, offer it only where `storage.images.apply` is held at
  the platform. An endpoint a container's port made, which is the
  container's, offers it nowhere, as it offers no other action.

### Moving to another project

Settled with the owner on screenshots of placeholder data (2026-12-03),
before the page read the API (`project-move.md`).

- **Two entries, one page.** "Move to project…" is in the "..." of a VM,
  a container, a disk and a file share (an action marked `more`), and of
  a project (its Overview's head and its row on the tenant's Overview).
  Each opens `/projects/<project>/move`, from an object with it picked
  (`?objects=virtualmachine/db`), from the project with nothing picked.
  It is a page, not a dialog, for what it shows: a create page's frame
  (`web/src/pages/move.tsx`) with the target project, what moves, where
  interfaces and file shares' networks land, the preview, and on the
  right the button "Move N objects to PROJECT" and the `hangar move`
  command the choices amount to.
- **A machine's entry is offered while it runs.** The page lists the
  machine with why it cannot be picked ("Running; a machine moves only
  once stopped."), as it does a machine being deleted and a root disk
  made for a VM, which moves with it. An item off in a menu could not say
  why; the page can, beside everything else that moves.
- **What moves is the source's lists, as the other pages read them**;
  the targets are the tenant's other projects, and a target's networks and
  security groups are asked once it is chosen. The Networks section is
  drawn only when the target has more than `default` in its default
  group to choose. An interface or a share's network left as it is is not
  named in the request, which lands it on `default`, as the CLI does.
- **The preview is MoveService's own, asked as the choices change**: a
  validate_only Move once they have rested 300 ms, one call at a time, a
  change giving up the call before it; the last answer stays, faded, until
  the new one comes, and Move is off until the preview answers the
  choices as they are. It is grouped as `hangar move` prints it (each
  named object, its changes, then what moves with it, nested), in its
  words: `old → new`, a value kept, a secret copied, reused or missing.
- **Notes are folded; what the user must do is not.** Each change shows
  `old → new` with a Note toggle for its note; a change marked
  `action_required` shows its note whole, in place and again in a "You
  must" box at the top of the preview and on the result. The owner's
  call on the screenshots: unfolded, the notes buried the values.
- **Refusals** are the API's sentences, in the error style at the top of
  the preview, with Move off.
- **Move names the preview's digest**, so it moves what the preview said
  or nothing. Answered Aborted, the page says nothing moved because
  something changed since the preview, and previews again; the next Move
  names the new digest. Once moved, the page shows what moved, each
  linked in the target project, and the "You must" box again; every list
  is asked again.

### Machines

- **Start, stop and delete are the API's calls**, so the API's rules
  decide and its error is shown where the action was asked for. Start and
  stop work as `hangar start` and `hangar stop` do: read the object, apply
  it back with only the run state changed at the version read, and read
  again on a conflict. Delete asks for the name to be typed and says what
  goes with the object.
- **A start waiting for room says so.** A stopped machine gives its
  node's memory back, so a start on a node with no room waits there: the
  object is asked to run, its Machine stays stopped, and its own `Ready`
  condition has reason `StartDoesNotFit`, computed from its current
  generation (`waitingForRoom` in `web/src/lib/machines.ts`; an older
  condition says nothing of the spec as it is, and is not believed). Its
  state, in the list and in the page's head, reads "Waiting for room" in
  the pending tone, with a still light, where the phase alone would say
  Stopped. Under the top bar a banner gives the API's message, which says
  it starts once there is room, and that Stop withdraws the start. The
  rest is as for any machine asked to run: Stop in the head and the row's
  menu, Run state Running, and the list's
  Running filter, which follows the run state asked for, not Stopped.
  Elsewhere, such as the command palette and the overview, it shows its
  phase.
- **Creating never replaces a machine.** The form sends nothing until the
  project's machines of the kind have loaded and the name is not among
  them; while they load, or when they failed to, it is disabled and says
  so (`web/src/lib/create.ts`). The write is a create-only apply, so an
  object of the name made by someone else since the list loaded is
  refused by the API (`docs/decisions/apply-semantics.md`). By the submit
  button the form says that refusal as it says a name in the list, that a
  machine of the name exists in the project; any other error shows as the
  API gave it.
- **A machine is edited on the create form, opened on it**, at
  `/projects/<project>/containers/<name>/edit` and `/vms/<name>/edit`
  (`web/src/pages/edit-machine.tsx`), from Edit in the machine's head and
  in its row's menu. Every field is prefilled from the spec. Kind, Name
  and a VM's image are each one locked line, "Does not change."; a VM's
  boot disk size is stated with a link to its disk, where it grows. Only
  the parts of the spec the person changed are written back over the
  object as read (`web/src/lib/machine-edit.ts`), so labels, the run state
  and every field the form does not show stay as they were. The apply is
  at the resource version the page opened on: what was changed depends on
  what was seen, so a newer object is never written over. The API then
  answers Aborted, and the page says "NAME changed since you opened it."
  with Reload, which opens the form on the object as it is now; nothing is
  read again and applied by itself. The command is `hangar apply`, without
  `--create-only`.
- **The summary of an edit lists what applying does**, each changed field
  under its effect, as the node does it (`web/src/lib/machine-edit.ts`). A
  field that reaches the spec the node boots the machine with
  (`driver.VMSpec`, built in `internal/node/machines.go` and `vmboot.go`
  from the Machine the container and VM controllers write) changes that
  spec's hash, and the node stops and starts the machine (`ensureVM`):
  interfaces, a container's volumes, entrypoint, command, environment and
  restart policy, cpu, memory, a container's disk and a VM's data disks. A
  container's image rebuilds the root disk when the reference names
  another image. Image pull secrets, read only when an image is pulled, a
  VM's file shares, which change its shares' exports, and its SSH keys and
  user data, which the metadata service hands to cloud-init on the first
  boot, reach no VMSpec and restart nothing; nor do the port forwards made
  or deleted beside the machine. With nothing changed it says "No change"
  and Apply is off.
- **An edit keeps the machine's own size** until another is chosen: the
  listed size its cpu and memory match is marked Current; a spec matching
  none shows a card of its own first, Current, with its cpu and memory,
  chosen and marked "Current, no listed size", and is never moved to a
  listed size by itself. A container's disk starts at the disk it has and
  never follows a chosen size: a disk grows and never shrinks, so it grows
  only when the person types a larger one. Its smallest is the disk its
  machine holds once placed, and before that the disk the spec asks for,
  in whole GiB rounded up. A stored disk that is not whole GiB, such as
  `10G`, is sent back as it is, and checked only once the person changes
  it.
- **A machine is resized on its edit page.** Its head and its row's menu
  offer Edit, Start or Stop, Edit labels and Delete, and no Resize: one
  place changes a machine's shape, with what applying does beside it.
- **Edit, Start and Stop show only when TestPermissions holds the
  kind's apply permission** (`compute.containers.apply`,
  `compute.virtualmachines.apply`), and Delete only its delete permission,
  as "What a control is shown for" says; the edit page states the refusal
  once the answer gives one. Edit is not offered for a machine being
  deleted, whose edit page says so and holds no form.
- **The sizes are the platform's presets**, read from the API
  (`MachineSizeService.ListMachineSizes`, `web/src/lib/machine-sizes.ts`,
  `machine-sizes.md`); the console holds none of its own. The create form
  shows them by their `order` and fills the machine's cpu and memory from
  the chosen one; `?size=` takes a size's name, and a name the platform
  does not list chooses the first. A size's card states its cpu and
  memory, not its disk. The cards are one row on a wide screen, whatever
  their number, Custom last, their lines level across the row. A size the
  shape rules refuse, stored before them, is not offered, since a machine of it
  would be refused; lists still name machines by it. A list's size badge
  is the listed size whose cpu, memory and CPU baseline the machine has,
  and none when no size matches.
- **Custom, after the sizes, is a shape of the person's own**, set on two
  rulers so that a shape the rules refuse (`shapeProblem`, the apiserver's
  rules) cannot be set (`web/src/components/size-sliders.tsx`). The card
  states the shape as the other cards do, and the rule in small print,
  "0.5–8 GiB per vCPU". Chosen, a panel as wide as the cards' row opens
  under them, starting from the shape chosen before: a memory ruler that
  stops at the common shapes (0.25, 0.5, 1, 1.5, 2, 3, 4, 6, 8, 12, 16,
  24, 32 GiB and on) up to twice the platform's largest size, and a vCPU
  ruler up to twice its largest vCPUs. The vCPUs the memory does not allow
  are a hatched stretch with no ticks, which the pointer cannot reach,
  with a note under it ("5+ need more memory", "1 needs less memory");
  moving the memory moves the vCPUs into its range. Ticks are short and
  thin, the pointer a small bar: the panel is a control, not a feature of
  the page. Beside each ruler a field takes a value typed: memory any
  whole number of 256 MiB steps, which becomes a stop of its own, vCPUs
  any the memory allows; a value refused is marked and not taken. Memory
  goes out as whole Gi, or as Mi when it is not. With no size defined,
  Custom is the only card and is chosen. An edited machine whose shape is
  no listed size shows it as a card of its own, Current, beside Custom, and
  its shape is a stop of the rulers.
- **The disk is chosen apart from the size**, as GCP and AWS choose a boot
  disk apart from the machine type. The create form's Disk field takes
  whole GiB, at least the minimum its heading states: 2 GiB, or for a VM
  its image's smallest disk (`imageFloorGiB`) where that is larger. It
  starts at the chosen size's disk (for Custom, the size's chosen before
  it, or 10 GiB with none), or that minimum where it is larger, and
  follows the size and the image until the person edits it. Below the
  minimum, or not a whole number, the field states the fact and the form
  sends nothing. The manifest and the summary
  show the value typed, refused or not. It goes to a container's
  `resources.disk` and a VM's `rootDisk.fromImage.size`. Beside the
  field its minimum: "≥ 2 GiB", "≥ 30 GiB for ubuntu-24", or on an edit
  "≥ 20 GiB, never shrinks".
- **A VM's Disks are its boot disk and its data disks**, one section
  (`web/src/components/vm-disks.tsx`): the boot disk's size, then the
  project's disks attached after it in order (`spec.disks`), each chosen
  from a list where a root disk or a disk another machine holds is shown
  and cannot be chosen. A disk is made on New disk, not here.
- **A VM declares file shares as a container mounts them**, with the same
  picker (`web/src/components/volume-picker.tsx`, `vm`): file shares
  alone, no target, as the VM mounts a share itself, each read-only or
  not, and a share on none of its networks offered with the two ways to
  reach it. Switching Kind on New machine drops the interfaces and share
  changes made for the other kind's shares.
- **A machine's Advanced section is folded.** A container's holds its
  process; a VM's its SSH keys, one a line, and its user data with its
  size against the 16 KiB the API takes (`web/src/components/vm-advanced.tsx`).
  Neither is needed to reach a VM: `hangar ssh` signs in without a key.
- **Port forwards are made with the machine**, on New and Edit, both kinds
  (`web/src/components/machine-port-forwards.tsx`, `forwardPlan` in
  `web/src/lib/port-forwards.ts`): rows of protocol, port and, for a
  machine of several, interface, each leading to a random public port. An
  edit lists the forwards that lead to the machine with their address.
  Each new row is a PortForward named from the machine and port, never a
  name the project holds; a row removed is deleted. On create the forwards
  are applied first, each waiting for its machine, so a plan's limit
  stops the create before the machine is made; a machine then refused
  takes them back. On an edit the machine is applied first, when it
  changed, then the forwards. A port no security group of the row's
  interface lets in is said under the row.
- **A size's card is over quota by the disk it starts at**, with its cpu
  and memory: the larger of its disk and the floor, never the disk typed.
  A raised disk past the project's disk limit is stated under the Disk
  field and above the submit button only.
- **The quota warning reads the project's status**: its limits, the smaller
  of its own and its tenant's, against its own usage. A creation that goes
  past the tenant's limit through other projects' usage is refused by the
  API, and the form shows that refusal.
- **Logs** are `MachineCapabilityService.Logs`, the server stream `hangar
  logs -f` reads, followed while the page is open. The end of a boot is a
  rule across the log saying how the process ended and what came of it:
  booted again (a later boot is in the log), or, for the last, what the
  restart policy does next. A container whose boots ended three times in
  ten minutes gets a warning above the log that it keeps starting over,
  and that a command that exits at once does this. The count is the
  console's, from the log it holds; the API keeps no restart count. The
  log is coloured as a terminal would colour it, from its ANSI SGR codes
  (`web/src/lib/ansi.ts`), in a palette toned for each
  theme (`--ansi-0` to `--ansi-15`); every other escape sequence and
  control character is dropped. It opens at its end and, while scrolled to
  its end, stays there as lines come; scrolled up, it stays where it is
  read, with a button back to the end that says when new lines came.
- **A container has a terminal**, `hangar exec -it … -- sh` in the browser:
  the exec WebSocket (`streaming-transport.md`, `web/src/lib/exec.ts`) under
  xterm.js (`web/src/components/terminal.tsx`). It is in two places, one
  component: a Terminal card on the container's page, folded to its header
  until Connect, so opening the page starts no process; and a page of its
  own, `/projects/<project>/containers/<name>/terminal`, opened from the
  header's Terminal button or the card's Full page, which connects on
  opening. The two show the machine's one terminal of the browser tab:
  moving between them, by Full page, the header's button or Back, carries
  the terminal and its process along, scrollback and size to the new view
  included, and the page connects only when it is handed none still
  connected. Both are shown only when TestPermissions holds
  `compute.machines.exec` at the project; the page states a refusal once
  the answer gives one. A container being deleted or not running takes no
  terminal, and the card and page say which. A refusal before the upgrade
  reaches a browser with no reason, so a terminal that did not connect says
  so and names the `hangar exec` command, which shows the API's reason. It
  draws through WebGL, loaded before the terminal opens: xterm's DOM
  renderer colours text with injected `<style>` elements, which the policy
  below blocks, and the policy is not widened for it. xterm 6 still injects
  one for its scrollbar, which the policy blocks and `web/src/styles.css`
  replaces (xtermjs/xterm.js#4445). The DOM renderer cannot lay text out
  under that policy, so where WebGL is missing the terminal draws nothing
  and names the `hangar exec` command instead; a context the GPU takes back
  is asked for again. xterm loads only when a terminal connects. Leaving
  the machine's page and its terminal page for any other page ends the
  process, also when the browser keeps the page in its back/forward cache;
  a reload or another tab starts its own. A failed poll of the machine
  lists keeps the page, and a terminal open on it, on the last answer under
  a banner.
  A virtual machine has the same card and page
  (`/projects/<project>/vms/<name>/terminal`), on the same exec WebSocket
  with no command: the apiserver logs in over SSH as the image's default
  user and opens its login shell (`vm-ssh.md`). It is shown when
  TestPermissions holds `compute.machines.ssh`, not exec's, as logging in
  to a VM is, and the page says that it logs in as the image's default
  user, a few seconds after the VM's first boot.
  Its CLI line is `hangar ssh`. The VM's page shows the host key the
  apiserver recorded on its first login, as `ssh-keygen -l` writes its
  fingerprint, and when; Forget host key, behind a dialog that says the
  next login then trusts whatever key the VM shows, is offered where
  TestPermissions holds `compute.virtualmachines.apply`
  (`web/src/components/host-key.tsx`).
- **The Runs on panel says where the machine stands** on its way to a
  host, in its header where the host's name goes once it is placed
  (`web/src/components/runs-on-panel.tsx`, the state from
  `web/src/lib/runs-on.ts`):

  | State | Read from | Header | Body |
  |---|---|---|---|
  | Scheduling | asked to run, no placement, not refused | "Scheduling…" | empty, a faint light sweeping across it |
  | Not schedulable | the Machine's `Scheduled` condition False; the Machine not known, the container's or VM's `Ready` reason `Unschedulable` | "Not schedulable", in the warning colour | the scheduler's message, as a sentence |
  | Held back | not placed, the container's `Ready` reason `MachineHeldBack`, such as for a file share on no node yet | "Held back", in the warning colour | the API's message, as a sentence |
  | Stopped, never placed | stopped, no placement | nothing | empty |
  | Placed | `status.placement` | the host's name | the host's drawing and rows |

  A placement wins over every other state. A held back container's
  lifecycle shows Scheduled as not reached, marked "Held back"; the reason
  is said once, in this panel. A machine on no node has never booted, so
  its Recent logs card states that it has not started and asks for no log.
  Before placement
  nothing of the hardware is known, so nothing of it is drawn: the empty
  body is as tall as a placed one, so the page does not move when the host
  comes, and the sweep covers it to the card's rounded edges.
- **A host arrives only when watched.** When the placement comes while the
  page is open, the host's lines trace themselves, its LEDs light one after
  another and its rows fade in in order, about a second in all, after a
  moment's pause (0.3 s) that lets the eye land on the page first. Scheduling
  is usually done before the page the create form opens has loaded, so that
  page plays the arrival once for the machine just created, on a host
  already there (`web/src/lib/just-created.ts`, in memory only). Any other
  page that opens on a placed machine, a reload included, shows its host
  with nothing played. Under
  `prefers-reduced-motion` nothing sweeps and the host replaces the empty
  body at once.

### Memory pools

Settled with the owner on mock screens before they were built
(`memory-pool.md` for what a pool is). The words are Dedicated and Shared
for a machine, "reserved" for what a machine keeps and "limit" for its
memory, chosen to read plainly to people whose English is a second
language; the plan's percent is never shown.

- **The console treats a tenant as pooled** when its plan's
  `memory_limit_percent`, read from the project's or the tenant's
  `status.limits`, is above 100 with a memory limit, and its
  BillingAccount, read only where the caller may, is not PAY_AS_YOU_GO
  (`web/src/lib/memory-pool.ts`). Without a pool nothing below is drawn
  and every screen is as before.
- **The machine form asks Dedicated or Shared under the size**
  (`web/src/components/memory-share.tsx`), Dedicated first, each with one
  line: "All 4 GiB reserved." or "2 GiB reserved, up to 4 GiB while Acme's
  other machines leave memory free." Shared reserves memory ÷ the plan's
  percent in 256 MiB steps, following the size, until "Change reserved
  memory" opens a field; the summary says "Shared memory, 2 GiB reserved"
  and the manifest carries `memoryReserved`. The quota check counts the
  reservation against the memory limit and the memory against the plan's
  percent of it ("shared memory"); a Dedicated size past the memory limit
  adds "Shared counts only its reserved 2 GiB." to its notice, the one
  place the choice is pointed at. An edit lists a reservation's change as
  restarting nothing, or as "Takes effect at the next restart" for a
  running machine whose Machine names no pool yet: the API does not say
  whether a running machine has joined its pool's slice, and that is the
  case it can tell. An edit writes the reservation shown whenever it
  differs from the stored one, so a resize never keeps a stale one.
- **The Overview's Memory tile of a pooled tenant says what is reserved and
  what may be used**: "24 reserved · 36 up to / 40 GiB", the reservations
  of machines asked to run (`usage.memory`), which the plan's memory holds,
  then the memory those machines may grow to together
  (`usage.memory_ceiling`), which may pass it. Its bar is solid for what
  is reserved and light up to what they may grow to, full past the plan;
  its colour follows the plan for what is reserved and the real cap, the
  plan's memory times its percent, for what they may grow to, from 80% of
  either, so 7 up to of 8 with a 16 GiB cap is not amber. What the project
  may still reserve is in the title. In a tile too narrow for that line (a
  container query, as it depends on the tile's width, not the screen's),
  "Memory reserved" heads "24 / 40 GiB" with a note, "up to 36 · 16 left",
  shorter where it does not fit, beside it or, on a phone, under the bar,
  as every tile's note. Chosen by the owner from
  three mock screens (2026-12-02) after the tile read "36 / 40 GiB · 16
  GiB left", the headline of what machines may grow to and the note of
  what is left to reserve, which did not add up; over making what they
  may grow to the headline against the cap, which would show the percent.
  "Up to" over "limit", which read as the plan's limit. A tenant's Projects
  table heads its memory column "Memory (reserved)", which is what it
  counts.
- **The vCPU tile of a tenant in a CPU pool** (`cpu-pool.md`) counts the
  vCPUs of machines asked to run against the plan's CPUs: past them, "2
  over plan · shared", and how often the pool held its machines back in
  the last hour, "slowed 12%", from the nodes
  (`TenantCapabilityService.CPUPoolUsage`), shown from 1%. Both go in one
  note, the longest of "2 over plan · shared · slowed 12%", "2 over plan ·
  slowed 12%", "+2 · slowed 12%" or "slowed 12%" that fits. A project's
  says too what it may add, "can add 62": vCPUs share the plan's CPUs, so
  what may be added can be more than the plan's CPUs, which "62 left"
  beside "/ 48" read as a mistake (the owner, 2026-12-02). It says so past
  the plan as well, "2 over plan · can add 10", "+2 · can add 10", "can
  add 10" or "+2", where "shared" gives way to it, so the practical ceiling
  is still readable (the owner, 2026-12-04, after a user past their plan
  could not tell it); slowed, after the slowed share, which is kept first
  where both do not fit: "slowed 12% · can add 5", "2 over plan · slowed
  12% · can add 10", "+2 · slowed 12% · can add 10", "+2 · slowed 12%".
  Red at "can add 0". The title always ends with the whole sentence, "This
  project may add 10 vCPUs more." No percent is shown, nor the cap it
  makes. A pooled machine's Usage card says under its CPU plot "Shares
  your plan's 4 CPUs with your other machines", with "· slowed 12% in the
  last hour" from 1%. The
  create and edit forms hold vCPUs to the plan's CPUs times its percent in
  a CPU pool.
- **The Overviews' pool card shows who uses the pool now**
  (`web/src/components/pool-card.tsx`), right under the tiles, on the
  tenant's Overview and a project's, for a pooled tenant only, from
  `TenantCapabilityService.MemoryPoolUsage` every 10 s. Once the page knows
  the tenant is pooled, from the tile's own read, the card holds its place
  as a blank card of the same height until the first answer, so what is
  below it does not move when that comes; it goes, and what is below moves
  up, only when that answer fails or the tenant turns out to have no pool.
  An answer not of now, its nodes' read older than 30 s, a node unread, or
  the last ask failed, dims the strip and adds "not current" after
  "Memory"; asks failing for two minutes past the last answer take the
  card away. One strip scaled to the pool's size: the Dedicated machines,
  then the Shared ones, largest first, each as long as the more of its
  reservation and what its guest uses (what it holds when the guest does
  not say, its reservation when its node cannot tell either). Within it,
  what the guest uses of its reservation is dark, the rest of its
  reservation light, and what it uses past its reservation, borrowed from
  the tenant's other machines' unused memory, striped; then the bare
  track: memory nothing reserves and no guest uses. Drawn first by what
  each guest held, the strip read full whenever the machines' limits added
  up past the pool; then by what each guest uses (2026-11-27), which hid
  the reservations the tiles count; the owner chose this, with the word
  "borrowed", on mock screens (2026-12-02), then "over reserved", which says
  what it is beside "reserved" without asking whom from (2026-12-02). The scale's left end says
  "7.3 GiB in use · 24 GiB reserved · up to 36 GiB · 16 GiB not
  reserved", shorter where that does not fit. On a project's Overview the
  other projects' machines, with what the API summed of those the caller
  may not read, are one muted piece, drawn the same way, its borrowing
  what its use passes its reservations by, named "Other projects" where
  it is 84 px wide or more; the scale then reads "This project 2.4 GiB in
  use, 2.5 GiB reserved, up to 7 GiB · other projects 2.5 GiB in use, 2
  GiB reserved · 3.5 GiB not reserved", shorter where it does not fit. When
  what is reserved, or what is in use, nearly fills the pool (under 1/8
  GiB left of it), the track's edge turns ink and the scale says only the pool's size, in
  bold. As borrowing uses other machines' idle reservations, what is
  drawn can pass the pool's size; the segments then share the track in
  proportion, and the strip is not full for it (the owner, 2026-12-02,
  after a review). The legend reads "in use · over reserved · reserved · free"; no
  percent. A machine
  stopped for memory within the day has a faint red tint and a stop glyph
  before its name, one whose balloon does not follow a faint amber tint
  and a warning glyph (the owner's choice of three markings on mock
  screens); too narrow for its name, a segment shows the glyph alone,
  centred, and the same glyphs lead the list rows' state lines. Hover or
  focus opens a machine's card (name, kind, project, state, "1.4 GiB in use
  · 1 GiB reserved · 0.4 GiB over reserved · up to 4 GiB", or "4 GiB
  Dedicated", shorter when it does not fit, "Size from what it holds" or
  "Size from its reservation" under a segment drawn so,
  and its problem), the other segments dimmed; a click opens the machine.
  A machine's card opens over the strip, above the legend's line, from
  where its segment is drawn and kept within the strip's width: under it,
  it hid the CPU row once that row was always open (the owner, 2026-12-02). A tap pins it with the name as the
  link, and a press anywhere else closes it and still reaches what it
  pressed. On a narrow screen (under 640 px) the card opens wholly above
  the legend and the strip, so a finger's card hides neither, and every
  segment is at least 26 px wide: past as many as fit, the smallest of the
  caller's own become one "+N" piece, whose card names them, before the
  other projects'.
- **The pool card shows a CPU pool under the memory strip, its live strip
  always** (`web/src/components/cpu-pool-row.tsx`), for a tenant in a CPU
  pool (`cpu-pool.md`), from `TenantCapabilityService.CPUPoolUsage` every
  10 s. Under a rule, its head: "CPU", then a sparkline of the hour by
  minute, 60 bars on a grey baseline, each as tall as the CPUs the pool's
  machines used in that minute against the hour's busiest (one CPU at
  least), grey, amber where the pool slowed its machines, then "last hour
  avg 3.7 · peak 12.4 CPUs", shorter where it does not fit, then "slowed
  12%" for the hour from 1%. Minutes from nodes that do not measure their
  use draw their slowed share, amber, against the hour's most slowed of
  them. Under the head, a
  live strip scaled to the plan's CPUs, each running machine as long as
  the CPU it used over its latest 10 s sample, largest first, in one
  mid-grey tone (CPU keeps nothing reserved), idle CPUs the bare track,
  its scale "3.3 CPUs in use now"; under 1/8 CPU idle the edge turns ink
  and the scale says only the plan's CPUs, bold, as memory's. Collapsed
  until the pool slowed its machines, as first chosen (2026-11-27), the
  row never opened for a pool held to more CPUs than its node has, whose
  limit never slows it, so it said nothing of how busy the machines were;
  the owner chose the strip always, and the hour's use, on mock screens
  (2026-12-02). The head is amber while the pool has slowed its machines
  in a minute ending within the last 5 minutes, and stays so until 5
  minutes after the last slowed minute any answer showed, so an answer
  missing it does not turn it back and forth. Hover, focus, click and tap
  are as on the memory strip, on a narrow screen the card opening above
  the row's head and strip; a machine's card reads "1.6 CPUs now · 2
  vCPU", and the machine open in either strip lights in the other. On a
  project's Overview the other projects' machines are one muted piece; a
  machine with no sample lately has no piece. Only a machine is lit across
  the strips: the "other projects" and "+N" pieces hold different
  machines in each. A stale answer (as memory's) dims the row and adds
  "not current" after "CPU". Until its first answer the row holds its
  place, blank and as tall; it goes if that fails, or when the answer says
  the tenant is not pooled (its `pooled`), as for a viewer of a tenant
  paying as it goes who may not read its BillingAccount. A tenant in a CPU
  pool and no memory pool has the card with the CPU row only (the owner's
  decision, 2026-11-27). The vCPU tile keeps its "slowed" note.
- **A Shared machine's memory reads "1–4 GiB" in lists**, its reservation
  to its limit, "–4 GiB" in the lighter grey, in the container and VM lists
  and the project Overview's table, where a "Shared" badge stood before
  (settled on the pool card's mock screens); a Dedicated one reads "4 GiB".
  Its page's head is still marked "Shared". Its page's Summary has a
  Memory row, "Shared · 4 GiB limit · 2.6 GiB available now · 2 GiB
  reserved", what is available being
  its memory less its balloon from its node's Usage; its Usage card draws
  that as a dashed line on the memory plot. What the node says is shown
  where it happened: a VM killed for its pool's memory (`OOMKilled`) is a
  banner and a line under the row's state for a day after the kill, its
  time read from the condition's message, then only the condition. A
  balloon that does not follow (`BalloonResponsive` False) reads "Not
  sharing memory" under the row's state, and on the page "<name> isn't
  sharing its memory" with why in plain words: its memory driver has not
  responded for how long, so it cannot give back memory it is not using and
  the tenant's other Shared machines cannot use it; it keeps running, and a
  restart fixes it. It hides what is available, which it makes untrue.
  Settled with the owner, over "not giving memory back", which said what
  happens but not why. A kill that left the machine down already has its
  Failed banner, so it gets no second one.

### Burstable machines

Settled with the owner on screenshots (`cpu-credits.md` for what a
burstable machine is). Burstable is a series of sizes of its own, kept
apart from the standard sizes so the form leads to Standard; the words are
plain, for people whose English is a second language.

- **The burstable sizes are the administrator's**: the `MachineSize`s with
  a `cpu_baseline` (`machine-sizes.md`); the rest are the standard sizes.
  The console holds none of its own.
- **The Size step has two tabs, `Standard` | `Burstable`**, a segmented
  control above the cards, Standard first and chosen unless the form
  opens on a burstable size. The Burstable tab carries a green pill "up to
  N% less": the largest saving of a burstable size against the same shape
  at standard prices, rounded down to a multiple of ten (`burstSaving` in
  `web/src/lib/billing.ts`); no pill when none saves ten percent. The tabs
  show only to a PAY_AS_YOU_GO tenant with burstable sizes to offer, or on
  the edit of a burstable machine. Custom is standard only. A burstable
  size sends its baseline as `resources.cpu_baseline`, and the Summary
  says "Burstable, 20% baseline". A FIXED tenant sees no tabs and no
  burstable size (`web/src/pages/create-machine.tsx`).
- **Cards fill as many columns as fit**, each at least 150px wide, so a
  series of three is never stretched or squeezed to the other's count. A
  card states only its label, "2 vCPU · 4 GiB" on one line, and its price;
  the Current and Over quota marks stay.
- **One panel under the cards describes the chosen size.** Standard: "All
  of its CPU and memory is yours, all the time." for a tenant in no pool.
  In a memory pool (`memory-pool.md`) it speaks of the CPU alone, as the
  Dedicated or Shared choice under it says what of the memory is reserved:
  "All of its CPU is yours, all the time."; in a CPU pool (`cpu-pool.md`)
  "All of its memory is yours. Its CPU comes from your plan's CPU pool.",
  and in both "Its CPU comes from your plan's CPU pool." Short, for a
  customer, with nothing of how the pool holds its machines back; "CPU
  pool" is the name the Overviews' pool card shows (the owner, 2026-12-02).
  Burstable: what it is
  for (mostly idle, sometimes busy) and that it can drop; a CPU row,
  "1 vCPU ↓ 20% baseline when its CPU credits run out"; a Memory row,
  "↓ 0.5 GiB guaranteed; the rest can be taken back when the server is
  busy"; and "It earns CPU credits while idle, so short bursts run at
  full speed." No bars, and no advice to choose Standard (owner decision).
  The Memory row shows only while the platform runs with the host memory
  pool (`--host-memory-pool`, `docs/decisions/memory-pool.md`), for a
  PAY_AS_YOU_GO tenant, and for a size that reserves less than its memory.
  WhoAmI's `burstable_memory_reserved_percent` says the percent, and 0
  means no pool. The reservation is that percent of the memory, rounded
  up to 256 MiB, as the apiserver reserves it (`burstReservedMiB` in
  `web/src/lib/machine-sizes.ts`). Under the same conditions the Summary
  says "0.5 GiB memory guaranteed" under "Burstable, 20% baseline", on
  the new-machine form and the edit form alike.
- **A PAY_AS_YOU_GO tenant sees each size's price a month on its card**,
  "TWD 53 / mo": its hourly price × 730, rounded to a whole unit
  (`monthlyPrice`), standard and burstable alike, and Custom's once its
  shape is one the rules take. The hourly price is its vCPUs and memory
  while it runs, at the price list in effect, a burstable size's vCPUs at
  their own price or, unset, at cpu's times the baseline, as the meter
  rates them, and its memory, at its reservation while the Memory row
  shows (`sizePrice`). A burstable card follows its price with the
  same cpu and memory at standard prices, struck through
  (`standardSizePrice`). The Summary shows "Price TWD 53 / mo" (with the
  struck-through price for a burstable size) and under it "0.072 / hour
  while running". The disk is billed apart and not counted. A FIXED
  tenant pays its plan and sees no price anywhere.
- **An edited burstable machine opens on the burstable sizes**, its own
  marked Current, and a standard size from them lists "CPU: Burstable 20%
  → Standard" as restarting nothing. A resize keeps the baseline unless
  another series' size is chosen. A tenant that left PAYG still edits its
  burstable machine in that series.
- **Credits are on the machine's page alone**: one line under the CPU plot
  of the Usage card, "Burstable 20% · 412 credits · about 4 h at full
  speed", from the node's `Usage` (`cpu_baseline`, `cpu_credits`,
  `cpu_held`), or in amber "Burstable 20% · out of credits, held to 20%".
  It adds no card and keeps the card's height but for that line. Nothing
  of credits is on the Overview or in lists (owner decision).
- **A burstable machine is marked "Burstable 20%"** beside its size, in its
  page's head and its list's row. A size badge matches a listed size by
  its baseline too, so a burstable machine reads B2, not S.
- **Billing names the burstable items** "vCPU, burstable 20%" and "vCPU,
  burstable 40%" on statements and price lists.

### A project's usage

Settled with the owner on screenshots of mock data. What the figures count is
in `project-usage.md`; the pages read `ProjectCapabilityService`
(`web/src/lib/project-usage.ts`, `web/src/components/project-usage.tsx`).

- **How busy the whole project is comes first, which machine is using it
  second.** The Overview has one row, "In use now": CPU, memory, disk and
  network now, over a small line of the hour. The whole row leads to Usage,
  a page of its own under Overview in the sidebar
  (`/projects/<project>/usage`): a chart of each, the running machines, disk
  space, and the time spent waiting.
- **The machines are a table sorted by any column**, by CPU at first, the
  busiest first and one with no value last; on a phone, a list with "Sort
  by". "Fullest disk" is the one of a machine's disks with the least room
  left, amber from 80% as limits are. Machines the caller may not read are
  one line, "2 more machines your role does not show".
- **What counts differently is not added up.** Containers' memory and VMs'
  ("VMs, on host") are two lines of one chart, and containers' files and
  what other disks store are two bars. A kind the project has none of is not
  shown.
- **Pressure is called "Waiting"**, "34% on IO": the share of the time some
  task of a container waited. The project's is its highest container's, and
  says so. It is never amber, as no share of it is bad by itself. A VM has
  none and shows "–".
- **Unknown is "–", never 0**, and breaks a line. A figure without some of
  the running machines says "Leaves out 2 machines" under it, on the
  Overview's row too. Hosts not read are a page banner on Usage and a word
  in the row's head, "1 host could not be read"; what only they could tell
  is "not known", not none. A value too small to show is "<0.01".
- **A machine's Usage card has the same for it alone**, under its CPU and
  memory: disk, network, its disks' space and, for a container, the time
  spent waiting.
- **The pointer on a chart reads the minute under it**, its time and every
  line's value: on the Usage page's charts and the card's CPU and memory. The
  small lines have no such note, nor do Monitoring's charts.
- **It is asked every 10 s, and watched only on the Usage page of a project
  sampled fast**, as each watch holds one of the tenant's machine calls on
  every node. A watch closes with the tab hidden or the page left. One that
  fails, or says nothing for 30 s, gives way to asking every 10 s and is
  tried again 30 s later; asking goes on until a watch answers. The page's
  head says how often its figures come. Later answers have only what is new,
  and are joined to the hour held; when a host is read again the whole hour
  is asked for, and each minute kept from the answer that leaves out fewer
  hosts. A machine's own minutes from
  before it stopped, or was another size, are dropped; a restart within a
  minute at the same size cannot be told and keeps them. A hidden tab asks
  nothing.
- **"Usage sampling…"**, every 10 s or every 2 s, is in a project's "..." and
  its row's menu, after Rename. It shows only to whoever may apply the
  project and holds `tenancy.tenants.apply` at the platform, as the API lets
  no one else change it, and applies as Rename does.

### Disks and images

Settled with the owner on the screens, before they read the API.

- **Disks have a list and a page; so do images.** They sit in the sidebar's
  Storage group. A disk shows its phase (Pending, Available, In use), its
  size on its node with the size it is growing to when its spec asks for
  more, its source ("Source": blank, or a copy of an image), its node
  ("Not placed yet" until a machine using it is placed), what it is used
  as, and on its page what it was made as. When the disk's `Ready`
  condition, which its node writes, is False, its reason shows under the
  phase, and on the disk's page as a banner.
  When a placed disk's `Allocated` condition, which the apiserver writes, is
  False (a growth not granted, such as `ResizeDoesNotFit`), its reason shows
  next to the size it is growing to, and on the disk's page as a banner
  with the API's message. A disk not yet placed is `Allocated` False too
  (`WaitingForFirstMachine`); that blocks nothing and is not shown.
- **"Used as" is the API's `status.attachment`, read as it is**
  (`container-volumes.md`, `web/src/lib/storage.ts`): "Boot disk of web
  · vda", "Data disk of web · vdc", "Volume at /data of api" (with
  "read-only" when it is), its Container or VM linked to that page; "Not
  attached" when the attachment is unset. The console infers nothing from
  where a disk is attached: the apiserver alone says what it is used as.
  "Made as" is the `hangar/intended-use` label, Boot disk or Data disk, or
  "Not recorded" for a disk made without it; it is the user's own label
  and restricts nothing, so a disk made as a boot disk can be used as a
  data disk. A VM's root disk made from an image says so, from its
  `virtual-machine` annotation and owner reference.
- **Three actions on disks: new, grow and delete.** Each is the API's own
  call, and its error is shown on the page or in the dialog that asked
  for it.
  - New disk is a page (`web/src/pages/create-disk.tsx`) whose first
    section is the disk's type: a **Boot disk**, a copy of an image chosen
    among the usable ones, each with its smallest disk, the size held to
    that image's floor; or a **Data disk**, blank, the default. Under the
    size, "Can grow later, never shrink." The type sets how the disk is
    made, and is written as the label `hangar/intended-use: boot` or
    `data`, settled with the storage workstream: a user-space label
    recording intent alone, which restricts nothing, so any disk is
    attached either way later. The manifest shows it.
  - New disk never replaces a disk, as machine creation does not
    (`web/src/lib/create.ts`): nothing is sent until the project's disks are
    known and the name is not among them, and the one apply it sends is
    create-only, so a name taken since is refused with `AlreadyExists`,
    shown as "A disk named X exists in this project." The page's CLI is
    `hangar apply --create-only`.
  - Grow sets `spec.size`: it reads the disk and applies it back with only
    `spec.size` changed at the version read, as start and stop do. The
    dialog states the current `spec.size` and what the node holds. Its
    smallest size is what the node holds (and, for a disk of an image, the
    image's smallest disk), so a growth not yet granted can be withdrawn,
    as the API allows. When the disk read already has the size asked for,
    or has changed so that the request no longer goes the way it did when
    asked, nothing is applied and the dialog says so. When the disk is
    attached, the dialog says that growing restarts that machine, which is
    what happens (`machine-model.md`, `storage-zfs.md`); for a disk
    attached to none it says nothing of restarts.
  - Delete asks for the name to be typed and says what goes with the disk.
    On a disk attached to a live machine it names that machine, and
    shows the API's refusal when it comes; when that machine is being
    deleted, the API does not refuse, and the dialog says the data goes
    once the machine is gone.
- **Of an image, the console changes only its labels**, and only for
  whoever holds `storage.images.apply` at the platform, which normally only
  platform administrators do; they write images (`vm-images.md`). An
  image's smallest disk is the larger of its `min_disk_size` and its own
  size, as admission holds disks to. An image's page offers "New disk
  from it", the New disk page (`/new/disk?image=<name>`) on a boot disk
  of that image; it is disabled for an image at fault (`Verified` False),
  which the page names in a banner.
- **A project's custom images sit above the platform's on the Images
  page** (`docs/decisions/custom-images.md`): their state as the node
  reports it (Capturing, Ready, or Failed with its message), the disk
  each was captured from, its smallest disk and the space it takes, which
  is what counts toward the disk quota. Each has its own page
  (`/custom-images/<name>`), with "New disk from it" while it is Ready
  and Delete, which keeps the disks made from it. Wherever a boot disk's
  image is chosen (New disk, a new VM), the project's Ready images are a
  group of their own before the platform's, and the disk names its
  project in `source.image`.
  - New image (`/new/custom-image`), reached from the Images page, a
    disk's Create image and a VM's Create image (in its page's "..." menu,
    off until the VM is stopped), chooses its source disk from one
    filterable list: the disks that can be captured now first, boot disks
    before data disks; those that cannot are folded behind a count and,
    shown, each says why (its machine runs, or it was never made on a
    node). The console only reads
    this from the disk and its machine; the API decides. The page gives
    the guest command that clears its identity and the stop command for
    the disk's machine, since the platform changes nothing in the image,
    and fills the image's OS, version and default user from the disk's
    image until they are edited. The one apply is create-only.
  - New image's other source is **Upload a file** (`?upload=1`, and the
    Images page's Upload image): a file dropped or chosen, which the page
    reads the first bytes of to say qcow2 or raw and refuses anything else
    or anything past the size a file may be, with what an image needs to
    boot on Hangar (an EFI boot loader, cloud-init reading NoCloud, sshd
    reading `sshd_config.d`), and its name taken from the file's until
    typed. It creates the image for the file's size, with no whole-file
    sha256 (`docs/decisions/custom-images.md`), and starts sending it.
  - **The upload runs in the tab, apart from any page** (`web/src/lib/
    upload.ts`): one chunk at a time, in order, each a `PUT` to the
    upload route with its Content-Range and its own sha256, which Web
    Crypto hashes whole; a 409 moves it to the node's count, a 413 halves
    the chunk, a failure that may pass is tried again after a growing
    wait, and one that cannot stops it. It never uses the route's `GET`,
    which may come without `Origin` and is refused the cookie; it starts
    from the image's `status.received_bytes`. Leaving the image's page
    does not stop it; closing the tab does.
  - **An uploaded image's page** draws its way as a machine's page does,
    on a taxi line (Upload, Convert, Ready, with how much the node holds;
    a failure at the step it happened in), then the upload: this tab's,
    with its speed, time left, Pause and Resume; or, when none runs here,
    how much the node holds, how long until it expires, and Choose file to
    go on from there. A file of another size is refused at once. The
    console keeps nothing of a file between tabs, as it keeps nothing in
    storage, so a file of the same size and other content goes on; the
    node's sha256 in the image's status tells what was sent. While it
    converts, the page says so in words for its user, not how the
    platform does it.
- **Controls are shown as "What a control is shown for" says**: a disk
  list or page asks the project one question, and an image list or page
  asks the project one and the platform one. New disk and "New disk from
  it" need `storage.disks.apply` at the project, Grow and a disk's Edit
  labels `storage.disks.apply`, Delete `storage.disks.delete`, and an
  image's Edit labels `storage.images.apply` at the platform. While the
  answer loads, or when it failed, the control is hidden and these pages
  say nothing about it, neither a refusal nor the failed answer.
- Sizes are whole GiB, read and written with `web/src/lib/quantity.ts`.
  The detail pages show their CLI and YAML, and each form the manifest
  it amounts to, copyable; the list pages are data alone.

### Networks, security groups, addresses and public endpoints

Settled with the owner on screenshots before the pages read the API.

- **The "Network" group** in the sidebar lists the four kinds, and Port
  forwards (below), each with a
  list page and an object's page (`web/src/pages/networks.tsx`,
  `security-groups.tsx`, `addresses.tsx`, `public-endpoints.tsx`). The
  pages read the lists the API serves; which interfaces a network or group
  holds is read from the project's Machines, whose interfaces name the
  groups they are in (`web/src/lib/network.ts`).
- **The actions** are: networks are created and deleted; security groups
  are created, their rules edited, and deleted; addresses are reserved,
  bound, moved, unbound and deleted; public endpoints are created, made
  public or private, and deleted. Each is the API's call
  (`web/src/lib/network-actions.ts`), and its error is shown on the page or
  in the dialog it was asked from. Networks, addresses and public
  endpoints are created on pages (`web/src/pages/create-network.tsx`,
  `create-address.tsx`, `create-public-endpoint.tsx`), security groups on
  theirs (below). Creating never replaces, as for machines
  (`web/src/lib/create.ts`): the form refuses a name in the loaded list,
  and sends one create-only apply, whose AlreadyExists for a name taken
  since is shown as "A network named X exists in this project." Its
  command is `hangar apply --create-only`. Editing a group's rules, and
  binding or moving an address, apply at the resource version of the
  object the dialog or page opened from, with only that field changed: what
  the person chose depends on what they saw, so a newer object is never
  overwritten. The API then answers Aborted, and the form says the object
  changed after it opened and offers to load it again. Making an
  endpoint public or private, and unbinding an address, set one value
  whatever the rest is, so they read the object and apply it back at the
  version read, as start and stop do. Each form shows the manifest it
  applies and the `hangar apply` command; delete shows `hangar delete`.
- **What comes from machines shows their state.** Machine counts, members
  and interfaces show a skeleton while the project's machines load and the
  failure when they did not; Delete stays off until they have loaded, and
  says when they failed.
- **A group naming a network the project lacks** is listed under that
  network, stated as "network NAME does not exist".
- **Delete asks for the name to be typed.** When the console already
  knows the API will refuse (machines on a network, interfaces in a
  group), the fact stands above the Delete button, such as "3 machines
  are on this network.", and the button is off.
- **A public endpoint a container's public port made** offers no action:
  the API sets its spec back and makes it again. Its page says which
  container made it.
- **Every network's built-in group `default`** is a row of the security
  groups list, marked "built in", with what it does: it lets in its own
  members and lets everything out. It is no object and has no page.
- **A security group is made and its rules edited on pages of their own**,
  `/projects/<project>/new/security-group` and
  `/projects/<project>/security-groups/<name>/edit`; the list's `?new=1`
  goes to the first. A rule is a row of protocol, ports and its peer,
  chosen by kind (any IPv4, any IPv6, a range, a group of the network),
  and says what it lets through as a sentence, "Lets in TCP port 443 from
  any IPv6 address"; the group's page states its rules the same way,
  inbound and outbound. Inbound offers presets (SSH, HTTP/HTTPS, ICMP,
  this group). Adding a group's first outbound rule names, above the
  button, the interfaces it then restricts: those in the group none of
  whose other groups has outbound rules, read from the project's machines
  (`web/src/lib/security-group-rules.ts`). Ports
  and ranges are checked as written before anything is sent; the API's
  refusal of anything else is shown as it comes.
- **No hostname is guessed.** The endpoint domain is the apiserver's, so
  the create form shows no hostname; an endpoint's page shows the URL its
  status gives.
- **A public endpoint's custom hostnames** are rows of a label and a
  custom domain (`web/src/components/hostnames.tsx`), on New public
  endpoint while Access is Public and in Edit hostnames: an empty label
  is the domain itself, and a hostname is the domain or one label below
  it, as the API takes them. The domains offered are those of the
  project's tenant that let the project, from the one list of custom
  domains the caller may read; one not verified is marked so in its
  option and stated under its row, as its hostname does not serve until
  it is. While Access is Private the section states that only public
  endpoints serve at custom hostnames, and the manifest holds none.
  An endpoint's page has a Hostnames card: its own URL, then each custom
  hostname with its URL when `status.hostnameUrls` lists it, or that it
  waits for its domain to be verified. Edit hostnames applies at the
  version the dialog opened on, as Edit labels does. Make private is
  off, with the fact above its button, while the endpoint has custom
  hostnames: the API refuses them on a private endpoint.
- **Controls show only when the caller may use them**, as "What a control
  is shown for" above says. Each page asks once, at its project, for what
  its controls need: `network.<plural>.apply` for create, edit rules,
  bind, move, unbind, make public or private and edit hostnames,
  `network.<plural>.delete` for delete.

### Port forwards

Settled with the owner on screenshots of placeholder data before the
pages read the API (`networking.md`, "Port forwards").

- **A port forward has a list, a page and New port forward**
  (`web/src/pages/port-forwards.tsx`, `create-port-forward.tsx`,
  `web/src/components/port-forwards.tsx`, `web/src/lib/port-forwards.ts`),
  last in the sidebar's Network group, and a Port forwards card on a
  container's or VM's page listing the forwards that lead to it, with New
  port forward opening the create page on its first interface
  (`?target=Kind/machine/interface`).
- **A target is a machine, then an interface** (`web/src/components/interface-field.tsx`,
  also New address and Bind or Move): the project's machines grouped as
  Containers and Virtual machines, and an interface select, each named
  with its network ("eth1 · storage"), only for a machine of several.
  A machine not made yet is not offered; its forwards and addresses are
  made by `hangar apply`, which waits for it.
- **Its address is `status.ipv4:status.port`**, in the monospace face with
  a copy button: the port is drawn when the forward is made, the address
  is the shared IPv4 of the node the target runs on, so until it is placed
  on one that has one the page shows the port alone ("port 23817, no
  address yet"). Its page leads with a Connect card: the address, then
  `ssh -p PORT user@IPV4` for TCP port 22, `nc -u IPV4 PORT` for UDP, and
  the address itself for any other port, each copyable, and that machines
  on the same host do not reach it there.
- **The public port is never asked for, nor explained.** The summary says
  "shared IPv4 : random port →" the target; the manifest holds no port.
  Protocol is a two-option segmented control as tall as the target port
  beside it, its highlight sliding across in 200 ms (none under reduced
  motion). The name is suggested from the machine and port (`web-22`,
  `game-19132-udp`), never one the project holds, until edited.
- **Whether its traffic gets in is said on every screen**, read from the
  project's Machines and security groups: the client's own address reaches
  the machine, so a forward is let in only by an inbound rule of one of the
  target interface's groups for its protocol and port from an IPv4 range.
  From `0.0.0.0/0` it is a line naming the rule; from narrower ranges a
  notice; from none (the built-in `default` lets in its own members only)
  a warning, "No security group of web · eth0 lets in UDP port 53", with
  Edit rules of each group. The list's and the card's rows say "No
  security group lets it in" under the state, the page's head says it
  beside the state, and New port forward says it beside the port and above
  the button without stopping the create.
- **Its state is the apiserver's `Ready` condition**: Ready (`Forwarding`);
  Pending (`PortPending`, or no condition yet); Waiting (`TargetNotFound`,
  `InterfaceNotFound`, with the API's message, and `NoSharedIPv4`, said as
  the node having no shared IPv4 address yet); and Deleting, whose page
  has a banner that the port is released once its node has closed it.
- **The actions are Retarget, Edit labels and Delete**, in the head and
  the row's menu as "An object's actions" says. Retarget applies the
  forward at the version the dialog opened on with only `spec.target`
  changed, as Move does for an address, and says the port stays; the
  protocol cannot change. Delete asks for the name typed and says the port
  closes. The CLI name is `pf`.
- **Creating never replaces**, as for the other network kinds, and is off,
  with the fact above the button, once the project holds as many forwards
  as its plan's `port_forwards` allows, read from the project's status as
  the new-machine form reads its limits; the list states the limit under
  its count. Controls need `network.portforwards.apply` and `.delete`.

### Custom domains

Settled with the owner on screenshots before the pages read the API
(`custom-domains.md`).

- **A tenant's Domains** sit in its sidebar's Network group: a list, a
  domain's page and New custom domain (`web/src/pages/custom-domains.tsx`,
  `create-custom-domain.tsx`, `web/src/lib/custom-domains.ts`). The
  object is a "custom domain" wherever it is named. A domain shows its
  verification as Verified, Waiting for DNS, Lookup failed (both in the
  pending colour: the apiserver looks again every minute) or Held by
  another tenant (failed), from its `Verified` condition, with the
  reason and message on its page; the DNS records its status lists, each
  name and value copyable; the projects it lets ("All projects" when
  `spec.projects` is empty); and the endpoints with hostnames under it,
  each serving or waiting.
- **Lists are read whole.** Custom domains are global and the endpoints
  under them are every project's, so each is one List with no project,
  read page by page to the end: the API cuts such a list into pages
  before it leaves out what the caller may not read, so a page may come
  back short or empty with more after it. A domain's endpoints are those
  of the tenant's projects among them.
- **New custom domain** suggests the object's name from the domain, its
  dots made dashes, until the name is edited, and lets every project or
  those chosen. Names are unique across tenants and `NameService` checks
  none of this kind, so a name another tenant holds is known only from
  the create-only apply's refusal, which the form states.
- **Edit projects** is a dialog that applies at the version it opened
  on, as Edit labels does, and says what applying lets and stops
  letting. Leaving out a project an endpoint of which serves under the
  domain is refused by the API, so the dialog names the endpoint and
  Apply is off. **Delete** asks for the name typed and is off, with the
  fact above its button, while an endpoint has hostnames under the
  domain, and while the endpoints have not loaded.
- **Check now** is on the card that says why a domain is not verified,
  while it waits for DNS or its last lookup failed; never for one another
  tenant holds, which no lookup changes, nor once it is verified. It is
  `CustomDomainCheckService.CheckCustomDomain`, which looks at the
  domain's own nameservers at once, writes the status and answers with
  the domain; the console puts that answer in the list it reads, so the
  page shows it without waiting for the next read: verified, or the
  card's message saying what the lookup found. It says it is checking and
  is off while the call runs, and its error stands on the card. The CLI
  card lists `hangar check customdomain NAME` where Check now is drawn.
- **Controls are gated at the tenant**: one TestPermissions answer for a
  list or a page, `network.customdomains.apply` for New, Edit projects,
  Check now and Edit labels, `network.customdomains.delete` for Delete. A
  project's people read the domains that let their project, with no
  control; their reads are per domain, which TestPermissions cannot say,
  so the endpoint form's domains are the list as the API answers it.

### Secrets and service tokens

Settled with the owner on screenshots before the pages read the API.

- **They sit in the sidebar's Access group**, with Members: Secrets,
  Members, Service tokens. Each kind has a list and an object's page
  (`web/src/pages/secrets.tsx`, `service-tokens.tsx`,
  `web/src/lib/credentials.ts`).
- **A secret's values are never shown and never read back**
  (`secrets.md`). Pages show its name, type, keys, registries, state and
  times, and of its spec only the type; a value field an answer held
  anyway is dropped in the list's query function, before the query cache
  keeps the answer. Its content HMAC is not shown. A secret's page shows
  which containers name it, from the project's containers'
  `spec.imagePullSecrets`, `spec.secrets` and env `secretKeyRef`s.
  An opaque secret is labelled Opaque and shows no registries.
- **New secret takes a registry login or a pasted Docker config**: a
  registry, username and password, which the console writes as the
  Docker config `docker login` writes, or the config as given. The
  password field is masked, with `autocomplete="off"`: it is not a
  password for this site, so the browser is not invited to generate or
  save one. New secret is a page (`web/src/pages/create-secret.tsx`). The
  values live in its form's state, and in a ref from its submit until the
  one create-only apply reads it; the call and leaving the page both
  empty the ref. The mutation holds the name alone and leaves the query
  client once the page is gone (`gcTime` 0), and a replay of it sends
  nothing. The page shows the command and no manifest, which would hold
  the values. Creating never replaces, as for disks
  (`web/src/lib/create.ts`). Its command is
  `hangar create secret registry NAME --create-only --from-docker-config FILE`,
  which names a file and never a value.
- **New secret also takes an opaque secret** (`workload-secrets.md`),
  chosen beside a registry login, or opened on it by `?type=opaque`: a
  row per key, its value typed in a masked field or read from a file in
  the browser, the file's name its key when none is typed. A key that is
  not a file name is marked on its row; a key given twice, one with no
  value, and more than 64 KiB in all are refused. Its values go to the
  call as a registry login's do. Its command is
  `hangar create secret opaque NAME --create-only --from-file KEY=FILE ...`,
  a file for every key, never `--from-literal`, which would put a value
  on the command line. Settled with the owner on screenshots (2026-12).
- **Replace value** takes a secret's whole value again, in New secret's
  fields (`web/src/components/secret-values.tsx`): its values are
  write-only, so nothing of the old one is shown or kept. The dialog says
  that the old value, and the registries it holds a login for, is gone once
  applied, and which containers name the secret, the new value counting
  from their next image pull (`secrets.md`). It applies the secret as
  read with `spec.data` the whole new value, every key of its type (a
  registry login's one, `.dockerconfigjson`),
  since apply replaces `spec.data` whole; at the resource version read, so
  a newer secret is refused, said, and moved onto with Reload, as Edit
  labels does. The values go to the call through a ref, as New secret's do,
  and the mutation holds the secret as read, which holds none. Its command
  is `hangar create secret registry NAME --from-docker-config FILE`, which
  builds the secret afresh: the dialog says beside it that the command sets
  no labels, so it drops the secret's, and replaces the secret whatever
  changed since it was read. No manifest is shown, which would hold the
  value. An opaque secret's dialog starts from its keys, each value empty,
  and says every value is entered again: none is read back, and a key left
  out or removed is gone once applied. It says which containers read the
  secret, their files taking the new values at once and their env at their
  next restart; its command is `hangar create secret opaque NAME
  --from-file KEY=FILE ...` for the keys in the dialog.
- **A secret's labels are shown and not edited**: every apply of a secret
  carries its value, which the console cannot read back, so its page says
  beside them that they change only with the value, by `hangar apply`, and
  it has no Edit labels.
- **A service token's secret is shown once**, in a dialog over the New
  service token page (`web/src/pages/create-service-token.tsx`) or the
  Rotate dialog that returned it, with a copy button, and the dialog says
  it is not shown again; closing it after a create opens the token's
  page. The issuer's answer goes straight to that page's or dialog's
  state: the mutation's result holds none, the mutation leaves
  the query client with its dialog, and nothing is kept in storage. The
  dialog is locked: only its Close button closes it, and closing it drops
  the secret. Escape and a click outside do not; when the browser closes
  the element anyway (Chromium does after a few Escapes, with a cancel
  that cannot be prevented), the dialog opens it again with its state.
  The dialog keeps its place in the page whatever the lists do: a list
  that fails to load again, or no longer holds the token, never unmounts
  a shown secret. A list that fails to load again leaves its page showing
  the last answer under a banner that says so. Pages show a token's state
  (Active, Expiring within 14 days, Expired, No secret), its secret's
  first characters as the status gives them, when it expires and was
  last used, and its roles in the project, from the RoleBindings whose
  subject it is.
- **New token** sends one `CreateServiceToken`, with a role to bind in the
  project (none, owner, editor or viewer) and how long the secret works
  (30 days, 90 days, a year, three years); the issuer refuses a name that
  exists. **Rotate** says which secret, by its first characters, stops
  working. **Delete** asks for the name typed and says the bindings
  naming the token go with it, as do secrets' deletes, which say which
  containers name the secret. Each form shows its `hangar token` or
  `hangar create secret` command, holding names and options alone; a
  form's command reads NAME until the name is one the form would send.
  A copy button shows its check only once the clipboard took the text,
  and says "Not copied: the clipboard is unavailable." when it did not.
- **Controls show only when the caller may use them**, as "What a control
  is shown for" above says: `secrets.secrets.apply` for New secret and
  Replace value, `secrets.secrets.delete` for its Delete,
  `iam.servicetokens.apply` for New token, Rotate and a token's Edit labels,
  `iam.servicetokens.delete` for its Delete. Editors
  read tokens and write none (`tenancy-and-iam.md`), so for them the
  token pages have no controls, and an object page's CLI lists only the
  commands the caller may run.

### PCI devices

Settled with the owner on screenshots, 2027-01 (`pci-passthrough.md`).

- **A node's page lists what it offers VMs**, under Resources: each
  device's model as people know it ("GeForce RTX 5060 Ti", its chip under
  it), its name and addresses, whether a VM can have it, and, to whoever
  may read every project's VMs, the VM that has it. To anyone else one that
  works is "Usable", never "Available", as who has it is not known.
- **A VM's form has a PCI devices section for platform administrators**
  (`platform.devices.give`), when a node offers one. A card another VM has or
  that cannot be used stays in sight, saying so, and cannot be picked; nor
  can one of another node. On an edit, anyone else sees the names of what
  the VM has, locked, and no section when it has none.
- **A Burstable size or Shared memory with a device is refused on the
  form**, with the reason, as the API would.
- **A VM's page names its devices**, with the model where the caller may
  read the node. A device whose name starts with `gpu` marks the VM "GPU"
  beside its size. One waiting for its device says so in a banner, with the
  node's reason.

### Platform monitoring and Nodes

Settled with the owner on screenshots of mock data before the pages read the
API (`monitoring.md`): first as one Monitoring page, then split so that the
Overview reads the platform and each node has a page of its own.

- **The platform's pages are an Overview and Nodes**, `/platform`
  (`web/src/pages/monitoring.tsx`) and `/platform/nodes` with
  `/platform/nodes/<node>` (`web/src/pages/nodes.tsx`), for platform
  administrators and sponsors, who see them alike (`tenancy-and-iam.md`).
  They are reached from the picker's Platform button
  ("Tenants and projects" above) and from the palette, whose Pages list
  them as "Platform › Overview" and "Platform › Nodes", only when
  `TestPermissions` at the platform holds `platform.monitoring.read`
  (`useMayReadMonitoring` in `web/src/lib/permissions.ts`); while the answer
  is unknown or failed they are hidden, and nothing is said. The Overview
  states a refusal without that permission, the Nodes pages without
  `compute.nodes.list`. Each page asks for what else it reads only once
  the same answer holds its permission: the Nodes on the Overview, and on
  the Nodes pages the monitoring, which without it a node's page says so in
  its place. What is placed on each node, its machines counted and what is
  held summed, comes from `MonitoringService.ListNodeUsage` under the
  monitoring's permission, never from listing every project's machines
  (`monitoring.md`). A platform page belongs to no project: its sidebar
  holds the platform's pages alone, under a switcher that reads "Platform ·
  Every tenant", with a link back to the project used last, and its crumbs
  name no tenant or project. The palette keeps the project used last as its
  place. `/platform/monitoring`, the page before the split, opens the
  Overview with its `?range=`.
- **The Overview reads the platform, densest first.** Under the title, on
  one line, how many nodes it reads and when Prometheus was asked. Then the
  alerts firing, full width, one line each, most severe and then oldest
  first, each naming its node as a link to the node's page, or "platform"
  for the platform's own; or one line saying none fire. Then Reachability
  and Machines side by side, each with its LED and its word (OK, Warning,
  Critical, No data); the machines' six phases are one row of figures, so
  the two cards stand about as tall. Then a row per node: its host's and
  its services' state as Prometheus reads them, whether it reports and is
  cordoned as its Node says, and its alerts and machines counted; a row
  opens the node's page. Then the API's requests, errors and p99 over 1h,
  24h or 7d (`?range=` opens one). No node's checks or charts are on the
  Overview.
- **Nodes lists each host's capacity to read at a glance.** A row is the
  node, with its CPU model and region under its name, its state, and per
  resource what the host has in bold; a bar of it, the part the host keeps
  for itself (capacity less allocatable) in a light tone and what is
  placed on it holds (the machines' `spec.resources` summed, but for the
  vCPUs and memory of those their node has stopped, with the Disks
  and FileShares there, as the scheduler counts them,
  `MonitoringService.ListNodeUsage`) in a dark one, which takes the pending colour from
  80% of what the host offers, as a quota's bar does; and under it what is
  left for another machine. vCPUs are shared, not reserved
  (`machine-model.md`), so the vCPU column says how many are assigned,
  which may pass what is offered. Then its machines counted, with how many
  of them are stopped, which hold their disk and no memory or vCPU, and its
  last report. A node's page also says what the host keeps, and under its
  memory how much its stopped machines take back if they start.
- **A node's page is that node alone.** Its head says whether it reports,
  whether it is cordoned, its machines counted with how many are stopped,
  and its last report. The
  main column holds its alerts alone, its Host and Platform services cards,
  its CPU and memory side by side with its pools across both under them
  over a range, and its conditions; the side column its chassis drawn as a
  machine's Runs on panel draws it (`web/src/components/chassis-art.tsx`)
  with its placement, its resources as the list shows them, and its
  agent's version, IPv6 prefix and last report. The page changes nothing:
  a Node is system-managed (`apply-semantics.md`), so it shows that a node
  is cordoned, in Kubernetes's word, and offers no control to cordon it.
- **What a value means is the API's.** A check's name and value are shown
  as the apiserver words them, and its state as the API gives it; a check
  Prometheus has no data for is grey, "no data". Machines are counted by
  phase, the six phases in the API's order, with those blocked by the
  platform, those ended by their own program and those in a crash loop;
  Failed is red only while the platform caused a failure, as a program's
  own alerts no one. No tenant, project or machine is named, on the
  Overview or a node's page: the CLI line to list them on the host's admin
  socket is beside the counts, and a node's machines are counted and
  their resources summed from `MachineService.ListMachines` across every
  project, never listed, asked every 30 s as the overview is.
- **Charts are inline SVG** (`web/src/components/series-chart.tsx`): no chart
  library, and nothing the Content-Security-Policy refuses. Points are
  placed by time over the range ending now, a step without a point breaks
  the line, and the API's `alert_above`, when it gives one, is a dashed line
  named in the header; HOST_CPU has none and draws none. A series with no
  point in the range says so in the plot.
- **When Prometheus is not there**, the API answers Unavailable: on the
  Overview one notice stands where the cards, the nodes and the charts would
  be, and on a node's page where its cards and charts would be, the Node
  itself still shown; the alerts, which Alertmanager answers, stay. An
  Alertmanager not there is one line in the alerts card. Unavailable is not
  retried at once; the pages ask again every 30 s (charts every 60 s), as
  lists do.

### Routed networks and IPv4 pools

Settled with the owner on screenshots of mock data before the pages read the
API (`routed-networks.md`).

- **Platform › IPv4 pools** is a list, `/platform/ipv4-pools`, a pool's
  page, `/platform/ipv4-pools/<pool>`, and a form,
  `/platform/new/ipv4-pool` and `/platform/ipv4-pools/<pool>/edit`
  (`web/src/pages/ipv4-pools.tsx`, `web/src/lib/ipv4-pools.ts`). The pages
  ask `TestPermissions` at the platform, as the Nodes pages do: without
  `network.ipv4pools.list` they state the refusal and read no pool; New
  IPv4 pool and Edit show only with `.apply`, Delete only with `.delete`.
  The sidebar and the palette ("Platform › IPv4 pools", after Nodes) list
  the page only once the answer holds `.list`.
- **The list** says per pool its display name over its name, its ranges,
  how the company network reaches it ("Static route" or "Proxy ARP"), its
  nodes ("All nodes" for none), its tenants counted with their names under
  them ("Platform administrators only" for none), and its addresses
  allocated of all with a bar and what is free, from its ranges and
  `status.allocated`. With no pool it says that until one exists every
  network is private (NAT).
- **A pool's page** has a Summary (ranges, how it is reached with what that
  means in a line, nodes, tenants as badges, outbound mail as "TCP 25 and
  465 blocked" or "open", created, UID); **What the company network needs**,
  stated as facts of its mode rather than as steps: for a static route a
  row per range of destination, next hop (the node's own address on its
  uplink, the `status.uplink_ipv4` its Node reports, never its shared
  IPv4; "uplink address not reported" when empty, rather than a guess)
  and node; for proxy ARP the ranges to keep outside DHCP and each node
  that answers ARP with its uplink address, or the same words. Then **Allocations**: a pool's
  status names its ranges alone, so whose each is comes from listing every
  project's networks (`ListNetworks` with no project, which only a platform
  administrator sees whole), those ROUTED from this pool, each row its
  range and size, `tenant / project`, the network as a link, and its
  machines counted as a network's page counts them, from every project's
  Machines; then the free blocks of the pool, each as large as it aligns.
  Its Conditions card, an Addresses card with the bar, and the manifest
  and `hangar get|delete ipv4pool` close it.
- **The form** has six numbered sections: ranges (a row each, its size
  beside it, "+ Range"), how the company network reaches it (two choice
  cards), nodes (a card per node with its place and uplink; one for a
  static route, any for proxy ARP, none being every node), tenants (chips,
  and "Add a tenant…" from the tenants the caller sees), outbound mail (a
  box to tick) and the name with a display name. New is one create-only
  apply, refusing a name in the list before it is sent; Edit applies the
  pool as read with the form's spec, at its resource version, so a newer
  pool answers Aborted and the form says the pool changed after the page
  opened and offers Reload. Edit states, before sending, a change that
  would leave a routed network's range outside the pool. The manifest
  names `announce` by its full enum name.
- **Delete** asks for the name typed; while the pool's status lists any
  allocated range the fact stands above the button, "2 networks use this
  pool.", and the button is off, as the API refuses it.
- **New network offers an Addressing choice** — Private (NAT), chosen
  first, or Company network (routed) — only while a pool the project may
  draw from is readable: one whose `spec.tenants` includes the project's
  tenant (a reader below the platform sees, of a pool's list, the tenants
  they are in), or any pool for whoever holds `network.ipv4pools.apply` at
  the platform, as the API decides (asked only while a readable pool does
  not list the tenant). Company network shows the pool (its
  display name, name and free addresses), a size (/29 to /24, a size with
  no free block off) and the range, the pool's first free block of that
  size suggested and editable; a range outside the pool or across another
  routed network's is stated before sending. A notice says the company
  network reaches the machines only where a security group lets it in.
  The manifest carries `routing: NETWORK_ROUTING_ROUTED` and `ipv4Pool`.
- **A routed network is marked "Routed · <pool>"** beside its range in the
  list and in its page's head; the list's description becomes "IPv4
  networks, private or on the company network" while a pool or a routed
  network exists. Its Summary adds Addressing: Company network (routed),
  its pool, and that it is reachable from the company network through the
  pool's display name, what gets in being what its security groups let in.
  Editing its labels applies it as read, so `routing` and `ipv4_pool`,
  immutable, go back unchanged.
- **A machine's interface on a routed network** carries a "company
  network" tag beside its IPv4 in the Networking card, from the project's
  networks.

### Billing

Settled with the owner on screenshots of a dev apiserver's own statements,
after a first layout of one figure and a table read as too flat
(`billing.md`).

- **A tenant's Billing page leads with three figures**, `/tenants/<tenant>/billing`
  (`web/src/pages/billing.tsx`), under an Account group of the tenant's
  sidebar. A tenant paying as it goes sees what the open period has come
  to, with how far through it is; what the period would come to at its
  pace so far, once a day of it has passed; and what is outstanding, with
  a pending LED while a statement is due. Then what the period is made of:
  one bar of its items in shades of the foreground, the largest darkest,
  and a row each with its quantity, share and amount; then its statements,
  each a Due or Paid pill; and beside them the agreement and the prices in
  effect, with those taking effect next.
- **A fixed-fee tenant sees its plan and fee, never what its holdings would
  cost.** Its figures are its monthly fee with its plan, its next
  statement's day, and what is outstanding; it has no breakdown and no
  prices. Shown its holdings' worth at list prices, a tenant took it for its
  bill, or a reason to hold less: that figure is the platform's, on the
  platform's Billing page and on a statement for whoever records payments.
- **A statement's page reads as a bill.** Its amount leads; an item is one
  line with its amount, and when its price changed in the period, each
  price's part is under it as quantity × unit price. The Payment card says
  whether it is paid, when, and who recorded it. Record payment (a time,
  now unless changed, none ahead of now) or Record as not paid is drawn
  only where TestPermissions holds `billing.statements.pay` at the
  platform.
- **The platform's Billing page** (`/platform/billing`) leads with what is
  outstanding across tenants, what the open periods have come to, and the
  accounts counted by type; then each account with its period's progress,
  what it has come to, its worth at list prices (a fixed account's
  holdings, a pay-as-you-go one's before promotions, so a free trial still
  shows what it is worth), and what it owes; then the statements due, and the price lists. It is listed in the
  platform's sidebar and the palette only where TestPermissions holds
  `billing.billingaccounts.list` at the platform, and states a refusal
  otherwise.
- **A promotion is shown as given, not as a lower price.** One not ended
  yet is a line in the ok tone above the figures ("Early access — 100% off
  what is billed until Jan 1, 2027"), the open period's figure says what it
  comes to before promotions under it, and a statement lists each
  promotion after the items, its amount negative, in the ok tone.
- **Periods are written in the account's time zone**, by days when both
  ends are at midnight there ("Sep 1, 2026 – Nov 30, 2026", the last day
  included), to the minute when not. Amounts carry the currency's minor
  digits, and more when a line or a price does.

### How the session reaches the API, and CSRF

- **One origin.** hangar-edge serves the console's files and the API's paths
  (`/hangar.`, `/v1/`, `/auth/`) on `console.<cp-domain>`
  (`front-door.md`). The console calls the origin it was loaded from; there
  is no CORS, and no other origin can call the API with the cookie.
- **The cookie is the only credential, and script never holds it.** The
  session is `__Host-hangar_session`, `HttpOnly`, `Secure`, `SameSite=Lax`
  (`authentication.md`). The transport sends it with `credentials:
  "same-origin"`; the console never reads, stores or forwards a token, and
  keeps nothing about the session in storage (only the theme and the last
  project).
- **CSRF is the apiserver's Origin check.** It believes the cookie only on a
  request whose `Origin` is the public origin exactly and whose
  `Sec-Fetch-Site`, when sent, is `same-origin`. Every Connect call the
  console makes is a POST, which always carries `Origin`: connect-web's GET
  form for side-effect-free methods is turned off (`useHttpGet: false` in
  `web/src/lib/api.ts`), and must stay off, since a GET may come without
  `Origin` and is then refused. The WebSockets of exec and ssh
  (`streaming-transport.md`) carry `Origin` on their handshake and are held
  to the same check.
- **Signing in and out are the apiserver's pages.** Signing in is a top-level
  navigation to `/auth/login?return=<path>`; the apiserver keeps only a
  relative path for the return. Signing out is a same-origin
  `POST /auth/logout`, which answers 204, after which the console loads
  `/` again.
- **What the edge sends with the console's files.** `Referrer-Policy:
  same-origin`, which `authentication.md` requires so that a form's POST
  carries the real `Origin`, and this `Content-Security-Policy`:
  `default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'
  data:; font-src 'self'; connect-src 'self'; object-src 'none'; base-uri
  'none'; form-action 'self'; frame-ancestors 'none'`. The build has no
  inline script or style, so injected markup cannot run, and no other site
  may frame the console to dress up a click on it. `vite preview` sends the
  same headers, so the built console is tried under them.

### Serving and release

- `make release` builds the console from the lockfile (`pnpm install
  --frozen-lockfile`, `pnpm --dir web build`) and packs `web/dist` into
  `console.tar` with no time, owner or umask in it, so the same commit gives
  the same checksum; it is in the host tar's `SHA256SUMS` with everything
  else. The build is told the release's tag (`VITE_HANGAR_RELEASE`), and
  the overview's "From the CLI" card shows that release's install line
  with this deployment's API, `api.` for the console's `console.`
  (`web/src/lib/cli-install.ts`, `docs/runbook/release.md`). A build of no
  tag, or a console on another host, points at the releases instead.
- The host's `release` step installs `console.tar` with the other files,
  unpacks it into `/usr/local/share/hangar/console.d/<checksum>` with the
  previous release's own assets copied in beside its own, and makes
  `/usr/local/share/hangar/console`, hangar-edge's `--console-dir`, a
  symbolic link to it, replaced in one rename. The edge opens the directory
  at each request, so a release's console is served at once, with no
  restart. A page loaded just before the switch still gets its assets:
  they are named by their content, so two releases' never collide. The
  previous release's directory is kept; older ones are removed. Going back
  to the kept release copies the newer one's assets into it the same way.
  `index.html` is never cached and assets are cached for good
  (`internal/edge/front/console.go`).

### Data

- Lists are asked again every few seconds (TanStack Query's
  `refetchInterval`) rather than watched; the API's Watch streams can
  replace that without changing a page.
- A Container or VirtualMachine is shown with the Machine it runs as, found
  by the Machine's owner reference: its phase, node, addresses and boot
  time are there (`machine-model.md`).
- Where a machine runs is the container's or VM's `status.placement`
  (`machine-placement.md`), read through one adapter,
  `web/src/lib/placement.ts`. A machine without one shows one of the Runs
  on panel's other states (above); an empty field shows nothing; a chassis
  the console has no drawing of, or none, is drawn as a generic server.

## Consequences

- The console holds no secret, so an XSS-free build and the Origin check are
  what stand between another site and a person's session; the CSP and
  `frame-ancestors 'none'` are the second layer.
- A release needs Node and pnpm where it is built, as it needs Go.
- Local development runs the apiserver in dev auth (`make dev`) and
  `vite`/`vite preview` with a proxy that adds the dev user's header
  (`web/vite.config.ts`, `HANGAR_DEV_USER`). Dev auth has no sign-in pages,
  so the sign-in itself is tried on the testbed (`TestTheDirectPath`), not
  locally.

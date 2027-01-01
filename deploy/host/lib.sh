# Shared helpers for bootstrap.sh, verify.sh and the steps. Sourced, not run.
#
# Every change a step makes goes through `run` or `put_file`, so --dry-run is
# honoured everywhere and the change count reflects what a real run would do.

# A generator that fails inside $(...) must abort the run, not hand put_file a
# truncated file.
shopt -s inherit_errexit

DRY_RUN=${DRY_RUN:-0}
CHANGES=0
FAILURES=0
STATE_DIR=/var/lib/hangar-bootstrap
INITRAMFS_MARKER=$STATE_DIR/initramfs-pending
INITRAMFS_PENDING=0
ROLLBACK_UNIT=hangar-netplan-rollback
# The quota of Prometheus's dataset (the monitoring step's), here because the
# services step counts it in what root disks may not take from the pool.
# shellcheck disable=SC2034
MON_TSDB_QUOTA=20G
# The quota of Loki's dataset (the logs step's), here for the same reason.
# shellcheck disable=SC2034
LOGS_LOKI_QUOTA=20G
# The host's settings, which bootstrap.sh and verify.sh read unless --env
# names another file: its uplink, addresses, disks, quotas and Node name
# (deploy/host/host.env.example lists them). It is kept by the operator, not
# in this repository, and is root's, mode 0600.
# shellcheck disable=SC2034
HOST_ENV=/etc/hangar/host.env
# What stays on the host and out of the repo: the bootstrap admin's email
# (the Google account the person signs in with), the auth mode and the
# front door's settings. The operator writes it by hand.
# shellcheck disable=SC2034
LOCAL_ENV=/etc/hangar/local.env
# The retired Cloudflare tunnel's token, which an earlier release ran the
# tunnel with: while it is there the edge step leaves a tunnel the host
# still runs alone, and once the operator deletes it the step removes the
# tunnel (the cutover in docs/runbook/cloudflare.md).
# shellcheck disable=SC2034
CLOUDFLARED_ENV=/etc/hangar/cloudflared.env
CLOUDFLARED_UNIT=hangar-cloudflared

log() { printf '%s\n' "$*" >&2; }
die() { log "error: $*"; exit 1; }

# run DESCRIPTION CMD... executes CMD, or only reports it under --dry-run.
run() {
	local desc=$1
	shift
	CHANGES=$((CHANGES + 1))
	if [ "$DRY_RUN" = 1 ]; then
		log "would: $desc"
		return 0
	fi
	log "apply: $desc"
	"$@"
}

# put_file PATH MODE CONTENT writes CONTENT plus a final newline to PATH when the
# content or mode differs, showing the diff either way. Callers capture CONTENT
# with $(...) first, so a failing generator stops the run before anything is
# written. The write is atomic so a crash never leaves a half-written file.
put_file() {
	local path=$1 mode=$2 content=$3 tmp
	tmp=$(mktemp)
	printf '%s\n' "$content" >"$tmp"
	if [ -f "$path" ] && cmp -s "$tmp" "$path" &&
		[ "$(stat -c %a "$path")" = "$mode" ]; then
		rm -f "$tmp"
		return 0
	fi
	if [ -f "$path" ]; then
		diff -u "$path" "$tmp" >&2 || true
	else
		log "--- new file $path"
		cat "$tmp" >&2
	fi
	CHANGES=$((CHANGES + 1))
	if [ "$DRY_RUN" = 1 ]; then
		log "would: write $path"
		rm -f "$tmp"
		return 0
	fi
	log "apply: write $path"
	install -D -m "$mode" "$tmp" "$path.hangar-new"
	mv -f "$path.hangar-new" "$path"
	rm -f "$tmp"
}

# generated_is PATH CMD [ARG...] holds when PATH holds what put_file writes for
# CMD's output: that output with its trailing newlines dropped, as $(...) drops
# them, and one newline. Every "as generated" check compares this way, so
# verify and the step that wrote the file agree on a generator whose output
# ends in a blank line, or in no newline. A failing CMD fails the check.
generated_is() {
	local path=$1 content
	shift
	content=$("$@") || return 1
	[ -f "$path" ] && printf '%s\n' "$content" | cmp -s - "$path"
}

pkg_installed() {
	dpkg-query -W -f='${Status}' "$1" 2>/dev/null | grep -q 'install ok installed'
}

# need_initramfs records that the initramfs is stale. The marker lives on disk
# so a run that dies before flush_initramfs still rebuilds it next time.
need_initramfs() {
	INITRAMFS_PENDING=1
	run "mark the initramfs for rebuild" sh -c "mkdir -p $STATE_DIR && touch $INITRAMFS_MARKER"
}

flush_initramfs() {
	[ -e "$INITRAMFS_MARKER" ] || [ "$INITRAMFS_PENDING" = 1 ] || return 0
	run "rebuild the initramfs" sh -c "update-initramfs -u && rm -f $INITRAMFS_MARKER"
}

# rollback_pending succeeds while a netplan change is still on probation.
rollback_pending() { systemctl is-active --quiet "$ROLLBACK_UNIT.timer"; }

# skip NAME WHY prints a SKIP line for verify.sh: a check that does not apply
# to this host.
skip() { printf 'SKIP %s (%s)\n' "$1" "$2"; }

# refuse WHAT stops a real run; a dry run only warns and goes on.
refuse() {
	[ "$DRY_RUN" = 1 ] || die "$1"
	log "warning: $1; a real run refuses"
}

# local_env KEY prints KEY's value in the local env file, empty when unset.
local_env() {
	[ -f "$LOCAL_ENV" ] || return 0
	sed -n "s/^$1=//p" "$LOCAL_ENV" | tail -n 1 | tr -d "\"'"
}

# auth_mode prints how the public API authenticates, as the local env file
# asks: HANGAR_AUTH_MODE, empty when unset. Nothing defaults it: dev auth
# trusts a header, so it is never what a host gets for a missing line.
auth_mode() {
	local_env HANGAR_AUTH_MODE
}

# auth_problem prints what is wrong with the local env file's auth settings,
# nothing when they make a whole mode.
auth_problem() {
	local mode
	mode=$(auth_mode)
	case $mode in
	'') printf '%s\n' "$LOCAL_ENV sets no HANGAR_AUTH_MODE: add HANGAR_AUTH_MODE=oidc (sign-in through Google) or HANGAR_AUTH_MODE=dev (a header names the caller, loopback only; docs/runbook/host-bootstrap.md)" ;;
	dev) ;;
	oidc)
		[[ $(local_env HANGAR_OIDC_CLIENT_ID) =~ ^[A-Za-z0-9._-]+$ ]] ||
			printf '%s\n' "oidc auth needs HANGAR_OIDC_CLIENT_ID=<the OAuth client's ID, such as 123-abc.apps.googleusercontent.com> in $LOCAL_ENV"
		[[ $(local_env HANGAR_PUBLIC_URL) =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] ||
			printf '%s\n' "oidc auth needs HANGAR_PUBLIC_URL=https://<the console's host> in $LOCAL_ENV"
		[ -z "$(local_env HANGAR_OIDC_ISSUER)" ] || [[ $(local_env HANGAR_OIDC_ISSUER) =~ ^https://[A-Za-z0-9./-]+$ ]] ||
			printf '%s\n' "HANGAR_OIDC_ISSUER in $LOCAL_ENV is not an https URL"
		;;
	*) printf '%s\n' "HANGAR_AUTH_MODE in $LOCAL_ENV must be dev or oidc, not $mode" ;;
	esac
}

# apiserver_auth_mode prints the auth mode the running apiserver was started
# with, nothing when it is not running or does not set it exactly once as
# --auth-mode VALUE (the same reading as the retired tunnel's guard).
apiserver_auth_mode() {
	local pid
	pid=$(systemctl show -p MainPID --value hangar-apiserver.service)
	[ "$pid" != 0 ] || return 0
	tr '\0' '\n' <"/proc/$pid/cmdline" | awk '
		/^--?auth-mode(=.*)?$/ { n++; if ($0 == "--auth-mode") at = NR + 1; else odd = 1 }
		NR == at { mode = $0 }
		END { if (n == 1 && !odd) print mode }'
}

# cloudflared_up holds while the tunnel is in any state but stopped: running,
# starting, or waiting to retry (Restart=always never gives up, so a unit
# started by hand without its env file comes up once the file appears), or
# while it would start at boot.
cloudflared_up() {
	case $(systemctl show -p ActiveState --value "$CLOUDFLARED_UNIT.service" 2>/dev/null) in
	'' | inactive | failed) ;;
	*) return 0 ;;
	esac
	systemctl is-enabled --quiet "$CLOUDFLARED_UNIT.service" 2>/dev/null
}

# cloudflared_down WHY stops and disables the tunnel, if it is up.
cloudflared_down() {
	cloudflared_up || return 0
	run "stop and disable $CLOUDFLARED_UNIT: $1" systemctl disable --now "$CLOUDFLARED_UNIT.service"
}

# check NAME CMD... prints one PASS/FAIL line for verify.sh and records failures.
check() {
	local name=$1
	shift
	if "$@" >/dev/null 2>&1; then
		printf 'PASS %s\n' "$name"
	else
		printf 'FAIL %s\n' "$name"
		FAILURES=$((FAILURES + 1))
	fi
}

require_vars() {
	local v
	for v in "$@"; do
		[ -n "${!v:-}" ] || die "$v is not set in the host env file"
	done
}

# host_env_private FILE holds when FILE is root's and mode 0600.
host_env_private() { [ "$(stat -c '%a %U' "$1")" = "600 root" ]; }

# load_env FILE sources the repo-wide versions and the per-host values.
load_env() {
	local env_file=$1 here
	here=$(dirname "${BASH_SOURCE[0]}")
	[ -f "$env_file" ] || die "host env file $env_file not found"
	# Sourced as root, so whoever may write it runs code as root: refuse it
	# unless it is root's and no one else can write it. Readable by others is
	# for verify.sh to report; a test's --env file may be.
	local owner mode
	read -r owner mode < <(stat -L -c '%u 0%a' "$env_file")
	[ "$owner" = 0 ] && [ $((mode & 022)) = 0 ] ||
		die "host env file $env_file must be root's and writable by no one else (it is uid $owner, mode ${mode#0})"
	# shellcheck source=deploy/host/versions.env
	. "$here/versions.env"
	# shellcheck disable=SC1090
	. "$env_file"
	require_vars HANGAR_UPLINK HANGAR_UPLINK_MAC HANGAR_ZPOOL HANGAR_ARC_MAX_BYTES \
		HANGAR_NODE_NAME HANGAR_PUBLIC_IPV4 HANGAR_IMAGES_QUOTA HANGAR_VMS_QUOTA \
		HANGAR_RESERVED_MEMORY HANGAR_DEFAULT_MAX_OWNED_TENANTS
	local v
	for v in HANGAR_IMAGES_QUOTA HANGAR_VMS_QUOTA; do
		[[ ${!v} =~ ^[1-9][0-9]*G$ ]] || die "$v must be a whole number of GiB, such as 100G, not ${!v}"
	done
	[[ $HANGAR_DEFAULT_MAX_OWNED_TENANTS =~ ^[1-9][0-9]*$ ]] ||
		die "HANGAR_DEFAULT_MAX_OWNED_TENANTS must be a whole number of at least 1, not $HANGAR_DEFAULT_MAX_OWNED_TENANTS"
	# Optional: the CPUs no VM runs on, kept for the host's services; the
	# VMs may use every CPU without it.
	if [ -n "${HANGAR_RESERVED_CPU:-}" ]; then
		[[ $HANGAR_RESERVED_CPU =~ ^(0|[1-9][0-9]*)$ ]] ||
			die "HANGAR_RESERVED_CPU must be a whole number of CPUs, such as 2, not $HANGAR_RESERVED_CPU"
	fi
	# Optional: the PCI devices VMs may be given (the pci step). They end up
	# in the agent's ExecStart and in paths under /sys.
	if [ -n "${HANGAR_PCI_DEVICES:-}" ]; then
		local pci='[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?=[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]'
		[[ $HANGAR_PCI_DEVICES =~ ^$pci(\ $pci)*$ ]] ||
			die "HANGAR_PCI_DEVICES must be NAME=ADDRESS, separated by single spaces, such as gpu0=0000:01:00.0, not $HANGAR_PCI_DEVICES"
		local f
		for f in 1 2; do
			[ -z "$(tr ' ' '\n' <<<"$HANGAR_PCI_DEVICES" | cut -d= -f"$f" | sort | uniq -d)" ] ||
				die "HANGAR_PCI_DEVICES must give each name and each address once, not $HANGAR_PCI_DEVICES"
		done
	fi
	# Optional; the upgrades step takes UTC without it. It ends up in a
	# timer's OnCalendar=, so it must be a zone this host knows.
	if [ -n "${HANGAR_UPGRADES_TZ:-}" ]; then
		[[ $HANGAR_UPGRADES_TZ =~ ^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$ ]] && [ -f "/usr/share/zoneinfo/$HANGAR_UPGRADES_TZ" ] ||
			die "HANGAR_UPGRADES_TZ must be a time zone in /usr/share/zoneinfo, such as Europe/Paris or UTC, not $HANGAR_UPGRADES_TZ"
	fi
	# Optional, the monitoring step's: the Telegram chat alerts go to, a
	# number (a group's is negative); without it alerts reach no one. The
	# time zone of the daily window warnings are sent in, which an
	# Alertmanager location takes; HANGAR_UPGRADES_TZ's, else UTC, without
	# it. The Telegram API's address, which only a testbed sets, to a
	# stand-in on loopback.
	if [ -n "${HANGAR_ALERTS_TELEGRAM_CHAT_ID:-}" ]; then
		[[ $HANGAR_ALERTS_TELEGRAM_CHAT_ID =~ ^-?[1-9][0-9]*$ ]] ||
			die "HANGAR_ALERTS_TELEGRAM_CHAT_ID must be a Telegram chat id, a whole number such as -1001234567890, not $HANGAR_ALERTS_TELEGRAM_CHAT_ID"
	fi
	if [ -n "${HANGAR_ALERTS_TZ:-}" ]; then
		[[ $HANGAR_ALERTS_TZ =~ ^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$ ]] && [ -f "/usr/share/zoneinfo/$HANGAR_ALERTS_TZ" ] ||
			die "HANGAR_ALERTS_TZ must be a time zone in /usr/share/zoneinfo, such as Europe/Paris or UTC, not $HANGAR_ALERTS_TZ"
	fi
	if [ -n "${HANGAR_ALERTS_TELEGRAM_API_URL:-}" ]; then
		[[ $HANGAR_ALERTS_TELEGRAM_API_URL =~ ^(https://[A-Za-z0-9.-]+|http://127\.0\.0\.1)(:[0-9]+)?$ ]] ||
			die "HANGAR_ALERTS_TELEGRAM_API_URL must be https://HOST[:PORT], or http://127.0.0.1:PORT for a stand-in, not $HANGAR_ALERTS_TELEGRAM_API_URL"
	fi
	# Optional; the sshd step lets in ubuntu alone without it. It ends up in
	# sshd's AllowUsers, where a pattern would let in more than it names, and
	# root, whom the same drop-in keeps out, would let in no one.
	if [ -n "${HANGAR_SSH_USERS:-}" ]; then
		[[ $HANGAR_SSH_USERS =~ ^[a-z_][a-z0-9_-]*( [a-z_][a-z0-9_-]*)*$ ]] ||
			die "HANGAR_SSH_USERS must be user names separated by single spaces, such as ubuntu, not $HANGAR_SSH_USERS"
		[[ " $HANGAR_SSH_USERS " != *" root "* ]] ||
			die "HANGAR_SSH_USERS must not list root: sshd keeps root out"
	fi
	# Optional: a second IPv4 address routed to the host, which the guests'
	# traffic leaves as instead of HANGAR_PUBLIC_IPV4 (the network step puts
	# it on the uplink, the firewall keeps the host off it).
	if [ -n "${HANGAR_SHARED_IPV4:-}" ]; then
		python3 -c 'import ipaddress, sys; sys.exit(0 if str(ipaddress.IPv4Address(sys.argv[1])) == sys.argv[1] else 1)' "$HANGAR_SHARED_IPV4" 2>/dev/null ||
			die "HANGAR_SHARED_IPV4 must be an IPv4 address, such as 203.0.113.20, not $HANGAR_SHARED_IPV4"
		[ "$HANGAR_SHARED_IPV4" != "$HANGAR_PUBLIC_IPV4" ] ||
			die "HANGAR_SHARED_IPV4 must be another address than HANGAR_PUBLIC_IPV4"
	fi
	# Optional, both or neither: the host's IPv6 address in its routed /64
	# and the gateway. Without them the host and its machines have no public
	# IPv6, and the network step leaves the OS's netplan config alone (the
	# sysctl step still turns router advertisements off on the uplink).
	both_or_neither HANGAR_IPV6_ADDR HANGAR_IPV6_GATEWAY "the host has no routed IPv6"
	# The shared IPv4 goes on the uplink in the netplan config the network
	# step writes, which it writes only for the routed IPv6.
	[ -z "${HANGAR_SHARED_IPV4:-}" ] || ipv6_on ||
		die "HANGAR_SHARED_IPV4 needs HANGAR_IPV6_ADDR and HANGAR_IPV6_GATEWAY: a shared IPv4 needs the routed IPv6 for now"
	# Optional, both or neither: the two swap partitions the swap-raid step
	# mirrors, and the array's name. Without them, on one disk, the step
	# keeps the OS's swap.
	both_or_neither HANGAR_SWAP_PARTS HANGAR_SWAP_MD_NAME "the host has one disk"
	# Overrides the sshd step's lockout guard for one run; kept in the file
	# it would override it on every run.
	! grep -Eq '^[[:space:]]*(export[[:space:]]+)?HANGAR_SSH_DROP_USERS=' "$env_file" ||
		die "HANGAR_SSH_DROP_USERS belongs in one run's environment, not in $env_file"
	# ip prints addresses in canonical form; compare against the same form.
	if ipv6_on; then
		HANGAR_IPV6_ADDR=$(ipv6_canon "$HANGAR_IPV6_ADDR")
	fi
	HANGAR_UPLINK_MAC=${HANGAR_UPLINK_MAC,,}
}

# both_or_neither A B WHEN dies unless the host env file sets both A and B or
# neither; WHEN says what leaving both out means.
both_or_neither() {
	[ -n "${!1:-}" ] && [ -n "${!2:-}" ] && return 0
	[ -z "${!1:-}" ] && [ -z "${!2:-}" ] && return 0
	die "$1 and $2 are set together or not at all (neither when $3), but the host env file sets only one"
}

# ipv6_on holds when the host has a routed IPv6 /64: the host env file sets
# HANGAR_IPV6_ADDR, and with it HANGAR_IPV6_GATEWAY.
ipv6_on() { [ -n "${HANGAR_IPV6_ADDR:-}" ]; }

# swap_raid_on holds when the host env file names swap partitions to mirror.
swap_raid_on() { [ -n "${HANGAR_SWAP_PARTS:-}" ]; }

# ipv6_canon ADDR/LEN prints ADDR/LEN in canonical (RFC 5952) form.
ipv6_canon() {
	python3 -c 'import ipaddress, sys; print(ipaddress.IPv6Interface(sys.argv[1]).with_prefixlen)' "$1"
}

# ipv6_prefix ADDR/LEN prints the /64 ADDR is in, such as 2001:db8:0:1::/64:
# the host's prefix, from which the agent gives each machine interface an
# address.
ipv6_prefix() {
	python3 -c 'import ipaddress, sys; print(ipaddress.IPv6Interface(sys.argv[1].split("/")[0] + "/64").network)' "$1"
}

# ipv6_is_subnet_router ADDR/LEN succeeds when ADDR is the all-zero host
# address of its prefix (the Subnet-Router anycast address).
ipv6_is_subnet_router() {
	python3 - "$1" <<'EOF'
import ipaddress, sys
iface = ipaddress.IPv6Interface(sys.argv[1])
sys.exit(0 if iface.ip == iface.network.network_address else 1)
EOF
}

# uplink_global_ipv6 prints the uplink's global IPv6 addresses as ADDR/LEN.
uplink_global_ipv6() {
	ip -6 -o addr show dev "$HANGAR_UPLINK" scope global | awk '{print $4}'
}

# gib_of SIZE prints the GiB in a size of the form NG.
gib_of() { printf '%s\n' "${1%G}"; }

# bytes_of SIZE prints the bytes in a size of the form NG.
bytes_of() { printf '%s\n' $(($(gib_of "$1") << 30)); }

uplink_holds_subnet_router() {
	local a
	for a in $(uplink_global_ipv6); do
		ipv6_is_subnet_router "$a" && return 0
	done
	return 1
}

# The PCI devices virtual machines may be given (HANGAR_PCI_DEVICES): from
# boot they are vfio-pci's, never the host's own drivers'
# (docs/decisions/pci-passthrough.md). The step writes what the next boot
# does and never moves a device now: a graphics card taken from a driver at
# work may not come back without a power cycle.

PCI_SYSFS=${PCI_SYSFS:-/sys}
PCI_MODPROBE=/etc/modprobe.d/hangar-vfio.conf
PCI_DRACUT=/etc/dracut.conf.d/hangar-vfio.conf
PCI_INITRAMFS_TOOLS=/usr/share/initramfs-tools/modules.d/hangar-vfio

pci_on() { [ -n "${HANGAR_PCI_DEVICES:-}" ]; }

# pci_named prints the address of each device HANGAR_PCI_DEVICES names.
pci_named() {
	local d
	for d in ${HANGAR_PCI_DEVICES:-}; do printf '%s\n' "${d#*=}"; done
}

# pci_functions prints every function that goes to a VM: each device's
# IOMMU group, but the bridges in it, which stay the host's.
pci_functions() {
	local a m
	for a in $(pci_named); do
		for m in "$PCI_SYSFS/bus/pci/devices/$a/iommu_group/devices"/*; do
			m=${m##*/}
			case $(cat "$PCI_SYSFS/bus/pci/devices/$m/class" 2>/dev/null) in
			'' | 0x0604*) ;;
			*) printf '%s\n' "$m" ;;
			esac
		done
	done | sort -u
}

# pci_id ADDRESS prints its vendor and device as vfio-pci's ids takes them.
pci_id() {
	local v d
	v=$(cat "$PCI_SYSFS/bus/pci/devices/$1/vendor") && d=$(cat "$PCI_SYSFS/bus/pci/devices/$1/device") &&
		printf '%s:%s\n' "${v#0x}" "${d#0x}"
}

# pci_disk_free DEV holds when nothing has DEV, or a partition of it, for
# itself: a mounted filesystem, swap, an array or a pool. A disk it cannot
# ask about is not free, but a drive with no disk in it is.
pci_disk_free() {
	perl -MErrno -MFcntl -e 'exit(sysopen(my $f, $ARGV[0], O_RDONLY | O_EXCL) || $!{ENOMEDIUM} ? 0 : 1)' "$1"
}

# pci_in_use FUNCTION prints what the host uses behind it, or behind a
# virtual function (SR-IOV) of it, which goes when it does: each network
# interface that is up, and each disk something has.
pci_in_use() {
	local f
	for f in "$PCI_SYSFS/bus/pci/devices/$1" "$PCI_SYSFS/bus/pci/devices/$1"/virtfn*; do
		[ ! -d "$f" ] || pci_in_use_at "$(readlink -f "$f")"
	done
}

# pci_in_use_at DIR is pci_in_use of the one function whose sysfs directory
# is DIR.
pci_in_use_at() {
	local dev=$1 n up on
	for n in "$PCI_SYSFS"/class/net/*; do
		case $(readlink -f "$n") in "$dev"/*) ;; *) continue ;; esac
		[ $(($(cat "$n/flags") & 1)) = 0 ] || printf '%s\n' "${n##*/}"
	done
	for n in "$PCI_SYSFS"/class/block/*; do
		[ -e "$n" ] && [ ! -e "$n/partition" ] || continue
		on=0
		# An NVMe disk of more than one path is beside its controllers, not
		# under one.
		for up in "$n" "$(readlink -f "$n")"/../nvme*; do
			case $(readlink -f "$up") in "$dev"/*) on=1 ;; esac
		done
		[ "$on" = 0 ] || pci_disk_free "/dev/${n##*/}" || printf '%s\n' "${n##*/}"
	done
}

# pci_problem prints what keeps the devices from being given to VMs, nothing
# when they can be: taking one the host itself needs could stop its boot.
pci_problem() {
	local a m all dev
	for a in $(pci_named); do
		dev=$PCI_SYSFS/bus/pci/devices/$a
		if [ ! -d "$dev" ]; then
			printf '%s\n' "HANGAR_PCI_DEVICES names $a, and the host has no such PCI device"
		elif [ ! -d "$dev/iommu_group" ]; then
			printf '%s\n' "$a has no IOMMU group: turn the IOMMU on in the host's firmware (AMD-Vi, or VT-d)"
		elif [[ $(cat "$dev/class") = 0x0604* ]]; then
			printf '%s\n' "$a is a PCI bridge, which stays the host's: name a device behind it"
		fi
	done
	all=$(pci_functions)
	for m in $all; do
		pci_named | grep -qF "${m%.*}." ||
			printf '%s\n' "$m shares an IOMMU group with a device of HANGAR_PCI_DEVICES and would go with it: move the card to another slot"
		for dev in $(pci_in_use "$m"); do
			printf '%s\n' "$m is the host's own: it uses $dev there"
		done
	done
	local ids other
	ids=$(for m in $all; do pci_id "$m"; done)
	for other in "$PCI_SYSFS"/bus/pci/devices/*; do
		other=${other##*/}
		if ! grep -qxF "$other" <<<"$all" && grep -qxF "$(pci_id "$other")" <<<"$ids"; then
			printf '%s\n' "$other is the same model as a device of HANGAR_PCI_DEVICES, and vfio-pci takes both: name it there too, or take it out"
		fi
	done
}

# pci_drivers prints the host's drivers that would take one of the devices.
pci_drivers() {
	local m
	for m in $(pci_functions); do
		modprobe --resolve-alias "$(cat "$PCI_SYSFS/bus/pci/devices/$m/modalias")" 2>/dev/null || true
	done | { grep -vx 'vfio.pci' || true; } | sort -u
}

pci_modprobe_conf() {
	local m ids='' d
	for m in $(pci_functions); do ids+=${ids:+,}$(pci_id "$m"); done
	printf '%s\n' '# Written by deploy/host/steps/55-pci.sh.' \
		'# disable_idle_d3 keeps a device no VM has awake: waking some up fails.' \
		"options vfio-pci ids=$ids disable_idle_d3=1"
	for d in $(pci_drivers); do printf 'softdep %s pre: vfio-pci\n' "$d"; done
}

# pci_dracut_conf and pci_initramfs_tools_conf load vfio-pci in the
# initramfs, whose own copy of the host's drivers would else come first.
pci_dracut_conf() {
	printf '%s\n' '# Written by deploy/host/steps/55-pci.sh.' 'force_drivers+=" vfio-pci "'
}
pci_initramfs_tools_conf() {
	printf '%s\n' '# Written by deploy/host/steps/55-pci.sh.' 'vfio-pci'
}

# pci_initramfs_file and pci_initramfs_conf are the one of the two this
# host's initramfs is made with.
pci_initramfs_file() {
	if pkg_installed dracut; then printf '%s\n' "$PCI_DRACUT"; else printf '%s\n' "$PCI_INITRAMFS_TOOLS"; fi
}
pci_initramfs_conf() {
	if pkg_installed dracut; then pci_dracut_conf; else pci_initramfs_tools_conf; fi
}

pci_persisted() {
	generated_is "$PCI_MODPROBE" pci_modprobe_conf && generated_is "$(pci_initramfs_file)" pci_initramfs_conf
}

# pci_taken holds when vfio-pci has every function now.
pci_taken() {
	local m all
	all=$(pci_functions)
	[ -n "$all" ] || return 1
	for m in $all; do
		[ "$(basename "$(readlink "$PCI_SYSFS/bus/pci/devices/$m/driver")")" = vfio-pci ] || return 1
	done
}

pci_apply() {
	local f problem
	if ! pci_on; then
		for f in "$PCI_MODPROBE" "$PCI_DRACUT" "$PCI_INITRAMFS_TOOLS"; do
			[ ! -e "$f" ] || { need_initramfs; run "remove $f: no PCI device is given to VMs" rm -f "$f"; }
		done
		return 0
	fi
	problem=$(pci_problem)
	if [ -n "$problem" ]; then
		refuse "$(printf '%s' "$problem" | tr '\n' ';' | sed 's/;/; /g')"
		return 0
	fi
	if ! pci_persisted; then
		need_initramfs
		put_file "$PCI_MODPROBE" 644 "$(pci_modprobe_conf)"
		put_file "$(pci_initramfs_file)" 644 "$(pci_initramfs_conf)"
	fi
	pci_taken || log "note: the PCI devices of HANGAR_PCI_DEVICES go to VMs once the host has restarted"
}

pci_verify() {
	if ! pci_on; then
		skip "PCI devices for VMs" "HANGAR_PCI_DEVICES is unset"
		return 0
	fi
	local problem
	problem=$(pci_problem)
	check "PCI devices $HANGAR_PCI_DEVICES can be given to VMs${problem:+: $problem}" test -z "$problem"
	check "PCI devices are vfio-pci's from boot" pci_persisted
	check "PCI devices are vfio-pci's now" pci_taken
}

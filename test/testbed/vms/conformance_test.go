//go:build testbed

package vms

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/YukinaMochizuki/hangar/internal/guest/bootdisk"
	"github.com/YukinaMochizuki/hangar/internal/guest/console"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/chvm"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/drivertest"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/diskimgtest"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/vmtest"
)

// TestConformance holds every real driver to the drivers' contract
// together, the hypervisor's parts with real VMs under systemd.
func TestConformance(t *testing.T) {
	drivertest.Run(t, func(t *testing.T) drivertest.Host { return conformanceHost(t, newHost(t)) })
}

// conformanceHost is the suite's view of h.
func conformanceHost(t *testing.T, h *host) drivertest.Host {
	srv := diskimgtest.New(t)
	return drivertest.Host{
		Images: h.images, Storage: h.storage, Network: h.net, Hypervisor: h.hv, Guest: h.hv.Guest(),
		DiskImages: srv.Driver(t, filepath.Join(filepath.Dir(h.cache), "disk-images")),
		PublishDiskImage: func(t *testing.T, name string, size int64) (string, string) {
			return srv.QCOW2(t, name, size, "disk image "+name)
		},
		Publish: h.publish,
		Withdraw: func(_ *testing.T, ref string) {
			h.reg.Withdraw(strings.SplitN(strings.TrimPrefix(ref, h.reg.Host+"/"), ":", 2)[0])
		},
		Reopen: func(t *testing.T) (driver.Images, driver.Storage) { return h.reopen(t) },
		Hold: func(t *testing.T, d driver.Disk) func() {
			f, err := os.OpenFile(d.Path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = f.Close() }
		},
		HoldShareVolume: func(t *testing.T, v driver.ShareVolume) func() {
			f, err := os.OpenFile(v.Path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = f.Close() }
		},
		HoldVolume: func(t *testing.T, v driver.Volume) func() {
			f, err := os.OpenFile(v.Path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = f.Close() }
		},
		Converter: converterOf(h.hv),
		WriteVolume: func(t *testing.T, path string, at int64, data []byte) {
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			if _, err := f.WriteAt(data, at); err != nil {
				t.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
		},
		ReadVolume: func(t *testing.T, path string, at int64, n int) []byte {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			buf := make([]byte, n)
			if _, err := f.ReadAt(buf, at); err != nil {
				t.Fatal(err)
			}
			return buf
		},
		Exit:    exit,
		Run:     driver.RunSpec{Command: []string{"/bin/sh", "-c", guestScript}},
		Exec:    &execPrograms,
		Secrets: &secretPrograms,
		BootDiskBytes: func(t *testing.T, uid string) []byte {
			b, err := os.ReadFile(h.hv.BootDiskPath(uid))
			if err != nil {
				t.Fatal(err)
			}
			return b
		},
		ReopenHypervisor: func(t *testing.T) driver.Hypervisor { return newHypervisor(t, testGrace) },
		Firmware:         true,
		Devices:          hostDevices(t),
		HasTPMState: func(_ *testing.T, uid string) bool {
			_, err := os.Stat(filepath.Join(vmDir, uid, "tpm"))
			return err == nil
		},
		DropLog: func(t *testing.T, uid string) {
			for _, f := range []string{chvm.ConsoleLog, chvm.ConsoleLog + ".1", chvm.SerialLog, chvm.SerialLog + ".1"} {
				if err := os.Remove(filepath.Join(vmDir, uid, f)); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
		},
		CPULimit:      func(t *testing.T, uid string) int64 { return unitCPULimit(t, uid) },
		Tailnet:       testbedTailnet(),
		TailscaleDisk: testbedTailscaleDisk(),
		BootDisk: func(t *testing.T, uid string) (driver.ShareExport, os.FileMode, int) {
			return bootDiskOf(t, h.hv.BootDiskPath(uid))
		},
		AskedToStop: func(t *testing.T, uid string) bool {
			for _, r := range consoleOf(t, uid) {
				// A file share's server says so of itself.
				if r.Stream == console.Init && (strings.Contains(string(r.Payload), "hangar-init: stopping the container") ||
					strings.Contains(string(r.Payload), "hangar-init: stopping the share's server")) {
					return true
				}
			}
			return false
		},
	}
}

// bootDiskOf reads the export a server's boot disk at path holds, and the
// file's mode and group.
func bootDiskOf(t *testing.T, path string) (driver.ShareExport, os.FileMode, int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := bootdisk.Read(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	e := cfg.GetFileShareServer().GetExport()
	out := driver.ShareExport{Squash: driver.Squash(e.GetSquash()), AnonUID: e.GetAnonUid(), AnonGID: e.GetAnonGid()}
	for _, c := range e.GetClients() {
		out.Clients = append(out.Clients, driver.ShareClient{Address: netip.MustParseAddr(c.GetAddress()), ReadOnly: c.GetReadOnly()})
	}
	return out, os.FileMode(st.Mode & 0o7777), int(st.Gid)
}

func testNet() driver.NetworkSpec {
	return driver.NetworkSpec{UID: "tbvms", CIDR: mustPrefix("10.0.0.0/24"), Transit: mustPrefix("100.64.0.0/31")}
}

func mustPrefix(s string) netip.Prefix { return netip.MustParsePrefix(s) }
func mustAddr(s string) netip.Addr     { return netip.MustParseAddr(s) }

// consoleOf reads every record of the machine's console log, the rotated
// file first, failing on what is not a whole record.
func consoleOf(t *testing.T, uid string) []console.Record {
	t.Helper()
	var out []console.Record
	for _, f := range []string{chvm.ConsoleLog + ".1", chvm.ConsoleLog} {
		fh, err := os.Open(filepath.Join(vmDir, uid, f))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		r := console.NewReader(bufio.NewReader(fh))
		for {
			rec, err := r.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Errorf("%s: %v after %d records", f, err, len(out))
				break
			}
			out = append(out, rec)
		}
		_ = fh.Close()
	}
	return out
}

// stdoutOf is what the machine's processes wrote to stdout, over its runs.
func stdoutOf(t *testing.T, uid string) string {
	t.Helper()
	var b strings.Builder
	for _, r := range consoleOf(t, uid) {
		if r.Stream == console.Stdout {
			b.Write(r.Payload)
		}
	}
	return b.String()
}

// lastExit is the last exit the machine's guest recorded on its console.
func lastExit(t *testing.T, uid string) (console.ExitStatus, bool) {
	t.Helper()
	var st console.ExitStatus
	found := false
	for _, r := range consoleOf(t, uid) {
		if r.Stream == console.Exit {
			if s, err := console.ExitOf(r); err == nil {
				st, found = s, true
			}
		}
	}
	return st, found
}

// execPrograms are the exec part's programs in the guests' busybox.
var execPrograms = drivertest.ExecPrograms{
	Output: func(stdout, stderr string, code int) []string {
		return []string{"/bin/sh", "-c", `printf %s "$1"; printf %s "$2" >&2; exit "$3"`, "sh", stdout, stderr, strconv.Itoa(code)}
	},
	Cat:  []string{"/bin/cat"},
	Size: []string{"/bin/sh", "-c", "stty size; read -r line; stty size"},
	Show: []string{"/bin/sh", "-c", `echo "$HANGAR_EXEC"; pwd; id -u`},
	Wait: func(marker string) []string {
		return []string{"/bin/sh", "-c", `sleep 1000 & echo $! > "/tmp/hangar-wait-$1"; wait`, "sh", marker}
	},
	Running: func(marker string) []string {
		return []string{"/bin/sh", "-c", `kill -0 "$(cat "/tmp/hangar-wait-$1")" 2>/dev/null && echo 1 || echo 0`, "sh", marker}
	},
}

// secretPrograms are the secrets part's programs in the guests' busybox.
// The main process, guestScript, writes its pid as it starts.
var secretPrograms = drivertest.SecretPrograms{
	Read:  func(path string) []string { return []string{"/bin/cat", path} },
	Stat:  func(path string) []string { return []string{"/bin/stat", "-L", "-c", "%a %u %g", path} },
	Write: func(path string) []string { return []string{"/bin/sh", "-c", `echo x > "$1"`, "sh", path} },
	MainEnv: func(name string) []string {
		return []string{"/bin/sh", "-c", `p=$(cat /dev/shm/main.pid) || exit 1; tr '\0' '\n' < "/proc/$p/environ" | sed -n "s/^$1=//p"`, "sh", name}
	},
	Env: func(name string) []string { return []string{"/bin/sh", "-c", `printenv "$1"`, "sh", name} },
}

// converterOf is the hypervisor's Converter, when the converter initramfs
// is built (make guest-converter); the suite's converter part is skipped
// without it.
func converterOf(hv *chvm.Hypervisor) driver.Converter {
	if _, err := os.Stat(vmtest.Artifacts().ConverterInitramfs); err != nil {
		return nil
	}
	return hv.Converter()
}

// testbedTailscaleDisk says the tailscale disk is built, which the
// hypervisor then gives every container.
func testbedTailscaleDisk() bool {
	_, err := os.Stat(vmtest.Artifacts().TailscaleDisk)
	return err == nil
}

// testbedTailnet is the tailnet HANGAR_TESTBED_TAILSCALE_KEY joins; nil,
// skipping the part that joins one, without it.
func testbedTailnet() *drivertest.Tailnet {
	in := vmtest.Artifacts()
	if in.TailscaleKey == "" {
		return nil
	}
	return &drivertest.Tailnet{Key: in.TailscaleKey, Rejected: "tskey-auth-kTESTBED1CNTRL-notarealkey"}
}

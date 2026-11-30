package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestTheServicesStepFindsMetricsListen: deploy/host's services step passes
// the apiserver --metrics-listen only when the apiserver's answer to -h
// names it (services_metrics_probe); this runs that shell code, with bash,
// against this very hangar-apiserver, built here.
func TestTheServicesStepFindsMetricsListen(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "hangar-apiserver"), ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	host, err := filepath.Abs("../../deploy/host")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", `set -euo pipefail
. "$1/lib.sh"
. "$1/steps/80-services.sh"
SERVICES_INSTALLED_BIN=$2
services_metrics_probe hangar-apiserver
services_metrics_flag hangar-apiserver "$SERVICES_APISERVER_METRICS"
`, "bash", host, dir)
	cmd.Env = append(os.Environ(), "HANGAR_RELEASE_DIR=")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "has\n --metrics-listen 127.0.0.1:9101" {
		t.Errorf("the services step on this hangar-apiserver: %v, %q; want has, and the flag", err, out)
	}
}

// TestTheServicesStepPassesHostMemoryPool: deploy/host's services step
// writes --host-memory-pool into the apiserver's unit exactly when
// HANGAR_HOST_MEMORY_POOL is 1, the local env file's taken over the host
// env file's; it refuses another value, and 1 with a hangar-apiserver from
// before the flag. This very hangar-apiserver, built here, has it.
func TestTheServicesStepPassesHostMemoryPool(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	now, old := t.TempDir(), t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(now, "hangar-apiserver"), ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	// What a hangar-apiserver from before the flag answers -h with.
	if err := os.WriteFile(filepath.Join(old, "hangar-apiserver"), []byte("#!/bin/sh\necho 'Usage of hangar-apiserver:' >&2\necho '  -metrics-listen string' >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	host, err := filepath.Abs("../../deploy/host")
	if err != nil {
		t.Fatal(err)
	}
	const on, off = "on", "off"
	for _, tt := range []struct {
		what     string
		bin      string
		localEnv string // the local env file's line, if any
		hostEnv  string // HANGAR_HOST_MEMORY_POOL in the host env file
		unit     string
		problem  string
	}{
		{"neither file sets it", now, "", "", off, ""},
		{"the local env file sets 1", now, "HANGAR_HOST_MEMORY_POOL=1", "", on, ""},
		{"the host env file sets 1", now, "", "1", on, ""},
		{"the local env file sets 0 over the host env file's 1", now, "HANGAR_HOST_MEMORY_POOL=0", "1", off, ""},
		{"the local env file sets 0", now, "HANGAR_HOST_MEMORY_POOL=0", "", off, ""},
		{"a value but 0 or 1", now, "HANGAR_HOST_MEMORY_POOL=yes", "", off, "HANGAR_HOST_MEMORY_POOL must be 1 (on) or 0 (off), not yes"},
		{"1 with a hangar-apiserver from before the flag", old, "HANGAR_HOST_MEMORY_POOL=1", "", on,
			"HANGAR_HOST_MEMORY_POOL=1 needs a hangar-apiserver with --host-memory-pool, and " + old + "/hangar-apiserver has none"},
		{"off with a hangar-apiserver from before the flag", old, "", "", off, ""},
	} {
		localEnv := filepath.Join(t.TempDir(), "local.env")
		if err := os.WriteFile(localEnv, []byte("HANGAR_BOOTSTRAP_ADMIN=a@example.com\nHANGAR_AUTH_MODE=dev\n"+tt.localEnv+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-c", `set -euo pipefail
. "$1/lib.sh"
. "$1/steps/80-services.sh"
SERVICES_INSTALLED_BIN=$2
LOCAL_ENV=$3
HANGAR_HOST_MEMORY_POOL=$4
HANGAR_NODE_NAME=n1 HANGAR_DEFAULT_MAX_OWNED_TENANTS=1
printf '[%s]\n' "$(services_host_memory_pool_problem)"
services_unit_hangar_apiserver | grep '^ExecStart='
`, "bash", host, tt.bin, localEnv, tt.hostEnv)
		cmd.Env = append(os.Environ(), "HANGAR_RELEASE_DIR=")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%s: %v\n%s", tt.what, err, out)
			continue
		}
		problem, unit, _ := strings.Cut(string(out), "]\n")
		if want := "[" + tt.problem; problem != want {
			t.Errorf("%s: the step's problem %q, want %q", tt.what, problem, want)
		}
		if has := strings.Contains(unit, " --host-memory-pool"); has != (tt.unit == on) {
			t.Errorf("%s: the apiserver's unit has --host-memory-pool %v, want it %s: %s", tt.what, has, tt.unit, unit)
		}
	}
}

// TestTheServicesStepPassesMonitoringURLs: deploy/host's services step
// passes the apiserver --prometheus-url and --alertmanager-url, at the
// addresses the monitoring step has them listen on, only when the
// apiserver's answer to -h names them (services_monitoring_probe): this
// very hangar-apiserver, built here, does; one from before them gets
// neither, and the step warns.
func TestTheServicesStepPassesMonitoringURLs(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	now, old := t.TempDir(), t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(now, "hangar-apiserver"), ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	// What a hangar-apiserver from before the flags answers -h with.
	if err := os.WriteFile(filepath.Join(old, "hangar-apiserver"), []byte("#!/bin/sh\necho 'Usage of hangar-apiserver:' >&2\necho '  -metrics-listen string' >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	host, err := filepath.Abs("../../deploy/host")
	if err != nil {
		t.Fatal(err)
	}
	monitoring, err := os.ReadFile(filepath.Join(host, "steps/90-monitoring.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// The URLs are where the monitoring step has Prometheus and
	// Alertmanager listen.
	const prometheus, alertmanager = "127.0.0.1:9090", "127.0.0.1:9093"
	for _, l := range []string{"MON_PROM_LISTEN=" + prometheus, "MON_AM_LISTEN=" + alertmanager} {
		if !strings.Contains(string(monitoring), "\n"+l+"\n") {
			t.Errorf("90-monitoring.sh has no %s", l)
		}
	}
	for bin, want := range map[string]string{
		now: "[ --prometheus-url http://" + prometheus + " --alertmanager-url http://" + alertmanager + "]\n",
		old: "warning: the hangar-apiserver this run installs has no --prometheus-url: it runs without it, and the console's Monitoring page answers Unavailable\n[]\n",
	} {
		cmd := exec.Command("bash", "-c", `set -euo pipefail
. "$1/lib.sh"
. "$1/steps/80-services.sh"
SERVICES_INSTALLED_BIN=$2
services_monitoring_note
printf '[%s]\n' "$(services_monitoring_flags)"
`, "bash", host, bin)
		cmd.Env = append(os.Environ(), "HANGAR_RELEASE_DIR=")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.HasSuffix(string(out), want) {
			t.Errorf("the services step on %s: %v, %q; want it to end %q", bin, err, out, want)
		}
	}
}

package chvm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// Usage reads the counters of the cgroup of the VM's unit, in the machines'
// slice or its pool's: its CPU time and the memory it holds.
func (h *Hypervisor) Usage(_ context.Context, machineUID string) (driver.VMUsage, error) {
	if err := checkUID(machineUID); err != nil {
		return driver.VMUsage{}, err
	}
	dir, err := h.cgroupDir(machineUID)
	if errors.Is(err, os.ErrNotExist) {
		return driver.VMUsage{}, fmt.Errorf("machine %s has no running VM: %w", machineUID, err)
	}
	if err != nil {
		return driver.VMUsage{}, err
	}
	u, err := readCgroupUsage(dir)
	if errors.Is(err, os.ErrNotExist) {
		return driver.VMUsage{}, fmt.Errorf("machine %s has no running VM: %w", machineUID, err)
	}
	return u, err
}

// Throughput adds up the counters Cloud Hypervisor keeps of each of the
// VM's devices, its boot's disks included.
func (h *Hypervisor) Throughput(ctx context.Context, machineUID string) (driver.VMThroughput, error) {
	if err := checkUID(machineUID); err != nil {
		return driver.VMThroughput{}, err
	}
	// By device and counter: a disk's and an interface's are told apart by
	// the counters they have, and the rest have neither's.
	var counters map[string]map[string]json.Number
	if err := h.chAPI(ctx, machineUID, http.MethodGet, "vm.counters", nil, &counters); err != nil {
		return driver.VMThroughput{}, err
	}
	var t driver.VMThroughput
	for dev, c := range counters {
		for name, total := range map[string]*uint64{
			"read_bytes": &t.DiskRead, "write_bytes": &t.DiskWritten, "read_ops": &t.DiskReads, "write_ops": &t.DiskWrites,
			"rx_bytes": &t.NetReceived, "tx_bytes": &t.NetTransmitted,
		} {
			v, ok := c[name]
			if !ok {
				continue
			}
			n, err := strconv.ParseUint(v.String(), 10, 64)
			if err != nil {
				return driver.VMThroughput{}, fmt.Errorf("machine %s: %s of %s: %w", machineUID, name, dev, err)
			}
			*total += n
		}
	}
	return t, nil
}

// readCgroupUsage reads cpu.stat's usage_usec and memory.current in the
// cgroup directory dir.
func readCgroupUsage(dir string) (driver.VMUsage, error) {
	stat, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return driver.VMUsage{}, err
	}
	usec, err := cpuUsageUsec(stat)
	if err != nil {
		return driver.VMUsage{}, fmt.Errorf("%s/cpu.stat: %w", dir, err)
	}
	cur, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return driver.VMUsage{}, err
	}
	mem, err := strconv.ParseUint(strings.TrimSpace(string(cur)), 10, 64)
	if err != nil {
		return driver.VMUsage{}, fmt.Errorf("%s/memory.current is %q, not a number of bytes", dir, strings.TrimSpace(string(cur)))
	}
	return driver.VMUsage{CPU: time.Duration(usec) * time.Microsecond, Memory: mem}, nil
}

// maxUsageUsec is the most microseconds a time.Duration holds.
const maxUsageUsec = uint64(1<<63-1) / uint64(time.Microsecond)

// cpuUsageUsec is the usage_usec line of a cgroup's cpu.stat.
func cpuUsageUsec(stat []byte) (uint64, error) {
	sc := bufio.NewScanner(bytes.NewReader(stat))
	for sc.Scan() {
		name, value, ok := strings.Cut(sc.Text(), " ")
		if !ok || name != "usage_usec" {
			continue
		}
		usec, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		if err != nil || usec > maxUsageUsec {
			return 0, fmt.Errorf("usage_usec is %q, not a number of microseconds", value)
		}
		return usec, nil
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("no usage_usec")
}

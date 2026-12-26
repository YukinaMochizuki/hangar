package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
)

// Pressure is how long at least one of the guest's tasks waited for each
// resource since it booted, in microseconds, as Stats says it.
type Pressure struct {
	CPU, Memory, IO uint64
}

// Filesystem is how full the filesystem on Device is; Device is empty for
// the root's.
type Filesystem struct {
	Device     string
	Size, Used uint64
}

// Stats says what the guest uses now. Its memory it must know; its pressure
// or a filesystem it cannot read is left out.
func (s *Server) Stats(context.Context, *connect.Request[guestv1.StatsRequest]) (*connect.Response[guestv1.StatsResponse], error) {
	if s.StatMemory == nil || s.StatPressure == nil || s.StatFilesystems == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this guest does not say what it uses"))
	}
	m, err := s.StatMemory()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	res := &guestv1.StatsResponse{Memory: &guestv1.MemoryUsageResponse{Total: m.Total, Available: m.Available}}
	if p, err := s.StatPressure(); err == nil {
		res.Pressure = &guestv1.PressureTotals{CpuUsec: p.CPU, MemoryUsec: p.Memory, IoUsec: p.IO}
	}
	for _, f := range s.StatFilesystems() {
		res.Filesystems = append(res.Filesystems, &guestv1.FilesystemStats{Device: f.Device, Size: f.Size, Used: f.Used})
	}
	return connect.NewResponse(res), nil
}

// ReadPressure reads the pressure files in dir, /proc/pressure in a guest.
// A kernel that does not count pressure has none of them.
func ReadPressure(dir string) (Pressure, error) {
	var p Pressure
	for name, total := range map[string]*uint64{"cpu": &p.CPU, "memory": &p.Memory, "io": &p.IO} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return Pressure{}, err
		}
		if *total, err = parsePressure(b); err != nil {
			return Pressure{}, fmt.Errorf("the %s pressure: %w", name, err)
		}
	}
	return p, nil
}

// parsePressure is the total of the "some" line of a pressure file, in
// microseconds.
func parsePressure(b []byte) (uint64, error) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || fields[0] != "some" {
			continue
		}
		for _, f := range fields[1:] {
			if v, ok := strings.CutPrefix(f, "total="); ok {
				return strconv.ParseUint(v, 10, 64)
			}
		}
		return 0, fmt.Errorf("no total in %q", sc.Text())
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New(`no "some" line`)
}

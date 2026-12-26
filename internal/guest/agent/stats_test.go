package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
)

const pressureFile = "some avg10=1.20 avg60=0.40 avg300=0.10 total=123456\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=789\n"

func TestReadPressure(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("cpu", pressureFile)
	write("memory", "some avg10=0.00 avg60=0.00 avg300=0.00 total=5\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=4\n")
	if p, err := ReadPressure(dir); err == nil {
		t.Errorf("with no io file, read %+v", p)
	}
	write("io", "some avg10=0.00 avg60=0.00 avg300=0.00 total=7\n")
	p, err := ReadPressure(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Pressure{CPU: 123456, Memory: 5, IO: 7}); p != want {
		t.Errorf("read %+v, want %+v", p, want)
	}
	for name, content := range map[string]string{
		"no some line": "full avg10=0.00 avg60=0.00 avg300=0.00 total=4\n",
		"no total":     "some avg10=0.00\n",
		"not a number": "some avg10=0.00 total=much\n",
		"empty":        "",
	} {
		write("io", content)
		if p, err := ReadPressure(dir); err == nil {
			t.Errorf("%s: read %+v, want an error", name, p)
		}
	}
}

// TestStats: the guest says its memory, pressure and filesystems in one
// answer; what it cannot read of the last two is left out, not zero, and a
// guest that cannot say its stats is one from before it could.
func TestStats(t *testing.T) {
	req := connect.NewRequest(&guestv1.StatsRequest{})
	mem := func() (Memory, error) { return Memory{Total: 1 << 30, Available: 1 << 29}, nil }
	if _, err := (&Server{StatMemory: mem}).Stats(t.Context(), req); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("a guest that says its memory alone: %v, want Unimplemented", err)
	}
	s := &Server{
		StatMemory:   mem,
		StatPressure: func() (Pressure, error) { return Pressure{CPU: 1, Memory: 2, IO: 3}, nil },
		StatFilesystems: func() []Filesystem {
			return []Filesystem{{Size: 100, Used: 10}, {Device: "/dev/vdc", Size: 200, Used: 20}}
		},
	}
	res, err := s.Stats(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	want := &guestv1.StatsResponse{
		Memory:   &guestv1.MemoryUsageResponse{Total: 1 << 30, Available: 1 << 29},
		Pressure: &guestv1.PressureTotals{CpuUsec: 1, MemoryUsec: 2, IoUsec: 3},
		Filesystems: []*guestv1.FilesystemStats{
			{Size: 100, Used: 10}, {Device: "/dev/vdc", Size: 200, Used: 20},
		},
	}
	if !proto.Equal(res.Msg, want) {
		t.Errorf("answered %v, want %v", res.Msg, want)
	}
	s.StatPressure = func() (Pressure, error) { return Pressure{}, errors.New("not counted") }
	s.StatFilesystems = func() []Filesystem { return nil }
	want.Pressure, want.Filesystems = nil, nil
	if res, err := s.Stats(t.Context(), req); err != nil || !proto.Equal(res.Msg, want) {
		t.Errorf("without pressure or filesystems: %v, %v; want %v", res, err, want)
	}
}

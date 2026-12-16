package bootdisk_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/internal/guest/bootdisk"
)

func TestARoundTripOnAPaddedDisk(t *testing.T) {
	for name, cfg := range map[string]*guestv1.BootConfig{
		"a container": {
			Process:     &guestv1.Process{Args: []string{"nginx", "-g", "daemon off;"}, Env: []string{"PATH=/usr/bin"}, User: "101:101"},
			Interfaces:  []*guestv1.Interface{{Mac: "02:00:00:00:00:01", Address: "10.0.0.5/24", Gateway: "10.0.0.1"}},
			Hostname:    "api",
			Nameservers: []string{"192.0.2.53"},
			MachineUid:  "5d0c3f4e-0000-4000-8000-000000000001",
			Volumes: []*guestv1.Volume{
				{Device: "/dev/vdc", Target: "/data", Name: "data"},
				{Name: "media", Target: "/srv/media", ReadOnly: true, Subpath: "public", FileShare: &guestv1.FileShareMount{Address: "10.0.0.9"}},
			},
		},
		"a container reading secrets": {
			Process:    &guestv1.Process{Args: []string{"app"}, Env: []string{"PATH=/usr/bin"}},
			MachineUid: "5d0c3f4e-0000-4000-8000-000000000004",
			Secrets:    []*guestv1.SecretFile{{Source: "db", Target: "db", Uid: 1000, Gid: 1000, Mode: 0o400}},
			SecretEnv:  []*guestv1.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}},
		},
		"a Shared container of a memory pool": {
			Process:       &guestv1.Process{Args: []string{"sh"}},
			MachineUid:    "5d0c3f4e-0000-4000-8000-000000000003",
			BootMemoryMib: 1024,
		},
		"a FileShare's server": {
			Interfaces: []*guestv1.Interface{{Mac: "02:00:00:00:00:02", Address: "10.0.0.9/24"}},
			FileShareServer: &guestv1.FileShareServer{Export: &guestv1.FileShareExport{
				Clients: []*guestv1.FileShareClient{{Address: "10.0.0.5"}, {Address: "10.0.0.6", ReadOnly: true}},
				Squash:  guestv1.FileShareSquash_FILE_SHARE_SQUASH_ALL, AnonUid: 1000, AnonGid: 1000,
			}},
		},
	} {
		var disk bytes.Buffer
		if err := bootdisk.Write(&disk, cfg); err != nil {
			t.Fatal(err)
		}
		disk.Write(make([]byte, 4096)) // the rest of the block
		got, err := bootdisk.Read(&disk)
		if err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(got, cfg) {
			t.Errorf("%s: read %v, wrote %v", name, got, cfg)
		}
	}
}

func TestWhatIsNotABootDisk(t *testing.T) {
	for name, disk := range map[string]string{
		"empty":     "",
		"no magic":  strings.Repeat("x", 64),
		"truncated": "HANGARBOOT1\n\x00\x00\x00\x10abc",
		"too large": "HANGARBOOT1\n\x7f\x00\x00\x00",
	} {
		if _, err := bootdisk.Read(strings.NewReader(disk)); err == nil {
			t.Errorf("%s: read as a boot disk", name)
		}
	}

	// A well-formed disk under another magic, as a future format would be.
	var disk bytes.Buffer
	if err := bootdisk.Write(&disk, &guestv1.BootConfig{Hostname: "api"}); err != nil {
		t.Fatal(err)
	}
	other := bytes.Replace(disk.Bytes(), []byte("HANGARBOOT1"), []byte("HANGARBOOT9"), 1)
	if _, err := bootdisk.Read(bytes.NewReader(other)); err == nil {
		t.Error("another magic: read as a boot disk")
	}

	// A disk whose magic says otherwise than its config of secrets, as a
	// writer that would let an older guest run the process without them.
	for name, cfg := range map[string]*guestv1.BootConfig{
		"secret files": {Secrets: []*guestv1.SecretFile{{Source: "db", Target: "db", Mode: 0o400}}},
		"secret env":   {SecretEnv: []*guestv1.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}}},
	} {
		var disk bytes.Buffer
		if err := bootdisk.Write(&disk, cfg); err != nil {
			t.Fatal(err)
		}
		v1 := bytes.Replace(disk.Bytes(), []byte("HANGARBOOT2"), []byte("HANGARBOOT1"), 1)
		if _, err := bootdisk.Read(bytes.NewReader(v1)); err == nil {
			t.Errorf("%s under the first magic: read as a boot disk", name)
		}
	}
	none := bytes.Replace(disk.Bytes(), []byte("HANGARBOOT1"), []byte("HANGARBOOT2"), 1)
	if _, err := bootdisk.Read(bytes.NewReader(none)); err == nil {
		t.Error("no secrets under the secrets magic: read as a boot disk")
	}
}

// TestAnOlderGuestRefusesADiskNamingSecrets: a hangar-init from before
// Secrets, whose reader takes the first magic alone, refuses the boot disk
// of a container that reads secrets, so it never runs the process without
// them; a disk naming none it reads as ever.
func TestAnOlderGuestRefusesADiskNamingSecrets(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg     *guestv1.BootConfig
		refused bool
	}{
		"secret files": {&guestv1.BootConfig{Process: &guestv1.Process{Args: []string{"app"}}, Secrets: []*guestv1.SecretFile{{Source: "db", Target: "db", Mode: 0o400}}}, true},
		"secret env":   {&guestv1.BootConfig{Process: &guestv1.Process{Args: []string{"app"}}, SecretEnv: []*guestv1.SecretEnv{{Name: "T", Secret: "api", Key: "t"}}}, true},
		"no secrets":   {&guestv1.BootConfig{Process: &guestv1.Process{Args: []string{"app"}}}, false},
	} {
		var disk bytes.Buffer
		if err := bootdisk.Write(&disk, tc.cfg); err != nil {
			t.Fatal(err)
		}
		_, err := olderRead(bytes.NewReader(disk.Bytes()))
		if refused := err != nil; refused != tc.refused {
			t.Errorf("%s: an older hangar-init read it with %v; want refused %t", name, err, tc.refused)
		}
	}
}

// olderRead is Read as hangar-init had it before Secrets, verbatim but for
// its name and the magic it inlines.
func olderRead(r io.Reader) (*guestv1.BootConfig, error) {
	magic := []byte("HANGARBOOT1\n")
	head := make([]byte, len(magic)+4)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, fmt.Errorf("reading the boot disk's header: %w", err)
	}
	if !bytes.Equal(head[:len(magic)], magic) {
		return nil, errors.New("not a boot disk: no magic")
	}
	n := binary.BigEndian.Uint32(head[len(magic):])
	if n > bootdisk.MaxSize {
		return nil, fmt.Errorf("boot config says it is %d bytes; at most %d fit", n, bootdisk.MaxSize)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, fmt.Errorf("reading the boot config: %w", err)
	}
	cfg := &guestv1.BootConfig{}
	if err := proto.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("decoding the boot config: %w", err)
	}
	return cfg, nil
}

package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/internal/guest/agent"
	"github.com/YukinaMochizuki/hangar/internal/guest/bootdisk"
	"github.com/YukinaMochizuki/hangar/internal/guest/secretfs"
	"github.com/YukinaMochizuki/hangar/internal/guest/supervise"
)

// A container that names Secrets reads them as files under /run/secrets
// and as env vars, whose values the node gives over the agent at each boot
// (SetSecrets); hangar-init holds the process until they have come. See
// docs/decisions/workload-secrets.md.

// secretsDir is where the container reads its secrets.
const secretsDir = "/run/secrets"

// secretsSize bounds the tmpfs under secretsDir: a rotation holds two
// deliveries of at most 16 Secrets of 64 KiB for a moment, each file
// taking a page at least.
const secretsSize = "16m"

// mountSecrets mounts a tmpfs of hangar-init's at secretsDir, mounted over
// again read-only for the container, and returns the store of cfg's
// Secrets, which writes through the writable mount beneath. A container
// naming no Secret has a store of none and no mount.
func mountSecrets(cfg *guestv1.BootConfig) (*secretfs.Store, error) {
	if !bootdisk.NamesSecrets(cfg) {
		return secretfs.New(nil, nil, nil)
	}
	if err := os.MkdirAll(secretsDir, 0o755); err != nil {
		return nil, err
	}
	const flags = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
	if err := unix.Mount("tmpfs", secretsDir, "tmpfs", flags, "mode=0755,size="+secretsSize); err != nil {
		return nil, fmt.Errorf("mounting %s: %w", secretsDir, err)
	}
	// Opened before the read-only mount goes over it: what the store
	// writes through it goes to the writable mount, which nothing else
	// reaches by a path.
	dir, err := os.Open(secretsDir)
	if err != nil {
		return nil, err
	}
	if err := unix.Mount(secretsDir, secretsDir, "", unix.MS_BIND, ""); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("binding %s: %w", secretsDir, err)
	}
	if err := unix.Mount("", secretsDir, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY|flags, ""); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("making %s read-only: %w", secretsDir, err)
	}
	s, err := secretfs.New(dir, cfg.GetSecrets(), cfg.GetSecretEnv())
	if err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("the boot disk's secrets: %w", err)
	}
	return s, nil
}

// waitForSecrets holds the process back until store has its Secrets, and
// reports whether it may start: not if a stop was asked first.
func waitForSecrets(store *secretfs.Store, stopper *supervise.Stopper, logf func(string, ...any)) bool {
	select {
	case <-store.Released():
		return true
	default:
	}
	logf("hangar-init: waiting for the container's secrets from the node")
	select {
	case <-store.Released():
		logf("hangar-init: the container's secrets came; starting its process")
		return true
	case <-stopper.Asked():
		logf("hangar-init: stopped while waiting for the container's secrets; its process never ran")
		return false
	}
}

// secretsAgent has the guest agent take and say store's Secrets, and give
// each exec the secret env it does not set itself, after what the agent
// gave it before.
func secretsAgent(s *agent.Server, store *secretfs.Store) {
	s.SecretsGive = func(d []*guestv1.SecretData, more bool) error {
		err := store.Give(d, more)
		if errors.Is(err, secretfs.ErrRefused) {
			return fmt.Errorf("%w: %w", agent.ErrSecretsRefused, err)
		}
		return err
	}
	s.SecretsHeld = store.Status
	before := s.ExecEnv
	s.ExecEnv = func(env []string) []string {
		if before != nil {
			env = before(env)
		}
		return store.ExecEnv(env)
	}
}

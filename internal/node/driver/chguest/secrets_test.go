package chguest_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/internal/guest/agent"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// TestTheSecretsCalls: the driver carries the values to the agent, over as
// many calls as they need, reads what the guest holds, and maps the
// agent's refusals to the driver's errors; a guest from before secrets
// cannot.
func TestTheSecretsCalls(t *testing.T) {
	old := guestOn(serveCH(t, agent.Port, &agent.Server{}, func() {}))
	if _, err := old.SetSecrets(t.Context(), "m1", []driver.GuestSecret{{Name: "db"}}); !errors.Is(err, driver.ErrGuestCannot) {
		t.Errorf("set on an old guest: %v, want ErrGuestCannot", err)
	}
	if _, err := old.SecretsStatus(t.Context(), "m1"); !errors.Is(err, driver.ErrGuestCannot) {
		t.Errorf("status of an old guest: %v, want ErrGuestCannot", err)
	}

	var calls [][]*guestv1.SecretData
	var mores []bool
	var giveErr error
	g := guestOn(serveCH(t, agent.Port, &agent.Server{
		SecretsGive: func(d []*guestv1.SecretData, more bool) error {
			if giveErr == nil {
				calls, mores = append(calls, d), append(mores, more)
			}
			return giveErr
		},
		SecretsHeld: func() *guestv1.SecretsStatusResponse {
			return &guestv1.SecretsStatusResponse{Released: true, Secrets: []*guestv1.HeldSecret{{Name: "db", ContentHmac: "h2", EnvHmac: "h1"}}}
		},
	}, func() {}))
	// More than one message holds together, as 16 Secrets of 64 KiB do.
	var secrets []driver.GuestSecret
	for i := range 16 {
		secrets = append(secrets, driver.GuestSecret{Name: fmt.Sprint("s", i), Data: map[string][]byte{"k": bytes.Repeat([]byte("v"), 64<<10)}, ContentHMAC: "h"})
	}
	st, err := g.SetSecrets(t.Context(), "m1", secrets)
	if err != nil {
		t.Fatal(err)
	}
	want := driver.GuestSecrets{Released: true, Held: []driver.HeldSecret{{Name: "db", ContentHMAC: "h2", EnvHMAC: "h1"}}}
	if fmt.Sprint(st) != fmt.Sprint(want) {
		t.Errorf("status %+v, want %+v", st, want)
	}
	var got []string
	for _, c := range calls {
		for _, d := range c {
			if len(d.GetData()["k"]) != 64<<10 || d.GetContentHmac() != "h" {
				t.Errorf("%s came as %d bytes, HMAC %q", d.GetName(), len(d.GetData()["k"]), d.GetContentHmac())
			}
			got = append(got, d.GetName())
		}
	}
	if len(calls) < 2 || len(got) != 16 {
		t.Errorf("16 secrets of 64 KiB came as %d calls of %q", len(calls), got)
	}
	// One delivery: every call but the last says more follow.
	for i, more := range mores {
		if more != (i < len(mores)-1) {
			t.Errorf("call %d of %d says more %t", i+1, len(mores), more)
		}
	}
	calls, mores = nil, nil
	if _, err := g.SetSecrets(t.Context(), "m1", secrets[:1]); err != nil || len(mores) != 1 || mores[0] {
		t.Errorf("a delivery of one call: %v, more %v", err, mores)
	}
	if st, err := g.SecretsStatus(t.Context(), "m1"); err != nil || fmt.Sprint(st) != fmt.Sprint(want) {
		t.Errorf("status %+v, %v", st, err)
	}
	giveErr = fmt.Errorf("%w: secret %q is not one the boot disk names", agent.ErrSecretsRefused, "x")
	if _, err := g.SetSecrets(t.Context(), "m1", secrets[:1]); !errors.Is(err, driver.ErrSecretsRefused) {
		t.Errorf("the guest refusing: %v, want ErrSecretsRefused", err)
	}
}

// TestAGuestSecretFormatsWithoutItsValues: however a GuestSecret is
// printed, logged or encoded by mistake, its values are not.
func TestAGuestSecretFormatsWithoutItsValues(t *testing.T) {
	const value = "CANARY-chguest-9d"
	s := driver.GuestSecret{Name: "db", Data: map[string][]byte{"password": []byte(value)}, ContentHMAC: "h"}
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "secret", s, "secrets", []driver.GuestSecret{s})
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "secret", s)
	// In any encoding: as text, as JSON's base64, as bytes printed, or
	// as the map that holds it.
	leaks := []string{value, base64.StdEncoding.EncodeToString([]byte(value)), fmt.Sprintf("%d", []byte(value)), "password"}
	for _, out := range []string{fmt.Sprint(s), fmt.Sprintf("%+v", s), fmt.Sprintf("%#v", s), fmt.Sprintf("%v", []driver.GuestSecret{s}), logged.String()} {
		for _, leak := range leaks {
			if strings.Contains(out, leak) {
				t.Errorf("a GuestSecret formats with its value, as %q: %s", leak, out)
			}
		}
	}
}

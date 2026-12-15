package chguest

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/internal/guest/agent"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// maxSecretsCall bounds the values one SetSecrets carries, well under what
// the agent reads of a message: a container's Secrets can hold more than
// that together, and go over several calls, each but the last saying more
// follow, which the guest takes as one delivery with the last.
const maxSecretsCall = agent.MaxMessage / 2

// SetSecrets gives the guest agent the values of its Secrets, one delivery
// over as many calls as they need.
func (g Guest) SetSecrets(ctx context.Context, machineUID string, secrets []driver.GuestSecret) (driver.GuestSecrets, error) {
	c, done := g.Client(machineUID)
	defer done()
	var st *guestv1.SecretsStatusResponse
	batches := secretBatches(secrets, maxSecretsCall)
	for i, batch := range batches {
		res, err := c.SetSecrets(ctx, connect.NewRequest(&guestv1.SetSecretsRequest{Secrets: batch, More: i < len(batches)-1}))
		if err := secretsError(err); err != nil {
			return driver.GuestSecrets{}, err
		}
		st = res.Msg.GetStatus()
	}
	if st == nil {
		return g.SecretsStatus(ctx, machineUID)
	}
	return guestSecretsOf(st), nil
}

// SecretsStatus asks the guest agent what it holds of its Secrets.
func (g Guest) SecretsStatus(ctx context.Context, machineUID string) (driver.GuestSecrets, error) {
	c, done := g.Client(machineUID)
	defer done()
	res, err := c.SecretsStatus(ctx, connect.NewRequest(&guestv1.SecretsStatusRequest{}))
	if err := secretsError(err); err != nil {
		return driver.GuestSecrets{}, err
	}
	return guestSecretsOf(res.Msg), nil
}

// secretBatches are secrets as SetSecrets carries them, each batch at most
// limit bytes encoded but for one Secret larger alone.
func secretBatches(secrets []driver.GuestSecret, limit int) [][]*guestv1.SecretData {
	var out [][]*guestv1.SecretData
	var batch []*guestv1.SecretData
	size := 0
	for _, s := range secrets {
		d := &guestv1.SecretData{Name: s.Name, Data: s.Data, ContentHmac: s.ContentHMAC}
		n := proto.Size(d) + 8
		if len(batch) > 0 && size+n > limit {
			out, batch, size = append(out, batch), nil, 0
		}
		batch, size = append(batch, d), size+n
	}
	if len(batch) > 0 {
		out = append(out, batch)
	}
	return out
}

func secretsError(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented:
		return fmt.Errorf("%w: %w", driver.ErrGuestCannot, err)
	case connect.CodeInvalidArgument:
		return fmt.Errorf("%w: %w", driver.ErrSecretsRefused, err)
	}
	return err
}

func guestSecretsOf(st *guestv1.SecretsStatusResponse) driver.GuestSecrets {
	out := driver.GuestSecrets{Released: st.GetReleased()}
	for _, h := range st.GetSecrets() {
		out.Held = append(out.Held, driver.HeldSecret{Name: h.GetName(), ContentHMAC: h.GetContentHmac(), EnvHMAC: h.GetEnvHmac()})
	}
	return out
}

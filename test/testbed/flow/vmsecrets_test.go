//go:build testbed

package flow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/secrets"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/diskimgtest"
)

// vmSecretValue is the value the VM reads; it shows only its hash, so the
// value itself may be looked for in every log.
const vmSecretValue = "flow-CANARY-vm-secret-7d2e"

// vmSecretsUserData reads the Secret flow-db from the metadata service and
// shows on the serial console its keys, the hash of its password, and the
// status of what must be refused: a request without the header, one
// relayed, and one for a Secret the VM does not name.
const vmSecretsUserData = `#cloud-config
runcmd:
- - sh
  - -c
  - |
    u=http://169.254.169.254/hangar/v1/secrets
    h='Metadata-Flavor: Hangar'
    {
      echo "hangar-sec keys: $(curl -sf -H "$h" $u/flow-db/ | tr '\n' ' ')"
      echo "hangar-sec hash: $(curl -sf -H "$h" $u/flow-db/password | sha256sum | cut -d' ' -f1)"
      echo "hangar-sec bare: $(curl -s -o /dev/null -w '%{http_code}' $u/flow-db/password)"
      echo "hangar-sec relayed: $(curl -s -o /dev/null -w '%{http_code}' -H "$h" -H 'X-Forwarded-For: 10.0.0.1' $u/flow-db/password)"
      echo "hangar-sec unnamed: $(curl -s -o /dev/null -w '%{http_code}' -H "$h" $u/flow-other/password)"
      echo "hangar-sec done"
    } > /dev/ttyS0
`

// TestAVMReadsItsSecret: an Ubuntu cloud image naming an opaque Secret
// reads it from the metadata service with curl, as its user-data does:
// the Secret's keys and its password, whose hash it shows on the serial
// console; without the header, relayed, or for a Secret it does not name,
// it is refused. The value is in no log of the apiserver's, the agent's
// or the guest's console.
func TestAVMReadsItsSecret(t *testing.T) {
	if installed {
		t.Skip("the installed services run with their own key-encryption key, and the installed agent trusts no test server's certificate")
	}
	srv := diskimgtest.New(t)
	url, _ := srv.Serve(t, diskimgtest.UbuntuName, diskimgtest.Ubuntu(t))
	fw, certs := diskimgtest.Firmware(t), srv.CertFile(t)
	c := startClusterWith(t, func(c *cluster) {
		kek := filepath.Join(apiDir, "secrets-kek")
		if err := os.WriteFile(kek, []byte(secrets.NewKEK("flow").String()), 0o600); err != nil {
			t.Fatal(err)
		}
		nobody := lookupUID(t, "nobody")
		if err := os.Chown(kek, nobody, nobody); err != nil {
			t.Fatal(err)
		}
		c.apiArgs = append(c.apiArgs, "--secrets-kek", kek)
		c.nodeArgs = []string{"--vm-firmware", fw}
		c.nodeEnv = []string{"SSL_CERT_FILE=" + certs}
	})
	c.applyYAML(fmt.Sprintf(`apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Image
metadata: {name: noble}
spec: {url: %q, sha256: %s, os: ubuntu, version: "24.04"}
`, url, diskimgtest.UbuntuSHA256))
	c.cli("create", "secret", "opaque", "flow-db", "--from-literal", "password="+vmSecretValue, "--from-literal", "user=app")
	c.cli("create", "secret", "opaque", "flow-other", "--from-literal", "password="+vmSecretValue)
	ud, _ := json.Marshal(vmSecretsUserData)
	start := time.Now()
	c.applyYAML(fmt.Sprintf(`apiVersion: compute.hangarlab.cloud/v1alpha1
kind: VirtualMachine
metadata: {name: secretive}
spec:
  rootDisk: {fromImage: {image: {name: noble}}}
  resources: {cpu: 2, memory: 1Gi}
  secrets: [flow-db]
  userData: %s
`, ud))
	c.cli("wait", "vm", "secretive", "--for=condition=Ready", "--timeout=10m")
	t.Logf("Ready %v after the apply", time.Since(start).Round(time.Second))

	var out string
	eventually(t, 12*time.Minute, "the user-data's report on the serial console", func() (bool, string) {
		out = c.cli("logs", "vm", "secretive")
		lines := strings.Split(out, "\n")
		return strings.Contains(out, "hangar-sec done"), strings.Join(lines[max(0, len(lines)-15):], "\n")
	})
	t.Logf("the guest read its secret %v after the apply", time.Since(start).Round(time.Second))
	sum := sha256.Sum256([]byte(vmSecretValue))
	for _, want := range []string{
		"hangar-sec keys: password user",
		"hangar-sec hash: " + hex.EncodeToString(sum[:]),
		"hangar-sec bare: 403",
		"hangar-sec relayed: 403",
		"hangar-sec unnamed: 404",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the serial console lacks %q", want)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "hangar-sec") {
			t.Logf("console: %s", strings.TrimSpace(line))
		}
	}
	if strings.Contains(out, vmSecretValue) {
		t.Error("the serial console holds the value")
	}
	for _, u := range []string{apiUnit, nodeUnit} {
		if logs := mustRun(t, "journalctl", "-u", u, "--since", "-30min", "--no-pager"); strings.Contains(logs, vmSecretValue) {
			t.Errorf("the journal of %s holds the value", u)
		}
	}

	c.cli("delete", "vm", "secretive")
	c.cli("wait", "vm", "secretive", "--for=delete", "--timeout=3m")
}

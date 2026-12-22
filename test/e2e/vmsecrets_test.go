package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/metadata"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// askSecret asks the default network's metadata service for path under
// /hangar/v1/secrets/ as the machine at addr would, with the header
// Metadata-Flavor: Hangar, and hdr on top.
func (w *world) askSecret(addr, path string, hdr http.Header) (int, string) {
	w.t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://"+driver.MetadataAddr.String()+metadata.SecretsPrefix+path, nil)
	r.RemoteAddr = addr + ":40000"
	r.Header.Set(metadata.FlavorHeader, metadata.Flavor)
	for k, v := range hdr {
		r.Header[k] = v
	}
	rec := httptest.NewRecorder()
	w.metadata.Handler(w.networkUID("default")).ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

// secretServed waits for the machine at addr to be answered path as code
// and body.
func (w *world) secretServed(addr, path string, code int, body string) {
	w.t.Helper()
	testutil.Eventually(w.t, fmt.Sprintf("%s served %s as %d %q", addr, path, code, body), func() (bool, string) {
		c, b := w.askSecret(addr, path, nil)
		return c == code && b == body, fmt.Sprintf("%d %q", c, b)
	})
}

// applyVMReading applies the VM name, booting noble, whose guest reads the
// Secrets names.
func (w *world) applyVMReading(name string, names ...string) {
	w.t.Helper()
	if _, err := w.root.Apply(context.Background(), registry.VirtualMachine, &computev1alpha1.VirtualMachine{
		Metadata: &metav1.ObjectMeta{Project: project, Name: name},
		Spec: &computev1alpha1.VirtualMachineSpec{
			RootDisk: &computev1alpha1.VirtualMachineRootDisk{Source: &computev1alpha1.VirtualMachineRootDisk_FromImage{
				FromImage: &computev1alpha1.VirtualMachineImageDisk{Image: &storagev1alpha1.ImageSource{Name: "noble"}},
			}},
			Secrets: names,
		},
	}); err != nil {
		w.t.Fatal(err)
	}
}

// TestAVMReadsItsSecretsFromTheMetadataService: a VM's guest reads each key
// of an opaque Secret its spec names, and its keys, from the metadata
// service, with the header Metadata-Flavor: Hangar and not relayed; a new
// value is read at the next request, and a deleted Secret is not found at
// once. Another VM, a container that names the Secret for itself, and the
// VM asking for a Secret it does not name are all not found; changing the
// names restarts nothing. No value reaches a log, or what the VM runs.
func TestAVMReadsItsSecretsFromTheMetadataService(t *testing.T) {
	t.Parallel()
	w, logs := newWorkloadSecretsWorld(t)
	w.host.AddDiskImage(cloudURL, "sha256:"+cloudSHA, 3*gib)
	w.applyImage("noble", cloudSHA)
	w.applyOpaque("db", map[string]string{"password": "db-1", "user": "app"})
	w.applyOpaque("unnamed", map[string]string{"password": "other-1"})
	w.applyVMReading("web", "db", "later")
	w.applyVMReading("plain")
	ct := container("api", "nginx")
	ct.Spec.Secrets = []*computev1alpha1.ContainerSecret{{Source: "db"}}
	w.apply(ct)
	w.waitVMReason("web", "Running")
	w.waitVMReason("plain", "Running")
	w.waitReason("api", "Running")
	web, plain, api := addrOf(w.machine2(vmMachineOf("web"))), addrOf(w.machine2(vmMachineOf("plain"))), addrOf(w.machine("api"))

	w.secretServed(web, "db/password", http.StatusOK, workloadValue("db-1"))
	w.secretServed(web, "db/user", http.StatusOK, workloadValue("app"))
	w.secretServed(web, "db/", http.StatusOK, "password\nuser\n")
	// The metadata service logs to the buffer the world checks for values.
	if l := logs.String(); !strings.Contains(l, "a secret's key given") || !strings.Contains(l, "secret=db key=password") {
		t.Error("the metadata service's log is not the one checked for values")
	}
	for what, hdr := range map[string]http.Header{
		"without the header": {metadata.FlavorHeader: nil},
		"relayed":            {"X-Forwarded-For": {"10.0.0.1"}},
	} {
		if code, body := w.askSecret(web, "db/password", hdr); code != http.StatusForbidden {
			t.Errorf("%s: %d %q, want 403", what, code, body)
		}
	}
	notFound := func(what, addr, path string) {
		t.Helper()
		if code, body := w.askSecret(addr, path, nil); code != http.StatusNotFound {
			t.Errorf("%s: %d %q, want 404", what, code, body)
		}
	}
	notFound("another VM", plain, "db/password")
	notFound("a container naming the secret", api, "db/password")
	notFound("a secret the VM does not name", web, "unnamed/password")
	notFound("a secret named that does not exist", web, "later/password")
	notFound("a key the secret does not hold", web, "db/token")

	// A rotation is read at once, and so is a delete.
	w.applyOpaque("db", map[string]string{"password": "db-2"})
	if code, body := w.askSecret(web, "db/password", nil); code != http.StatusOK || body != workloadValue("db-2") {
		t.Errorf("after a rotation: %d %q", code, body)
	}
	w.applyOpaque("later", map[string]string{"token": "later-1"})
	if code, body := w.askSecret(web, "later/token", nil); code != http.StatusOK || body != workloadValue("later-1") {
		t.Errorf("a secret made after the VM names it: %d %q", code, body)
	}
	if _, err := w.root.Delete(context.Background(), registry.Secret, client.Key{Project: project, Name: "later"}); err != nil {
		t.Fatal(err)
	}
	notFound("a secret deleted", web, "later/token")

	// Naming none restarts nothing, and the guest no longer reads it.
	uid := w.machine2(vmMachineOf("web")).GetMetadata().GetUid()
	before := w.host.Snapshot().VMs[uid]
	w.applyVMReading("web")
	w.secretServed(web, "db/password", http.StatusNotFound, "404 page not found\n")
	testutil.Unchanged(w.t, "web's VM, given new secrets", 200*time.Millisecond, w.vmVersion(uid))
	now := w.host.Snapshot().VMs[uid]
	if now.Boots != before.Boots || !now.Started.Equal(before.Started) || now.State != driver.VMRunning {
		t.Errorf("new secrets restarted the VM: %+v, was %+v", now, before)
	}

	for _, name := range []string{"web", "plain"} {
		if _, err := w.root.Delete(context.Background(), registry.VirtualMachine, client.Key{Project: project, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	w.delete("api")
	w.deleteImage("noble")
	w.waitHostEmpty()
}

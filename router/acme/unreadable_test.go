package acme

import (
	"slices"
	"sync"
	"testing"
	"time"

	v1controller "github.com/randy-girard/flynn/controller/client/v1"
	ct "github.com/randy-girard/flynn/controller/types"
)

// CORE-112: the key of one managed certificate does not decrypt. An update without the key would
// take it for a certificate that never had one, so the row stays, and the others go on.
func TestACertificateThatCannotBeRead(t *testing.T) {
	for _, token := range []string{"", "acme-token-value"} {
		t.Setenv("ACME_TOKEN", token)
		c, err := newControllerClient(map[string]string{"AUTH_KEY": "from-meta"})
		if err != nil {
			t.Fatal(err)
		}
		if c.(*v1controller.Client).Header.Get(ct.UnreadableHeader) != "true" {
			t.Errorf("with the token %q: the service does not ask for the certificates that cannot be read", token)
		}
	}

	const reason = "cannot decrypt managed_certificates.key"
	list := func(status ct.ManagedCertificateStatus) []*ct.ManagedCertificate {
		return []*ct.ManagedCertificate{
			{ID: "broken", Domain: "broken.example.com", Status: status, Unreadable: reason},
			{ID: "good", Domain: "good.example.com", Status: status},
		}
	}
	ctrl := &stubController{
		expiring: list(ct.ManagedCertificateStatusIssued),
		failed:   list(ct.ManagedCertificateStatusFailed),
		pending:  list(ct.ManagedCertificateStatusPending),
	}
	s := testService(ctrl)
	var mtx sync.Mutex
	var handled []string
	s.handle = func(cert *ct.ManagedCertificate) {
		mtx.Lock()
		defer mtx.Unlock()
		handled = append(handled, cert.ID)
	}
	s.reconcile()
	go s.Run()
	for _, cert := range list(ct.ManagedCertificateStatusPending) {
		ctrl.waitStream(t) <- cert
	}
	s.Stop()
	time.Sleep(50 * time.Millisecond)
	mtx.Lock()
	defer mtx.Unlock()
	if len(handled) == 0 || slices.Contains(handled, "broken") {
		t.Errorf("handled %v, want only good", handled)
	}
	var updated []string
	for _, cert := range ctrl.updates {
		updated = append(updated, cert.ID)
	}
	if len(updated) == 0 || slices.Contains(updated, "broken") {
		t.Errorf("updated %v, want only good", updated)
	}
}

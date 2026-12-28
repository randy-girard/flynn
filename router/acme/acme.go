package acme

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	acmelib "github.com/eggsampler/acme/v3"
	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/stream"
)

// DefaultDirectoryURL is the default ACME directory URL (Let's Encrypt production)
const DefaultDirectoryURL = "https://acme-v02.api.letsencrypt.org/directory"

// StagingDirectoryURL is the Let's Encrypt staging URL for testing
const StagingDirectoryURL = "https://acme-staging-v02.api.letsencrypt.org/directory"

// ControllerClient is an interface that provides streaming and updating of managed
// certificates. The acme:issue token reaches no route API (NEW-30)
type ControllerClient interface {
	StreamManagedCertificates(since *time.Time, output chan *ct.ManagedCertificate) (stream.Stream, error)
	UpdateManagedCertificate(cert *ct.ManagedCertificate) error
	ListExpiringManagedCertificates(before time.Time) ([]*ct.ManagedCertificate, error)
	ListFailedManagedCertificates() ([]*ct.ManagedCertificate, error)
	ListPendingManagedCertificates() ([]*ct.ManagedCertificate, error)
}

// controllerClientWrapper wraps a controller.Client to implement ControllerClient
type controllerClientWrapper struct {
	client controller.Client
}

func (w *controllerClientWrapper) StreamManagedCertificates(since *time.Time, output chan *ct.ManagedCertificate) (stream.Stream, error) {
	return w.client.StreamManagedCertificates(since, output)
}

func (w *controllerClientWrapper) UpdateManagedCertificate(cert *ct.ManagedCertificate) error {
	return w.client.UpdateManagedCertificate(cert)
}

func (w *controllerClientWrapper) ListExpiringManagedCertificates(before time.Time) ([]*ct.ManagedCertificate, error) {
	return w.client.ListExpiringManagedCertificates(before)
}

func (w *controllerClientWrapper) ListFailedManagedCertificates() ([]*ct.ManagedCertificate, error) {
	return w.client.ListFailedManagedCertificates()
}

func (w *controllerClientWrapper) ListPendingManagedCertificates() ([]*ct.ManagedCertificate, error) {
	return w.client.ListPendingManagedCertificates()
}

// ACME manages ACME accounts and starts services for handling certificate issuance
type ACME struct {
	client *acmelib.Client
	log    log15.Logger
}

// New returns an ACME object that uses the given directoryURL
func New(directoryURL string, log log15.Logger, opts ...acmelib.OptionFunc) (*ACME, error) {
	if directoryURL == "" {
		directoryURL = DefaultDirectoryURL
	}
	client, err := acmelib.NewClient(directoryURL, opts...)
	if err != nil {
		return nil, fmt.Errorf("error initializing ACME client: %s", err)
	}
	return &ACME{
		client: &client,
		log:    log,
	}, nil
}

// ACMEAccount returns the given account's existing acme.Account
func (a *ACME) ACMEAccount(account *Account) (acmelib.Account, error) {
	privKey, err := account.PrivateKey()
	if err != nil {
		return acmelib.Account{}, err
	}
	return a.client.NewAccount(privKey, true, account.TermsOfServiceAgreed, account.Contacts...)
}

// CheckExistingAccount checks that the given ACME account exists
func (a *ACME) CheckExistingAccount(account *Account) error {
	_, err := a.ACMEAccount(account)
	if err != nil {
		return fmt.Errorf("error getting existing ACME account: %s", err)
	}
	return nil
}

// CreateAccount creates the given ACME account and generates a new key
func (a *ACME) CreateAccount(account *Account) error {
	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("error generating ACME account key: %s", err)
	}
	if _, err := a.client.NewAccount(privKey, false, account.TermsOfServiceAgreed, account.Contacts...); err != nil {
		return fmt.Errorf("error creating ACME account: %s", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		return fmt.Errorf("error encoding private key: %s", err)
	}
	account.Key = string(pem.EncodeToMemory(&pem.Block{
		Type:  "EC PRIVATE KEY",
		Bytes: keyDER,
	}))
	return nil
}

// Service orders certificates for pending managed certificates using the ACME protocol
type Service struct {
	client          *acmelib.Client
	account         acmelib.Account
	controller      ControllerClient
	responder       *Responder
	handling        map[string]struct{}
	handlingMtx     sync.Mutex
	failCount       map[string]int
	failCountMtx    sync.Mutex
	now             func() time.Time
	renewalInterval time.Duration
	handle          func(*ct.ManagedCertificate)
	stop            chan struct{}
	done            chan struct{}
	log             log15.Logger
}

// NewService returns a Service that uses the given account, controller client and responder
func (a *ACME) NewService(account *Account, controllerClient ControllerClient, responder *Responder) (*Service, error) {
	log := a.log.New("account", account.KeyID())
	log.Info("initializing ACME service")
	acmeAccount, err := a.ACMEAccount(account)
	if err != nil {
		log.Error("error initializing ACME service", "err", err)
		return nil, err
	}
	s := &Service{
		client:          a.client,
		account:         acmeAccount,
		controller:      controllerClient,
		responder:       responder,
		handling:        make(map[string]struct{}),
		failCount:       make(map[string]int),
		now:             time.Now,
		renewalInterval: DefaultRenewalInterval,
		stop:            make(chan struct{}),
		done:            make(chan struct{}),
		log:             log,
	}
	s.handle = s.handleCertificate
	return s, nil
}

// configPollInterval is how often to poll for ACME configuration changes
const configPollInterval = 10 * time.Second

// newControllerClient prefers ACME_TOKEN. When that token is set the cluster
// key is not used, even if CONTROLLER_KEY is also present. An empty token
// keeps the previous key lookup so a release that has not switched still runs.
func newControllerClient(meta map[string]string) (client controller.Client, err error) {
	if tok := strings.TrimSpace(os.Getenv("ACME_TOKEN")); tok != "" {
		client, err = controller.NewClientWithToken("", tok)
	} else {
		client, err = controller.NewClient("", controller.KeyFromEnvOrMeta(meta))
	}
	if err != nil {
		return nil, err
	}
	controller.MarkUnreadable(client) // see skipUnreadable
	return client, nil
}

// RunService runs an ACME service with configuration from the controller
func RunService(ctx context.Context) error {
	log := log15.New("component", "acme")

	// Initialize controller client.
	// Prefer CONTROLLER_KEY/AUTH_KEY from the process environment (SEC-028);
	// instance meta is only a mixed-version fallback. Create the client using
	// the discoverd DNS name (controller.discoverd) so that requests are
	// automatically routed to the current controller even if its overlay IP
	// changes after a daemon restart.
	log.Info("initializing controller client")
	var client controller.Client
	err := attempt.Strategy{
		Total: 2 * time.Minute,
		Delay: time.Second,
	}.Run(func() error {
		instances, err := discoverd.NewService("controller").Instances()
		if err != nil {
			return err
		}
		if len(instances) == 0 {
			return fmt.Errorf("no controller instances available")
		}
		inst := instances[0]
		client, err = newControllerClient(inst.Meta)
		return err
	})
	if err != nil {
		log.Error("error initializing controller client", "err", err)
		return err
	}

	// Start HTTP server for ACME challenge responses
	log.Info("initializing ACME responder")
	responder := NewResponder(log)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := ":" + port
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Error("error starting HTTP listener", "addr", addr, "err", err)
		return err
	}
	defer listener.Close()

	// Register with discoverd so the router can find us
	log.Info("registering with discoverd", "service", "acme-challenge", "addr", addr)
	hb, err := discoverd.AddServiceAndRegister("acme-challenge", addr)
	if err != nil {
		log.Error("error registering with discoverd", "err", err)
		return err
	}
	defer hb.Close()

	// Start HTTP server in a goroutine
	server := &http.Server{Handler: responder}
	go func() {
		log.Info("starting HTTP server for ACME challenges", "addr", addr)
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Error("HTTP server error", "err", err)
		}
	}()

	// Run the main service loop that polls for configuration
	runServiceLoop(ctx, client, responder, log)

	log.Info("shutting down HTTP server")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server.Shutdown(shutdownCtx)

	return nil
}

// runServiceLoop polls for ACME configuration and manages the ACME service lifecycle
func runServiceLoop(ctx context.Context, client controller.Client, responder *Responder, log log15.Logger) {
	var service *Service
	var currentKeyID string
	ticker := time.NewTicker(configPollInterval)
	defer ticker.Stop()

	// Check configuration immediately, then on each tick
	checkConfig := func() {
		config, err := client.GetACMEConfigInternal()
		if err != nil {
			log.Debug("error fetching ACME config", "err", err)
			return
		}

		account, err := NewAccountFromConfig(config)
		if err != nil {
			// ACME not configured or not enabled
			if service != nil {
				log.Info("ACME disabled, stopping service")
				service.Stop()
				service = nil
				currentKeyID = ""
			}
			return
		}

		// Check if configuration changed (different account key)
		keyID := account.KeyID()
		if service != nil && keyID == currentKeyID {
			// Check if the service has stopped unexpectedly
			if service.Stopped() {
				log.Warn("ACME service stopped unexpectedly, will restart")
				service = nil
				currentKeyID = ""
			} else {
				// No change and service is running
				return
			}
		}

		// Configuration changed - restart service
		if service != nil {
			log.Info("ACME configuration changed, restarting service")
			service.Stop()
		}

		directoryURL := config.DirectoryURL
		if directoryURL == "" {
			directoryURL = DefaultDirectoryURL
		}

		log.Info("initializing ACME client", "directory", directoryURL)
		acme, err := New(directoryURL, log)
		if err != nil {
			log.Error("error initializing ACME client", "err", err)
			return
		}

		log.Info("initializing ACME service")
		controllerWrapper := &controllerClientWrapper{client: client}
		service, err = acme.NewService(account, controllerWrapper, responder)
		if err != nil {
			log.Error("error initializing ACME service", "err", err)
			return
		}

		currentKeyID = keyID
		log.Info("starting ACME service", "key_id", keyID)
		go service.Run()
	}

	// Initial check
	log.Info("checking ACME configuration")
	checkConfig()
	if service == nil {
		log.Info("ACME not configured, running in standby mode - configure with 'flynn-host letsencrypt:configure'")
	}

	for {
		select {
		case <-ctx.Done():
			if service != nil {
				log.Info("stopping ACME service")
				service.Stop()
			}
			return
		case <-ticker.C:
			checkConfig()
		}
	}
}

// Run starts the service and handles pending managed certificates
func (s *Service) Run() {
	defer close(s.done)
	s.log.Info("starting ACME service - listening for managed certificates")

	certs := make(chan *ct.ManagedCertificate)
	stream, err := s.controller.StreamManagedCertificates(nil, certs)
	if err != nil {
		s.log.Error("error streaming managed certificates", "err", err)
		return
	}
	defer stream.Close()

	s.log.Info("streaming managed certificates started successfully")

	renewStop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.renewalLoop(renewStop)
	}()
	defer func() {
		close(renewStop)
		wg.Wait()
	}()

	for {
		select {
		case cert, ok := <-certs:
			if !ok {
				s.log.Error("certificate stream closed unexpectedly", "stream_err", stream.Err())
				return
			}
			if cert == nil {
				s.log.Debug("received nil certificate from stream")
				continue
			}
			s.log.Info("received certificate from stream", "domain", cert.Domain, "status", cert.Status, "id", cert.ID)
			s.dispatch(cert)
		case <-s.stop:
			s.log.Info("stopping ACME service")
			return
		}
	}
}

// skipUnreadable is true for a certificate whose stored key cannot be read. Each update sends the
// whole certificate, so one without the key would remove it.
func (s *Service) skipUnreadable(cert *ct.ManagedCertificate) bool {
	if cert.Unreadable == "" {
		return false
	}
	s.log.Error("skipping a certificate whose key cannot be read", "domain", cert.Domain, "id", cert.ID, "err", cert.Unreadable)
	return true
}

func (s *Service) dispatch(cert *ct.ManagedCertificate) {
	if s.skipUnreadable(cert) {
		return
	}
	if cert.Status != ct.ManagedCertificateStatusPending {
		s.log.Debug("skipping non-pending certificate", "domain", cert.Domain, "status", cert.Status)
		return
	}
	s.handlingMtx.Lock()
	if _, ok := s.handling[cert.Domain]; ok {
		s.handlingMtx.Unlock()
		s.log.Debug("already handling certificate", "domain", cert.Domain)
		return
	}
	s.handling[cert.Domain] = struct{}{}
	s.handlingMtx.Unlock()
	s.log.Info("starting certificate handling", "domain", cert.Domain)
	handle := s.handle
	if handle == nil {
		handle = s.handleCertificate
	}
	go func() {
		defer func() {
			s.handlingMtx.Lock()
			delete(s.handling, cert.Domain)
			s.handlingMtx.Unlock()
		}()
		handle(cert)
	}()
}

func (s *Service) failCert(cert *ct.ManagedCertificate, errType, detail string) {
	cert.Status = ct.ManagedCertificateStatusFailed
	cert.AddError(errType, detail)
	s.recordFailure(cert.ID)
	if err := s.controller.UpdateManagedCertificate(cert); err != nil {
		s.log.Error("error updating failed certificate", "domain", cert.Domain, "err", err)
	}
}

// Stop stops the service
func (s *Service) Stop() {
	close(s.stop)
	<-s.done
}

// Stopped returns true if the service has stopped
func (s *Service) Stopped() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// handleCertificate handles a pending managed certificate
func (s *Service) handleCertificate(cert *ct.ManagedCertificate) {
	log := s.log.New("domain", cert.Domain)
	log.Info("handling managed certificate")

	// Create a new order
	order, err := s.client.NewOrder(s.account, []acmelib.Identifier{{Type: "dns", Value: cert.Domain}})
	if err != nil {
		log.Error("error creating ACME order", "err", err)
		s.failCert(cert, "order_error", err.Error())
		return
	}
	cert.OrderURL = order.URL
	s.controller.UpdateManagedCertificate(cert)

	// Process authorizations
	for _, authURL := range order.Authorizations {
		auth, err := s.client.FetchAuthorization(s.account, authURL)
		if err != nil {
			log.Error("error fetching authorization", "err", err)
			s.failCert(cert, "auth_error", err.Error())
			return
		}

		// Find HTTP-01 challenge
		var challenge acmelib.Challenge
		for _, c := range auth.Challenges {
			if c.Type == acmelib.ChallengeTypeHTTP01 {
				challenge = c
				break
			}
		}
		if challenge.URL == "" {
			log.Error("no HTTP-01 challenge found")
			s.failCert(cert, "challenge_error", "no HTTP-01 challenge found")
			return
		}

		// Set up the challenge response using the key authorization from the challenge
		keyAuth := challenge.Token + "." + s.account.Thumbprint
		s.responder.SetChallenge(challenge.Token, keyAuth)
		defer s.responder.RemoveChallenge(challenge.Token)

		// Update the challenge
		if _, err := s.client.UpdateChallenge(s.account, challenge); err != nil {
			log.Error("error updating challenge", "err", err)
			s.failCert(cert, "challenge_error", err.Error())
			return
		}
	}

	// Wait for order to be ready
	order, err = s.waitForOrder(order)
	if err != nil {
		log.Error("error waiting for order", "err", err)
		s.failCert(cert, "order_error", err.Error())
		return
	}

	// Generate a new key and CSR
	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Error("error generating private key", "err", err)
		s.failCert(cert, "key_error", err.Error())
		return
	}
	csrTemplate := &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: cert.Domain},
		DNSNames: []string{cert.Domain},
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, csrTemplate, privKey)
	if err != nil {
		log.Error("error creating CSR", "err", err)
		s.failCert(cert, "csr_error", err.Error())
		return
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		log.Error("error parsing CSR", "err", err)
		s.failCert(cert, "csr_error", err.Error())
		return
	}

	// Finalize the order
	order, err = s.client.FinalizeOrder(s.account, order, csr)
	if err != nil {
		log.Error("error finalizing order", "err", err)
		s.failCert(cert, "finalize_error", err.Error())
		return
	}

	// Fetch the certificate
	certs, err := s.client.FetchCertificates(s.account, order.Certificate)
	if err != nil {
		log.Error("error fetching certificate", "err", err)
		s.failCert(cert, "fetch_error", err.Error())
		return
	}

	// Encode the private key
	keyDER, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		log.Error("error encoding private key", "err", err)
		s.failCert(cert, "key_error", err.Error())
		return
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "EC PRIVATE KEY",
		Bytes: keyDER,
	})

	// Build the PEM-encoded certificate chain
	var certPEM []byte
	for _, c := range certs {
		certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: c.Raw,
		})...)
	}

	// Set expiry from the leaf certificate
	if len(certs) > 0 {
		cert.ExpiresAt = &certs[0].NotAfter
	}

	// Update the managed certificate with the issued cert
	// The controller will also update the route's certificate automatically
	cert.Status = ct.ManagedCertificateStatusIssued
	cert.Cert = string(certPEM)
	cert.Key = string(keyPEM)
	cert.LastError = nil
	cert.LastErrorAt = nil
	s.clearFailures(cert.ID)
	if err := s.controller.UpdateManagedCertificate(cert); err != nil {
		log.Error("error updating managed certificate", "err", err)
		return
	}
	log.Info("certificate issued and route updated successfully")
}

// waitForOrder waits for an order to be ready
func (s *Service) waitForOrder(order acmelib.Order) (acmelib.Order, error) {
	strategy := attempt.Strategy{
		Total: 5 * time.Minute,
		Delay: 5 * time.Second,
	}
	var err error
	for a := strategy.Start(); a.Next(); {
		order, err = s.client.FetchOrder(s.account, order.URL)
		if err != nil {
			return order, err
		}
		if order.Status == "ready" || order.Status == "valid" {
			return order, nil
		}
		if order.Status == "invalid" {
			return order, fmt.Errorf("order is invalid")
		}
	}
	return order, fmt.Errorf("timed out waiting for order")
}

package data

import (
	"crypto/sha256"
	"crypto/tls"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	router "github.com/randy-girard/flynn/router/types"
)

type ManagedCertificateRepo struct {
	db   *postgres.DB
	mark bool
}

// MarkUnreadable is like RouteRepo.MarkUnreadable: a list has a certificate that cannot be read
// with Unreadable and no key.
func (r *ManagedCertificateRepo) MarkUnreadable() *ManagedCertificateRepo {
	return &ManagedCertificateRepo{db: r.db, mark: true}
}

func NewManagedCertificateRepo(db *postgres.DB) *ManagedCertificateRepo {
	return &ManagedCertificateRepo{db: db}
}

func (r *ManagedCertificateRepo) Add(cert *ct.ManagedCertificate) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	if cert.Status == "" {
		cert.Status = ct.ManagedCertificateStatusPending
	}
	err = tx.QueryRow("managed_certificate_insert",
		cert.Domain, cert.RouteID, cert.Status,
	).Scan(&cert.ID, &cert.CreatedAt, &cert.UpdatedAt)
	if err != nil {
		tx.Rollback()
		return err
	}

	if err := CreateEvent(tx, &ct.Event{
		ObjectID:   cert.ID,
		ObjectType: ct.EventTypeManagedCertificate,
		Op:         ct.EventOpCreate,
	}, cert); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (r *ManagedCertificateRepo) Get(id string) (*ct.ManagedCertificate, error) {
	return scanManagedCertificate(secretsOf(r.db), r.db.QueryRow("managed_certificate_select", id))
}

func (r *ManagedCertificateRepo) GetByDomain(domain string) (*ct.ManagedCertificate, error) {
	cert, err := scanManagedCertificate(secretsOf(r.db), r.db.QueryRow("managed_certificate_select_by_domain", domain))
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return cert, err
}

func (r *ManagedCertificateRepo) GetByRouteID(routeID string) (*ct.ManagedCertificate, error) {
	cert, err := scanManagedCertificate(secretsOf(r.db), r.db.QueryRow("managed_certificate_select_by_route_id", routeID))
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	return cert, err
}

func (r *ManagedCertificateRepo) List() ([]*ct.ManagedCertificate, error) {
	rows, err := r.db.Query("managed_certificate_list")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanManagedCertificates(newSecretReader(r.db, r.mark), rows)
}

// ListSince is the first list of the certificate stream, bounded on the server
// by streamListTimeout.
func (r *ManagedCertificateRepo) ListSince(since time.Time) ([]*ct.ManagedCertificate, error) {
	tx, err := beginBoundedRead(r.db, streamListTimeout)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("managed_certificate_list_since", since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanManagedCertificates(newSecretReader(r.db, r.mark), rows)
}

func (r *ManagedCertificateRepo) ListExpiring(before time.Time) ([]*ct.ManagedCertificate, error) {
	rows, err := r.db.Query("managed_certificate_list_expiring", before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanManagedCertificates(newSecretReader(r.db, r.mark), rows)
}

func (r *ManagedCertificateRepo) ListByStatus(status ct.ManagedCertificateStatus) ([]*ct.ManagedCertificate, error) {
	rows, err := r.db.Query("managed_certificate_list_by_status", string(status))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanManagedCertificates(newSecretReader(r.db, r.mark), rows)
}

func (r *ManagedCertificateRepo) ListFailed() ([]*ct.ManagedCertificate, error) {
	return r.ListByStatus(ct.ManagedCertificateStatusFailed)
}

func (r *ManagedCertificateRepo) Update(cert *ct.ManagedCertificate) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}

	var certSHA256 []byte
	if cert.Cert != "" {
		h := sha256.Sum256([]byte(cert.Cert))
		certSHA256 = h[:]
	}

	key, err := sealManagedKey(tx, cert)
	if err != nil {
		tx.Rollback()
		return err
	}
	err = tx.QueryRow("managed_certificate_update",
		cert.ID, cert.Status, cert.Cert, key, certSHA256,
		cert.ExpiresAt, cert.LastError, cert.LastErrorAt,
	).Scan(&cert.UpdatedAt)
	if err == pgx.ErrNoRows {
		tx.Rollback()
		return ErrNotFound
	}
	if err != nil {
		tx.Rollback()
		return err
	}

	// If the certificate was issued, update the route's certificate
	if cert.Status == ct.ManagedCertificateStatusIssued && cert.Cert != "" && cert.Key != "" && cert.RouteID != "" {
		if err := r.updateRouteCertificate(tx, cert); err != nil {
			tx.Rollback()
			return err
		}

		// Fetch the route with the newly-linked certificate and create an event
		route, err := scanHTTPRouteFromTx(tx, cert.RouteID)
		if err == pgx.ErrNoRows {
			route, err = scanTCPRouteFromTx(tx, cert.RouteID)
		}
		if err != nil {
			tx.Rollback()
			return err
		}

		// Create a route event so the router picks up the change
		if err := CreateEvent(tx, &ct.Event{
			ObjectID:   cert.RouteID,
			ObjectType: ct.EventTypeRoute,
			Op:         ct.EventOpUpdate,
		}, route); err != nil {
			tx.Rollback()
			return err
		}
	}

	if err := CreateEvent(tx, &ct.Event{
		ObjectID:   cert.ID,
		ObjectType: ct.EventTypeManagedCertificate,
		Op:         ct.EventOpUpdate,
	}, cert); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func sealManagedKey(tx *postgres.DBTx, cert *ct.ManagedCertificate) (string, error) {
	w, err := newSealer(tx)
	if err != nil {
		return "", err
	}
	return w.text(secretManagedKey, cert.ID, cert.Key)
}

// updateRouteCertificate adds the managed certificate to the route's certificate table
func (r *ManagedCertificateRepo) updateRouteCertificate(tx *postgres.DBTx, cert *ct.ManagedCertificate) error {
	// Validate the certificate
	if _, err := tls.X509KeyPair([]byte(cert.Cert), []byte(cert.Key)); err != nil {
		return err
	}

	certID, _, _, err := insertCertificate(tx, cert.Cert, cert.Key)
	if err != nil {
		return err
	}

	// Delete any existing route certificate mapping (HTTP or TCP).
	if err := tx.Exec("route_certificate_delete_by_route_id", cert.RouteID); err != nil {
		return err
	}
	if err := tx.Exec("tcp_route_certificate_delete_by_route_id", cert.RouteID); err != nil {
		return err
	}

	if _, err := scanHTTPRouteFromTx(tx, cert.RouteID); err == nil {
		return tx.Exec("route_certificate_insert", cert.RouteID, certID)
	} else if err != pgx.ErrNoRows {
		return err
	}
	return tx.Exec("tcp_route_certificate_insert", cert.RouteID, certID)
}

func scanTCPRouteFromTx(tx *postgres.DBTx, id string) (*router.Route, error) {
	return scanTCPRoute(secretsOf(tx), tx.QueryRow("tcp_route_select", id))
}

// scanHTTPRouteFromTx queries an HTTP route within a transaction
func scanHTTPRouteFromTx(tx *postgres.DBTx, id string) (*router.Route, error) {
	return scanHTTPRoute(secretsOf(tx), tx.QueryRow("http_route_select", id))
}

func (r *ManagedCertificateRepo) Delete(id string) error {
	return r.db.Exec("managed_certificate_delete", id)
}

func scanManagedCertificate(secrets secretReader, s postgres.Scanner) (*ct.ManagedCertificate, error) {
	var cert ct.ManagedCertificate
	var certSHA256 []byte
	// Use pointers for nullable string columns
	var certPEM, keyPEM *string
	err := s.Scan(
		&cert.ID, &cert.Domain, &cert.RouteID, &cert.Status,
		&certPEM, &keyPEM, &certSHA256, &cert.ExpiresAt,
		&cert.LastError, &cert.LastErrorAt, &cert.CreatedAt, &cert.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if certPEM != nil {
		cert.Cert = *certPEM
	}
	if keyPEM != nil {
		if cert.Key, err = secrets.openText(secretManagedKey, cert.ID, *keyPEM); err != nil {
			return nil, err
		}
		cert.Unreadable = secrets.unreadable()
	}
	return &cert, nil
}

func scanManagedCertificates(secrets secretReader, rows *pgx.Rows) ([]*ct.ManagedCertificate, error) {
	var certs []*ct.ManagedCertificate
	for rows.Next() {
		cert, err := scanManagedCertificate(secrets, rows)
		if err != nil {
			return nil, err
		}
		certs = append(certs, cert)
	}
	return certs, rows.Err()
}

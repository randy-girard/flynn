package data

import (
	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/tlscert"
)

type DomainMigrationRepo struct {
	db *postgres.DB
}

func NewDomainMigrationRepo(db *postgres.DB) *DomainMigrationRepo {
	return &DomainMigrationRepo{db: db}
}

func (repo *DomainMigrationRepo) Add(dm *ct.DomainMigration) error {
	tx, err := repo.db.Begin()
	if err != nil {
		return err
	}
	dm.ID = random.UUID() // the certificates are sealed for this row
	oldCert, cert, err := sealDomainCerts(tx, dm)
	if err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.QueryRow("domain_migration_insert", dm.ID, dm.OldDomain, dm.Domain, oldCert, cert).Scan(&dm.CreatedAt); err != nil {
		tx.Rollback()
		return err
	}
	if err := CreateEvent(tx, &ct.Event{
		ObjectID:   dm.ID,
		ObjectType: ct.EventTypeDomainMigration,
	}, ct.DomainMigrationEvent{
		DomainMigration: dm,
	}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func sealDomainCerts(tx *postgres.DBTx, dm *ct.DomainMigration) (oldCert, cert interface{}, err error) {
	w, err := newSealer(tx)
	if err != nil {
		return nil, nil, err
	}
	seal := func(col secretColumn, c *tlscert.Cert) (interface{}, error) {
		if c == nil {
			return nil, nil // NULL
		}
		return w.json(col, dm.ID, c)
	}
	if oldCert, err = seal(secretMigrationOldTLS, dm.OldTLSCert); err != nil {
		return nil, nil, err
	}
	cert, err = seal(secretMigrationTLS, dm.TLSCert)
	return oldCert, cert, err
}

func (repo *DomainMigrationRepo) Get(id string) (*ct.DomainMigration, error) {
	dm := &ct.DomainMigration{ID: id}
	var oldCert, cert []byte
	err := repo.db.QueryRow("SELECT old_domain, domain, old_tls_cert, tls_cert, created_at, finished_at FROM domain_migrations WHERE migration_id = $1", id).Scan(
		&dm.OldDomain, &dm.Domain, &oldCert, &cert, &dm.CreatedAt, &dm.FinishedAt)
	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	secrets := secretsOf(repo.db)
	if err := secrets.openJSON(secretMigrationOldTLS, id, oldCert, &dm.OldTLSCert); err != nil {
		return nil, err
	}
	if err := secrets.openJSON(secretMigrationTLS, id, cert, &dm.TLSCert); err != nil {
		return nil, err
	}
	return dm, nil
}

// SetTLSCert stores dm.TLSCert.
func (repo *DomainMigrationRepo) SetTLSCert(dm *ct.DomainMigration) error {
	tx, err := repo.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, cert, err := sealDomainCerts(tx, dm)
	if err != nil {
		return err
	}
	if err := tx.Exec("UPDATE domain_migrations SET tls_cert = $1 WHERE migration_id = $2", cert, dm.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// Finish notes that the migration is done.
func (repo *DomainMigrationRepo) Finish(dm *ct.DomainMigration) error {
	return repo.db.QueryRow("UPDATE domain_migrations SET finished_at = now() WHERE migration_id = $1 RETURNING finished_at", dm.ID).Scan(&dm.FinishedAt)
}

package data

import (
	"errors"
	"fmt"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/pgappliance"
	"github.com/randy-girard/flynn/pkg/postgres"
)

type ProviderRepo struct {
	db *postgres.DB
}

func NewProviderRepo(db *postgres.DB) *ProviderRepo {
	return &ProviderRepo{db}
}

func (r *ProviderRepo) Add(data interface{}) error {
	p := data.(*ct.Provider)
	if p.Name == "" {
		return errors.New("controller: name must not be blank")
	}
	if p.URL == "" {
		return errors.New("controller: url must not be blank")
	}
	// TODO: validate url
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	err = tx.QueryRow("provider_insert", p.Name, p.URL, p.TenantSafe).Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		tx.Rollback()
		return err
	}
	if err := CreateEvent(tx.Exec, &ct.Event{
		ObjectID:   p.ID,
		ObjectType: ct.EventTypeProvider,
	}, p); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func scanProvider(s postgres.Scanner) (*ct.Provider, error) {
	p := &ct.Provider{}
	err := s.Scan(&p.ID, &p.Name, &p.URL, &p.TenantSafe, &p.CreatedAt, &p.UpdatedAt)
	if err == pgx.ErrNoRows {
		err = ErrNotFound
	}
	return p, err
}

func (r *ProviderRepo) Get(id string) (interface{}, error) {
	var row postgres.Scanner
	if idPattern.MatchString(id) {
		row = r.db.QueryRow("provider_select_by_name_or_id", id, id)
	} else {
		row = r.db.QueryRow("provider_select_by_name", id)
	}
	return scanProvider(row)
}

func (r *ProviderRepo) List() (interface{}, error) {
	rows, err := r.db.Query("provider_list")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var providers []*ct.Provider
	for rows.Next() {
		provider, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
	}
	return providers, rows.Err()
}

// Update changes tenant_safe and the URL of the provider with this id or name.
// What is nil stays. Plugin install and update call it so a provider row follows
// the plugin manifest after it was first created.
func (r *ProviderRepo) Update(id string, tenantSafe *bool, url *string) (*ct.Provider, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := r.lock(tx, id)
	if err != nil {
		return nil, err
	}
	if url != nil && *url != p.URL && (pgappliance.IsPlatformApplianceURL(p.URL) || pgappliance.IsPlatformApplianceURL(*url)) {
		return nil, ct.ValidationError{Field: "url", Message: "is that of the platform database, which no plugin can have or replace"}
	}
	p, err = scanProvider(tx.QueryRow("provider_update", p.ID, tenantSafe, url))
	if err != nil {
		if url != nil && postgres.IsUniquenessError(err, "providers_url_key") {
			return nil, ct.ValidationError{Field: "url", Message: fmt.Sprintf("%q belongs to another provider", *url)}
		}
		return nil, err
	}
	if err := CreateEvent(tx.Exec, &ct.Event{
		ObjectID:   p.ID,
		ObjectType: ct.EventTypeProvider,
	}, p); err != nil {
		return nil, err
	}
	return p, tx.Commit()
}

// Remove deletes the provider with this id or name (NEW-191). It stays while a
// resource of it exists, or an app has one. The row is only marked, because the
// backups of a deleted resource go by the name of its provider.
func (r *ProviderRepo) Remove(id string) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := r.lock(tx, id)
	if err != nil {
		return err
	}
	if pgappliance.IsPlatformApplianceURL(p.URL) {
		return ct.ValidationError{Message: fmt.Sprintf("%s is the provider of the platform database", p.Name)}
	}
	var n int
	if err := tx.QueryRow("provider_count_resources", p.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return httphelper.JSONError{Code: httphelper.ConflictErrorCode, Message: fmt.Sprintf("provider %s still has %d resource(s)", p.Name, n)}
	}
	if err := tx.Exec("provider_delete", p.ID); err != nil {
		return err
	}
	if err := CreateEvent(tx.Exec, &ct.Event{
		ObjectID:   p.ID,
		ObjectType: ct.EventTypeProviderDeletion,
	}, p); err != nil {
		return err
	}
	return tx.Commit()
}

// lock reads the provider with this id or name. A new resource of it waits for tx
// (holdProvider), and tx for one that is being added.
func (r *ProviderRepo) lock(tx *postgres.DBTx, id string) (*ct.Provider, error) {
	if !idPattern.MatchString(id) {
		return scanProvider(tx.QueryRow("provider_select_by_name_for_update", id))
	}
	return scanProvider(tx.QueryRow("provider_select_by_name_or_id_for_update", id, id))
}

// holdProvider keeps the provider from being deleted until tx ends. A foreign key
// alone also takes a provider that is deleted.
func holdProvider(tx *postgres.DBTx, id string) error {
	err := tx.QueryRow("provider_hold", id).Scan(new(string))
	if err == pgx.ErrNoRows {
		return ErrNotFound
	}
	return err
}

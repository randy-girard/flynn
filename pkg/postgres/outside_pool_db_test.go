package postgres

import (
	"testing"
	"time"

	"github.com/jackc/pgx"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// Whoever reads rows has a connection of the pool. A query that it needs in the middle of them
// may not wait for another one: all the others can be in the same place.
func TestQueryOutsidePoolNeedsNoConnectionOfThePool(t *testing.T) {
	const dbname = "pkg_postgres_outside_pool_test"
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams = sessionSettings(&Conf{AppName: "the-app"})
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg, MaxConnections: 1, AcquireTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	db := &DB{ConnPool: pool, connConfig: &cfg}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if tx.DB() != db {
		t.Error("the transaction does not know its database")
	}
	var name string
	if err := db.QueryOutsidePool("SHOW application_name", func(rows *pgx.Rows) error { return rows.Scan(&name) }); err != nil {
		t.Fatal(err)
	}
	if name != "the-app" {
		t.Errorf("application_name is %q", name)
	}
	if err := db.QueryOutsidePool("SELECT 1/0", func(*pgx.Rows) error { return nil }); err == nil {
		t.Error("no error of a query that fails")
	}
	var n int
	if err := tx.QueryRow("SELECT count(*)::int FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()").Scan(&n); err != nil {
		t.Fatal(err)
	}
	for i := 0; n > 0 && i < 40; i++ {
		time.Sleep(50 * time.Millisecond)
		if err := tx.QueryRow("SELECT count(*)::int FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()").Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	if n != 0 {
		t.Errorf("%d connections are left open", n)
	}
}

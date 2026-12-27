package postgres

import (
	"testing"
	"time"

	"github.com/jackc/pgx"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// CORE-22-F2: a transaction that nobody ends holds its connection and its locks for ever.
// Postgres ends the session of one that does nothing for Conf.IdleTxTimeout.
func TestAForgottenTransactionEnds(t *testing.T) {
	const dbname = "pkg_postgres_idle_tx_test"
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		t.Fatal(err)
	}
	connect := func(conf *Conf) *pgx.Conn {
		t.Helper()
		cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
		if err != nil {
			t.Fatal(err)
		}
		cfg.RuntimeParams = sessionSettings(conf)
		conn, err := pgx.Connect(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	setting := func(conn *pgx.Conn) (s string) {
		t.Helper()
		if err := conn.QueryRow("SHOW idle_in_transaction_session_timeout").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := setting(connect(&Conf{})); s != "0" {
		t.Errorf("a service that asks for no limit has %s", s)
	}
	if s := setting(connect(&Conf{IdleTxTimeout: 5 * time.Minute})); s != "5min" {
		t.Errorf("the limit is %s, want 5min", s)
	}

	forgotten := connect(&Conf{IdleTxTimeout: 300 * time.Millisecond})
	if _, err := forgotten.Exec("CREATE TABLE t (id int)"); err != nil {
		t.Fatal(err)
	}
	if _, err := forgotten.Exec("BEGIN; LOCK TABLE t"); err != nil {
		t.Fatal(err)
	}
	other := connect(&Conf{})
	if _, err := other.Exec("SET lock_timeout = '5s'"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec("INSERT INTO t VALUES (1)"); err != nil {
		t.Fatalf("the lock of the forgotten transaction is still held: %s", err)
	}

	// A statement that runs longer than the limit is not idle.
	busy := connect(&Conf{IdleTxTimeout: 300 * time.Millisecond})
	for _, q := range []string{"BEGIN", "SELECT pg_sleep(1)", "COMMIT"} {
		if _, err := busy.Exec(q); err != nil {
			t.Fatalf("%s: %s", q, err)
		}
	}
}

package pgtestutils

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx"
)

// CORE-116: the tests of two packages start at the same time on a new server, and each creates
// the role. The second one waits for the first, and then the role is there.
func TestTwoPackagesCreateTheRoleAtTheSameTime(t *testing.T) {
	if err := SetupPostgres("pgtestutils_role"); err != nil {
		t.Skipf("no Postgres: %v", err)
	}
	cc, err := ConnConfigForDatabase("pgtestutils_role")
	if err != nil {
		t.Fatal(err)
	}
	connect := func() *pgx.Conn {
		c, err := pgx.Connect(cc)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	role := fmt.Sprintf("pgtestutils_%d", os.Getpid())
	first, second, admin := connect(), connect(), connect()
	defer admin.Close()
	defer second.Close()
	defer first.Close()
	defer admin.Exec("DROP ROLE IF EXISTS " + role)
	tx, err := first.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(createRole(role)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := second.Exec(createRole(role))
		done <- err
	}()
	for i, waiting := 0, 0; waiting == 0; i++ {
		if err := admin.QueryRow(LockWaiters).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if i > 500 {
			t.Fatal("the second one does not wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Errorf("the second one: %v", err)
	}
	// And when it is there from the start.
	if _, err := second.Exec(createRole(role)); err != nil {
		t.Errorf("a third one: %v", err)
	}
	var super bool
	if err := admin.QueryRow("SELECT rolsuper AND rolcanlogin FROM pg_roles WHERE rolname = $1", role).Scan(&super); err != nil || !super {
		t.Errorf("the role: %v, %v", super, err)
	}
}

package data

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestFinishOneDomainMigration(t *testing.T) {
	repo := NewDomainMigrationRepo(smallPoolDB(t, "controllertest_domain_finish"))
	var all [3]*ct.DomainMigration
	for i := range all {
		all[i] = &ct.DomainMigration{OldDomain: "old.example.com", Domain: "new.example.com"}
		must(t, repo.Add(all[i]))
	}
	must(t, repo.Finish(all[1]))
	if all[1].FinishedAt == nil {
		t.Error("the time is not in the migration")
	}
	for i, dm := range all {
		stored, err := repo.Get(dm.ID)
		must(t, err)
		if finished := stored.FinishedAt != nil; finished != (i == 1) {
			t.Errorf("migration %d is finished: %v", i, finished)
		}
	}
}

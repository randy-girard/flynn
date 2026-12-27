package data

import "testing"

// Migrate runs what is above the last number that it ran, so of two branches with the same
// next number one is never run.
func TestEachMigrationHasTheNextNumber(t *testing.T) {
	for i, m := range (*migrations)[1:] {
		if before := (*migrations)[i].ID; m.ID <= before {
			t.Errorf("migration %d comes after %d", m.ID, before)
		}
	}
}

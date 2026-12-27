//go:build !race

// -race turns on checkptr, which stops the old boltdb.

package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"

	oldbolt "github.com/boltdb/bolt"
	bolt "go.etcd.io/bbolt"
)

// CORE-25-F1-F3-F4-F1-F3: an update reads the state files that boltdb wrote, and after a
// rollback boltdb reads what bbolt wrote.
func TestStateFilesOfBothBolts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.bolt")
	bucket, value := []byte("jobs"), bytes.Repeat([]byte("x"), 3000)
	key := func(who string, i int) []byte { return []byte(fmt.Sprintf("%s-%04d", who, i)) }

	oldRound := func(who string, want ...string) {
		t.Helper()
		db, err := oldbolt.Open(path, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.Update(func(tx *oldbolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists(bucket)
			for i := 0; i < 300 && err == nil; i++ {
				err = b.Put(key(who, i), value)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(func(tx *oldbolt.Tx) error {
			for _, w := range want {
				for i := 0; i < 300; i++ {
					if !bytes.Equal(tx.Bucket(bucket).Get(key(w, i)), value) {
						return fmt.Errorf("%s of %s is not there", key(w, i), w)
					}
				}
			}
			for err := range tx.Check() {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	newRound := func(who string, want ...string) {
		t.Helper()
		db, err := bolt.Open(path, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists(bucket)
			for i := 0; i < 300 && err == nil; i++ {
				err = b.Put(key(who, i), value)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(func(tx *bolt.Tx) error {
			for _, w := range want {
				for i := 0; i < 300; i++ {
					if !bytes.Equal(tx.Bucket(bucket).Get(key(w, i)), value) {
						return fmt.Errorf("%s of %s is not there", key(w, i), w)
					}
				}
			}
			for err := range tx.Check() {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	oldRound("before")
	newRound("update", "before")
	oldRound("rollback", "before", "update")
	newRound("again", "before", "update", "rollback")
}

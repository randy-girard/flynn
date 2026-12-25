package main

import (
	"fmt"
	"log"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	docopt "github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/blobstore/data"
	"github.com/randy-girard/flynn/pkg/postgres"
)

func init() {
	register("cleanup", runCleanup, `
usage: flynn-blobstore cleanup [-c <concurrency>]

Delete the backend objects of files that were deleted or overwritten but are
still listed (rows with deleted_at set on a non-postgres backend). The server
does the same every 10 minutes for the backends that are configured. Exits
non-zero when any object could not be deleted, including objects whose backend
is not configured in this release.

Options:
     -c, --concurrency=<concurrency>  number of parallel file deletions to run at a time. [default: 4]
`)
}

// cleanupRepo is the part of data.FileRepo that cleanup uses.
type cleanupRepo interface {
	ListDeletedFilesForCleanup() ([]data.BackendFile, error)
	PurgeDeleted(id string) error
}

// cleanupOpen connects to the database and builds the file repo. It is a
// variable so tests can inject a fake repo.
var cleanupOpen = func() (*postgres.DB, cleanupRepo, error) {
	db := postgres.Wait(nil, nil)
	repo, err := data.NewFileRepoFromEnv(db)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return db, repo, nil
}

func runCleanup(args *docopt.Args) error {
	concurrency, err := strconv.Atoi(args.String["--concurrency"])
	if err != nil {
		return err
	}
	if concurrency < 1 {
		concurrency = 4
	}

	db, repo, err := cleanupOpen()
	if err != nil {
		return err
	}
	if db != nil {
		defer db.Close()
	}

	files, err := repo.ListDeletedFilesForCleanup()
	if err != nil {
		return fmt.Errorf("listing deleted files: %s", err)
	}
	if failed := deleteObjects(repo, files, concurrency); failed > 0 {
		return fmt.Errorf("%d of %d files were not deleted from their backend", failed, len(files))
	}

	log.Printf("Done, deleted %d files.", len(files))
	return nil
}

// deleteObjects deletes the backend objects of deleted files and then their
// rows, and returns how many it could not.
func deleteObjects(repo cleanupRepo, files []data.BackendFile, concurrency int) int {
	var wg sync.WaitGroup
	tokens := make(chan struct{}, concurrency)
	var failed int64
	for i, f := range files {
		if f.Backend == nil {
			// the object is still in a backend this release cannot reach
			log.Printf("[%d/%d] Skipping %s (%s) because backend is not configured", i+1, len(files), f.FileInfo.Name, f.ID)
			atomic.AddInt64(&failed, 1)
			continue
		}
		tokens <- struct{}{}
		wg.Add(1)
		go func(f data.BackendFile) {
			defer wg.Done()
			defer func() { <-tokens }()
			if err := f.Backend.Delete(nil, f.FileInfo); err != nil {
				log.Printf("[%d/%d] Error deleting %s (%s) from backend %s: %s", i+1, len(files), f.FileInfo.Name, f.ID, f.Backend.Name(), err)
				atomic.AddInt64(&failed, 1)
				return
			}
			// the object is gone; drop its row so the next run skips it
			if err := repo.PurgeDeleted(f.ID); err != nil {
				log.Printf("[%d/%d] Deleted %s (%s) from backend %s but could not remove its row: %s", i+1, len(files), f.FileInfo.Name, f.ID, f.Backend.Name(), err)
				atomic.AddInt64(&failed, 1)
				return
			}
			log.Printf("[%d/%d] Successfully deleted %s (%s) from backend %s", i+1, len(files), f.FileInfo.Name, f.ID, f.Backend.Name())
		}(f)
	}
	wg.Wait()
	return int(failed)
}

// sweepLeftObjects runs the cleanup now and then in the server. A DELETE
// marks the rows first, so when the object storage does not answer, a second
// DELETE finds no file and only the row still names the object. Every
// instance sweeps; deleting an object twice is not an error.
func sweepLeftObjects(repo cleanupRepo) {
	for {
		if deleted, failed, err := deleteLeftObjects(repo); err != nil {
			log.Printf("Error listing deleted files: %s", err)
		} else if deleted+failed > 0 {
			log.Printf("Deleted the backend objects of %d deleted files; %d are left for the next sweep", deleted, failed)
		}
		time.Sleep(sweepInterval)
	}
}

// deleteLeftObjects is one sweep. It passes over the files of a backend that
// is not configured: the cleanup command reports those.
func deleteLeftObjects(repo cleanupRepo) (deleted, failed int, err error) {
	files, err := repo.ListDeletedFilesForCleanup()
	if err != nil {
		return 0, 0, err
	}
	files = slices.DeleteFunc(files, func(f data.BackendFile) bool { return f.Backend == nil })
	failed = deleteObjects(repo, files, 4)
	return len(files) - failed, failed, nil
}

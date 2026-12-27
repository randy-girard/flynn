package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	docopt "github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/blobstore/backend"
	"github.com/randy-girard/flynn/blobstore/data"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
	"github.com/randy-girard/flynn/pkg/callergrants"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/pkg/uploadlimit"
	"github.com/randy-girard/flynn/pkg/version"
)

func errorResponse(w http.ResponseWriter, err error) {
	if err == backend.ErrNotFound {
		http.Error(w, "NotFound", 404)
		return
	}
	log.Println("error:", err)
	http.Error(w, "Internal Server Error", 500)
}

func handler(r *data.FileRepo, lim putLimits) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		path := path.Clean(req.URL.Path)

		if path == "/" {
			if req.Method == "HEAD" {
				return
			} else if req.Method != "GET" {
				w.WriteHeader(404)
				return
			}
			paths, err := r.List(req.URL.Query().Get("dir"))
			if err != nil && err != backend.ErrNotFound {
				errorResponse(w, err)
				return
			}
			if paths == nil {
				paths = []string{}
			}
			sort.Strings(paths)
			w.WriteHeader(200)
			json.NewEncoder(w).Encode(paths)
			return
		}

		switch req.Method {
		case "HEAD", "GET":
			file, err := r.Get(path, req.Method == "GET")
			if err != nil {
				errorResponse(w, err)
				return
			}
			if file.FileStream != nil {
				defer file.Close()
			}
			if r, ok := file.FileStream.(backend.Redirector); ok && req.Method == "GET" {
				http.Redirect(w, req, r.RedirectURL(), http.StatusFound)
				return
			}
			w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
			w.Header().Set("Content-Type", file.Type)
			w.Header().Set("Etag", fmt.Sprintf(`"%s"`, file.ETag))
			out := w
			var idle *idleWriter
			if lim.downloadIdleTimeout > 0 && req.Method == "GET" {
				limitUnsent(req)
				idle = newIdleWriter(w, lim.downloadIdleTimeout)
				out = idle
			}
			src := &readErrors{ReadSeeker: file}
			http.ServeContent(out, req, path, file.ModTime, src)
			if idle != nil && idle.done() {
				log.Printf("GET %s: the client took no data for %s after %d bytes, the download was cut off", path, lim.downloadIdleTimeout, idle.written)
			}
			if err := src.failed(); err != nil {
				// the status line said 200 long ago; say why the body is short
				log.Printf("GET %s: reading the object failed mid-download, the client got a short body: %s", path, err)
			}
		case "PUT":
			var err error
			if src := req.Header.Get("Blobstore-Copy-From"); src != "" {
				err = r.Copy(path, src)
			} else {
				var offset int64
				if s := req.Header.Get("Blobstore-Offset"); s != "" {
					offset, err = strconv.ParseInt(s, 10, 64)
					if err != nil {
						errorResponse(w, err)
						return
					}
				}
				var idle *uploadlimit.IdleBody
				if lim.idleTimeout > 0 {
					idle = uploadlimit.NewIdleBody(w, req.Body, lim.idleTimeout)
					req.Body = idle
				}
				var handled bool
				handled, err = lim.limitPut(w, req, path, offset, func(body io.Reader) error {
					return r.Put(path, body, offset, req.Header.Get("Content-Type"))
				})
				if idle != nil {
					idle.Done()
					if idle.TimedOut() {
						// nothing was stored; an overwritten object is intact
						log.Printf("PUT %s: %s (%s), the upload was discarded", path, errBodyIdle, lim.idleTimeout)
						w.Header().Set("Connection", "close")
						http.Error(w, fmt.Sprintf("%s (%s)", errBodyIdle, lim.idleTimeout), http.StatusRequestTimeout)
						return
					}
				}
				if handled {
					return
				}
			}
			if err != nil {
				errorResponse(w, err)
				return
			}
			// an overwrite leaves the replaced object for the sweep
			lim.objectDeleted()
			w.WriteHeader(200)
		case "DELETE":
			var err error
			if s := req.Header.Get("Blobstore-Min-Age"); s != "" {
				// only a layer that nobody stored or reused for this long (EDGE-90)
				age, perr := time.ParseDuration(s)
				if perr != nil || age <= 0 || !data.IsLayerObject(path) {
					http.Error(w, "Blobstore-Min-Age needs a positive duration and the path of an image layer", http.StatusBadRequest)
					return
				}
				err = r.DeleteLayer(path, age)
			} else {
				err = r.Delete(path)
			}
			if err == data.ErrLayerInUse {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			if err != nil {
				errorResponse(w, err)
				return
			}
			lim.objectDeleted()
			w.WriteHeader(200)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}

// repoExists reports whether the repo holds a live object at name.
func repoExists(r *data.FileRepo) func(string) (bool, error) {
	return func(name string) (bool, error) {
		_, err := r.Get(name, false)
		if err == backend.ErrNotFound {
			return false, nil
		}
		return err == nil, err
	}
}

func main() {
	defer shutdown.Exit()

	usage := `
usage: flynn-blobstore <command> [<args>...]

Commands:
        help        show usage for a specific command
        cleanup     delete file blobs from default backend 
        cleanup-layers  delete Docker image layers no artifact uses
        migrate     move file blobs from default backend to a different backend
        server      run blobstore HTTP server

See 'flynn-blobstore help <command>' for more information on a specific command.
`[1:]
	args, _ := docopt.Parse(usage, nil, true, version.String(), true)

	cmd := args.String["<command>"]
	cmdArgs := args.All["<args>"].([]string)

	if cmd == "help" {
		if len(cmdArgs) == 0 { // `flynn-blobstore help`
			fmt.Println(usage)
			return
		} else { // `flynn-blobstore help <command>`
			cmd = cmdArgs[0]
			cmdArgs = []string{"--help"}
		}
	}

	if err := runCommand(cmd, cmdArgs); err != nil {
		log.Println(err)
		shutdown.ExitWithCode(1)
	}
}

func runServer(_ *docopt.Args) error {
	addr := ":" + os.Getenv("PORT")

	db := postgres.Wait(nil, nil)
	if err := dbMigrations.Migrate(db); err != nil {
		return fmt.Errorf("error running DB migrations: %s", err)
	}

	mux := http.NewServeMux()

	repo, err := data.NewFileRepoFromEnv(db)
	if err != nil {
		return err
	}

	hb, err := discoverd.AddServiceAndRegister("blobstore", addr)
	if err != nil {
		return err
	}
	shutdown.BeforeExit(func() { hb.Close() })

	log.Println("Blobstore serving files on " + addr)

	keys := blobstoreauth.EnvKeys()
	if len(keys) == 0 {
		if k := blobstoreauth.ClusterKey(); k != "" {
			keys = []string{k}
		}
	}
	lim, err := putLimitsFromEnv(repo)
	if err != nil {
		return err
	}
	if lim.idleTimeout, err = uploadIdleTimeoutFromEnv(); err != nil {
		return err
	}
	if lim.downloadIdleTimeout, err = downloadIdleTimeoutFromEnv(); err != nil {
		return err
	}
	deletedGrace, err := deletedObjectGraceFromEnv()
	if err != nil {
		return err
	}
	log.Printf("PUT limits: MAX_OBJECT_SIZE=%d APP_QUOTA=%d (0 is unlimited) UPLOAD_IDLE_TIMEOUT=%s (0s is off)", lim.maxObject, lim.appQuota, lim.idleTimeout)
	log.Printf("GET limits: DOWNLOAD_IDLE_TIMEOUT=%s (0s is off); deleted objects are unlinked after DELETED_OBJECT_GRACE=%s", lim.downloadIdleTimeout, deletedGrace)
	go sweepUploads(repo)
	go sweepLeftObjects(repo)
	lim.deleted = make(chan struct{}, 1)
	go trimDeletedObjectsLoop(repo, lim.appQuota, lim.deleted)
	go sweepDeletedObjects(repo, deletedGrace, lim.appQuota)
	gcInterval, gcGrace, err := layerGCFromEnv()
	if err != nil {
		return err
	}
	if gcInterval > 0 {
		log.Printf("layer GC: every LAYER_GC_INTERVAL=%s, LAYER_GC_GRACE=%s", gcInterval, gcGrace)
		go sweepLayers(repo, gcInterval, gcGrace)
	} else {
		log.Printf("layer GC: off (set LAYER_GC_INTERVAL to run it in the server; flynn-blobstore cleanup-layers runs it once)")
	}
	mux.Handle("/", protect(handler(repo, lim), keys, clusterAuthorizer(keys), callergrants.FromEnv(), repoExists(repo)))
	mux.Handle(status.Path, status.Handler(func() status.Status {
		if err := db.Exec("SELECT 1"); err != nil {
			return status.Unhealthy
		}
		return status.Healthy
	}))

	return newServer(addr, mux).ListenAndServe()
}

// sweepDeletedObjects unlinks the large objects of rows deleted more than
// grace ago, now and then, and keeps what is waiting for that to maxKept
// bytes (0 is no cap). Every instance sweeps.
func sweepDeletedObjects(repo *data.FileRepo, grace time.Duration, maxKept int64) {
	for {
		if n, err := repo.SweepDeletedObjects(grace); err != nil {
			log.Printf("Error unlinking the large objects of deleted files (%d unlinked): %s", n, err)
		} else if n > 0 {
			log.Printf("Unlinked the large objects of %d deleted files", n)
		}
		trimDeletedObjects(repo, maxKept)
		time.Sleep(sweepInterval)
	}
}

// trimDeletedObjectsLoop trims after a PUT or DELETE said that an object
// was deleted or replaced. It runs outside the request, one trim at a time
// in this instance.
func trimDeletedObjectsLoop(repo *data.FileRepo, maxKept int64, deleted <-chan struct{}) {
	for range deleted {
		trimDeletedObjects(repo, maxKept)
	}
}

// readErrors remembers the first error, other than the end of the object
// or a close by the handler, that reading a download's object returned.
type readErrors struct {
	io.ReadSeeker
	mu  sync.Mutex
	err error
}

func (r *readErrors) Read(p []byte) (int, error) {
	n, err := r.ReadSeeker.Read(p)
	if err != nil && err != io.EOF && err != backend.ErrStreamClosed {
		r.mu.Lock()
		if r.err == nil {
			r.err = err
		}
		r.mu.Unlock()
	}
	return n, err
}

func (r *readErrors) failed() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// trimDeletedObjects unlinks the oldest deleted objects before their grace
// when more than maxKept bytes of them are waiting (0 is no cap).
func trimDeletedObjects(repo *data.FileRepo, maxKept int64) {
	if maxKept <= 0 {
		return
	}
	if n, err := repo.TrimDeletedObjects(maxKept); err != nil {
		log.Printf("Error unlinking deleted objects over the cap of %d bytes (%d unlinked): %s", maxKept, n, err)
	} else if n > 0 {
		log.Printf("More than %d bytes of deleted objects were waiting for DELETED_OBJECT_GRACE; unlinked the oldest %d early", maxKept, n)
	}
}

// sweepUploads deletes the objects of abandoned uploads now and then. Every
// instance sweeps; an upload is removed by one of them.
func sweepUploads(repo *data.FileRepo) {
	for {
		if n, err := repo.SweepUploads(abandonedUploadAge); err != nil {
			log.Printf("Error sweeping abandoned uploads (%d removed): %s", n, err)
		} else if n > 0 {
			log.Printf("Removed %d abandoned uploads", n)
		}
		time.Sleep(sweepInterval)
	}
}

var dbMigrations = postgres.NewMigrations()

func init() {
	dbMigrations.Add(1,
		`CREATE TABLE files (
	file_id oid PRIMARY KEY DEFAULT lo_create(0),
	name text UNIQUE NOT NULL,
	size bigint,
	type text,
	digest text,
	created_at timestamp with time zone NOT NULL DEFAULT current_timestamp
)`,
		`CREATE FUNCTION delete_file() RETURNS TRIGGER AS $$
    BEGIN
        PERFORM lo_unlink(OLD.file_id);
        RETURN NULL;
    END;
$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER delete_file
    AFTER DELETE ON files
    FOR EACH ROW EXECUTE PROCEDURE delete_file()`,
	)
	dbMigrations.Add(2,
		`CREATE EXTENSION IF NOT EXISTS "uuid-ossp"`,
		`CREATE TABLE new_files (
  file_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
  file_oid oid,
  external_id uuid,
  backend text NOT NULL,
  name text NOT NULL,
  type text NOT NULL,
  size bigint,
  sha512 bytea,
  sha512_state bytea,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  deleted_at timestamptz
)`,
		`INSERT INTO new_files (file_oid, backend, name, size, type, sha512, created_at, updated_at)
			SELECT file_id, 'postgres', name, size, type, decode(digest, 'hex'), created_at, created_at FROM files`,
		`DROP TABLE files`,
		`DROP FUNCTION delete_file()`,
		`ALTER TABLE new_files RENAME TO files`,
		`CREATE UNIQUE INDEX ON files (name) WHERE deleted_at IS NULL`,
		`CREATE INDEX ON files (file_oid)`,
		`CREATE FUNCTION delete_file() RETURNS TRIGGER AS $$
			BEGIN
				IF NEW.deleted_at IS NOT NULL AND NEW.file_oid IS NOT NULL THEN
					PERFORM lo_unlink(OLD.file_oid);
					NEW.file_oid := NULL;
				END IF;
				RETURN NEW;
			END;
		$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER delete_file BEFORE UPDATE OF deleted_at ON files FOR EACH ROW EXECUTE PROCEDURE delete_file()`,
	)
	// EDGE-33: an upload writes its object before any files row names it.
	// The object is recorded here until the upload commits or fails, so
	// one whose client or blobstore instance went away is deleted by the
	// sweep instead of being left in Postgres or the bucket.
	dbMigrations.Add(3,
		`CREATE TABLE uploads (
  upload_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(),
  name text NOT NULL,
  backend text NOT NULL,
  file_oid oid,
  external_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
)`,
		`CREATE INDEX ON uploads (updated_at)`,
	)

	// EDGE-71: a download reads its large object without a transaction, so
	// the object of a replaced or deleted row can no longer be unlinked by
	// the change itself: a download that started before it is still
	// reading. The row keeps its file_oid and the server's sweep unlinks
	// the object after DELETED_OBJECT_GRACE (FileRepo.SweepDeletedObjects).
	//
	// The trigger stays and its function becomes a no-op. DROP TRIGGER
	// needs an ACCESS EXCLUSIVE lock on files; an instance of the previous
	// release holds a lock on files for as long as each of its downloads
	// lasts (the bug fixed here), so the drop would wait for the slowest
	// of them, and every query on files, of both releases, would queue
	// behind the waiting drop. Replacing the function takes no lock on
	// the table. For the same reason there is no index for the sweep's
	// query: CREATE INDEX would wait for every open writer of a release
	// that still holds its transaction for a whole upload. The sweep runs
	// in the background and scans the table.
	dbMigrations.Add(4,
		`CREATE OR REPLACE FUNCTION delete_file() RETURNS TRIGGER AS $$
			BEGIN
				RETURN NEW;
			END;
		$$ LANGUAGE plpgsql`,
	)

	register("server", runServer, `
usage: flynn-blobstore server

Run blobstore HTTP server.
`)
}

type command struct {
	usage string
	f     func(args *docopt.Args) error
}

var commands = make(map[string]*command)

func register(cmd string, f func(args *docopt.Args) error, usage string) *command {
	c := &command{usage: strings.TrimLeftFunc(usage, unicode.IsSpace), f: f}
	commands[cmd] = c
	return c
}

func runCommand(name string, args []string) (err error) {
	argv := make([]string, 1, 1+len(args))
	argv[0] = name
	argv = append(argv, args...)

	cmd, ok := commands[name]
	if !ok {
		return fmt.Errorf("%s is not a flynn-blobstore command. See 'flynn-blobstore help'", name)
	}
	parsedArgs, err := docopt.Parse(cmd.usage, argv, true, "", false)
	if err != nil {
		return err
	}

	return cmd.f(parsedArgs)
}

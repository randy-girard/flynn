package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/jackc/pgx"
	controllerdata "github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/pkg/backup"
	pgtestutils "github.com/randy-girard/flynn/pkg/testutils/postgres"
)

// localPsql runs the command of the restore job here, with env added. As in a job, nobody hears
// of an error of stdin.
func localPsql(env ...string) func(io.Reader, io.Writer, io.Writer) error {
	return func(stdin io.Reader, stdout, stderr io.Writer) error {
		cmd := exec.Command(restorePsqlArgs[0], restorePsqlArgs[1:]...)
		cmd.Env = append(append(os.Environ(), "PGDATABASE=postgres"), env...)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		io.Copy(in, stdin)
		in.Close()
		return cmd.Wait()
	}
}

// What pg_dumpall --clean writes for the database that psql is connected to.
const dumpOfPostgresDB = `
--
-- Database "postgres" dump
--
DROP DATABASE postgres;
CREATE DATABASE postgres WITH TEMPLATE = template0 ENCODING = 'UTF8' LOCALE_PROVIDER = libc LOCALE = 'en_US.UTF-8';
`

// CORE-109: psql goes on after a statement that failed and ends well, so a restore without a
// table or its rows ended like a good one.
func TestARestoreStopsOnABrokenStatement(t *testing.T) {
	const db = "hostcli_restore_broken"
	if err := pgtestutils.SetupPostgres(db); err != nil {
		t.Fatal(err)
	}
	connect, err := psqlConnectLine(db)
	if err != nil {
		t.Fatal(err)
	}
	good := dumpOfPostgresDB + connect + `
CREATE TABLE apps (id int, meta jsonb);
COPY apps (id, meta) FROM stdin;
1	{"a": "x"}
2	{"a": "\\\\connect nowhere"}
\.
`
	for _, x := range []struct{ name, broken, want string }{
		{"nothing", "", ""},
		{"a row", "COPY apps (id, meta) FROM stdin;\n3\t{\"a\": secret-value}\n\\.\n",
			`database ` + db + `: COPY apps (id, meta) FROM stdin; - invalid input syntax for type json (22P02)`},
		{"another row", "COPY apps (id, meta) FROM stdin;\nsecret-value\t{}\n\\.\n",
			`database ` + db + `: COPY apps (id, meta) FROM stdin; - invalid input syntax for type integer: ... (22P02)`},
		{"a table", "COPY routes (id, key) FROM stdin;\n1\tsecret-value\n\\.\n",
			`database ` + db + `: COPY routes (id, key) FROM stdin; - relation "routes" does not exist (42P01)`},
		{"a value", "INSERT INTO releases\n  (env)\n  VALUES ('secret-value');\n",
			`database ` + db + `: INSERT INTO releases (env) VALUES (... - relation "releases" does not exist (42P01)`},
		{"a value of an earlier database", "INSERT INTO releases VALUES ('secret-value');\n\\connect postgres\nSELECT 1;\n",
			`database ` + db + `: INSERT INTO releases VALUES (... - relation "releases" does not exist (42P01)`},
		{"a password", "ALTER ROLE hostcli_nobody WITH LOGIN PASSWORD 'secret-value';\n",
			`database ` + db + `: ALTER ROLE hostcli_nobody WITH LOGIN PASSWORD ... - role "hostcli_nobody" does not exist (42704)`},
		{"a quote", "SELECT 1 FROM apps WHERE meta = 'secret-value;\n",
			`database ` + db + `: SELECT 1 FROM apps WHERE meta = ... - unterminated quoted string at or near ... (42601)`},
		{"a command", "\\nonsense\n", `database ` + db + `: invalid command \nonsense`},
		{"another database", "CREATE DATABASE " + db + ";\n",
			`database ` + db + `: CREATE DATABASE ` + db + `; - database "` + db + `" already exists (42P04)`},
		{"no database", "\\connect hostcli_nowhere\n", `database "hostcli_nowhere" does not exist`},
	} {
		t.Run(x.name, func(t *testing.T) {
			execIn(t, db, "DROP TABLE IF EXISTS apps")
			err := runRestorePsql(localPsql(), strings.NewReader(good+x.broken), nil)
			if x.want == "" {
				if err != nil {
					t.Errorf("a good restore fails: %s", err)
				}
				return
			}
			if err == nil {
				t.Fatal("the restore ends like a good one")
			}
			if !strings.Contains(err.Error(), x.want) {
				t.Errorf("the error does not name the statement:\n%s\nwant\n%s", err, x.want)
			}
			for _, not := range []string{"secret-value", "DROP DATABASE", "CREATE DATABASE postgres"} {
				if strings.Contains(err.Error(), not) {
					t.Errorf("the error has %q in it:\n%s", not, err)
				}
			}
		})
	}
}

func execIn(t *testing.T, dbname, sql string) {
	t.Helper()
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(sql); err != nil {
		t.Fatal(err)
	}
}

// brokenOff gives sql and then an error, like a backup whose gzip data is damaged.
type brokenOff struct{ sql io.Reader }

func (b brokenOff) Read(p []byte) (int, error) {
	n, err := b.sql.Read(p)
	if err == io.EOF {
		err = errors.New("gzip: invalid checksum")
	}
	return n, err
}

func TestARestoreStopsWhenTheBackupCannotBeRead(t *testing.T) {
	broken := func() io.Reader { return brokenOff{strings.NewReader("SELECT 1;\n")} }
	err := runRestorePsql(localPsql(), broken(), nil)
	if err == nil || !strings.Contains(err.Error(), "gzip: invalid checksum") {
		t.Errorf("a restore of half a backup: %v", err)
	}
	ended := func(read bool, err error) func(io.Reader, io.Writer, io.Writer) error {
		return func(stdin io.Reader, _, _ io.Writer) error {
			if read {
				io.Copy(io.Discard, stdin)
			}
			return err
		}
	}
	if err := runRestorePsql(ended(true, errors.New("exit status 2")), broken(), nil); err == nil || err.Error() != "exit status 2; the backup cannot be read: gzip: invalid checksum" {
		t.Errorf("a backup that cannot be read, and an error of the job: %v", err)
	}
	if err := runRestorePsql(ended(false, errors.New("exit status 2")), broken(), nil); err == nil || err.Error() != "exit status 2" {
		t.Errorf("an error of the job: %v", err)
	}
	if err := runRestorePsql(ended(false, nil), broken(), nil); err == nil || !strings.Contains(err.Error(), "before the end of the backup") {
		t.Errorf("a job that did not read the backup: %v", err)
	}
}

// A row of the blobstore is one line, and can be hundreds of megabytes.
func TestALongLineOfABackupIsNotKept(t *testing.T) {
	s := &restoreSource{r: iotest.OneByteReader(strings.NewReader("\\connect a\n" + strings.Repeat("x", 5000)))}
	if _, err := io.Copy(io.Discard, s); err != nil {
		t.Fatal(err)
	}
	if len(s.start) != maxConnectLine || len(s.databases) != 1 {
		t.Errorf("%d bytes of the line are kept, databases %v", len(s.start), s.databases)
	}
}

func TestARestoreSaysThatPsqlFailed(t *testing.T) {
	err := runRestorePsql(localPsql("PGHOST=127.0.0.1", "PGPORT=1"), strings.NewReader("SELECT 1;\n"), nil)
	if err == nil || !strings.Contains(err.Error(), "exit status 2") || !strings.Contains(err.Error(), "port 1 failed") {
		t.Errorf("a restore without a server: %v", err)
	}
}

// Every message here is one that psql 16 wrote.
func TestTheErrorsOfPsql(t *testing.T) {
	const prefix = "psql:<stdin>:"
	for _, x := range []struct{ name, stderr, want string }{
		{"notices", prefix + "2: WARNING:  01000: w\nLOCATION:  exec_stmt_raise, pl_exec.c:3897\n" +
			prefix + "2: NOTICE:  00000: ERROR:  00000: hm\nLOCATION:  exec_stmt_raise, pl_exec.c:3897\n", ""},
		{"a database in use", prefix + "7: ERROR:  55006: database \"postgres\" is being accessed by other users\nDETAIL:  There is 1 other session using the database.\nLOCATION:  dropdb, dbcommands.c:1701\n" +
			prefix + "7: STATEMENT:  DROP DATABASE postgres;\n" +
			prefix + "8: ERROR:  42P04: database \"postgres\" already exists\nLOCATION:  createdb, dbcommands.c:1304\n" +
			prefix + "8: STATEMENT:  CREATE DATABASE postgres WITH TEMPLATE = template0 ENCODING = 'UTF8';\n", ""},
		{"a statement without an error", prefix + "3: STATEMENT:  SELECT 1;\nSELECT 2;\n", ""},
		{"a long statement", prefix + "9: ERROR:  42P01: relation \"t\" does not exist\n" + prefix + "9: STATEMENT:  COPY t (" + strings.Repeat("column_name, ", 100) + "x) FROM stdin;\n",
			"column_name, column_na... - relation"},
		{"another database in use", prefix + "7: ERROR:  55006: database \"blobs\" is being accessed by other users\n" + prefix + "7: STATEMENT:  DROP DATABASE IF EXISTS blobs;\n",
			`DROP DATABASE IF EXISTS blobs; - database "blobs" is being accessed by other users (55006)`},
		{"another error of the same statement", prefix + "8: ERROR:  58P02: could not create it\n" + prefix + "8: STATEMENT:  CREATE DATABASE postgres WITH TEMPLATE = template0;\n",
			`CREATE DATABASE postgres WITH TEMPLATE = template0; - could not create it (58P02)`},
		{"the server went away", prefix + "1: FATAL:  57P01: terminating connection due to administrator command\nLOCATION:  ProcessInterrupts, postgres.c:3286\n" +
			prefix + "1: server closed the connection unexpectedly\n\tThis probably means the server terminated abnormally\n\tbefore or while processing the request.\n" +
			prefix + "1: error: connection to server was lost\n", "terminating connection due to administrator command (57P01)"},
	} {
		t.Run(x.name, func(t *testing.T) {
			err := runRestorePsql(func(stdin io.Reader, _, stderr io.Writer) error {
				io.WriteString(stderr, x.stderr)
				_, err := io.Copy(io.Discard, stdin)
				return err
			}, strings.NewReader(""), nil)
			if (err == nil) != (x.want == "") || err != nil && !strings.Contains(err.Error(), x.want) {
				t.Errorf("got %v, want %q", err, x.want)
			}
		})
	}

	t.Run("many", func(t *testing.T) {
		err := runRestorePsql(func(stdin io.Reader, _, stderr io.Writer) error {
			for i := 1; i <= maxRestoreErrors+3; i++ {
				fmt.Fprintf(stderr, prefix+"%d: ERROR:  42P01: relation \"t%d\" does not exist\n"+prefix+"%d: STATEMENT:  ALTER TABLE t%d OWNER TO x;\n", i, i, i, i)
			}
			_, err := io.Copy(io.Discard, stdin)
			return err
		}, strings.NewReader(""), nil)
		if err == nil || strings.Count(err.Error(), "ALTER TABLE") != maxRestoreErrors || !strings.Contains(err.Error(), "and 3 more") {
			t.Errorf("got %v", err)
		}
	})
}

// The whole output is only for a person who asks for it, and has no value of the backup in it.
func TestTheDebugOutputOfARestoreHasNoValues(t *testing.T) {
	var debug bytes.Buffer
	runRestorePsql(localPsql(), strings.NewReader(dumpOfPostgresDB+"SELECT 1 AS answer;\nINSERT INTO nowhere VALUES ('secret-value');\n"), &debug)
	for _, want := range []string{"answer", "INSERT INTO nowhere VALUES (...", "DROP DATABASE postgres; - "} {
		if !strings.Contains(debug.String(), want) {
			t.Errorf("no %q in:\n%s", want, &debug)
		}
	}
	if strings.Contains(debug.String(), "secret-value") {
		t.Errorf("a value of the backup in:\n%s", &debug)
	}
}

// ownPostgres starts a server like the one of Flynn: the superuser postgres of initdb, and
// flynn, which makes the backup. A restore replaces all databases, so it needs its own server.
func ownPostgres(t *testing.T) (env []string) {
	t.Helper()
	bins, _ := filepath.Glob("/usr/lib/postgresql/*/bin/initdb")
	if len(bins) == 0 {
		t.Fatal("no initdb in /usr/lib/postgresql")
	}
	bin := filepath.Dir(bins[len(bins)-1])
	dir, err := os.MkdirTemp("", "hostcli-restore-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	asPostgres := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, name), args...)
		if os.Geteuid() == 0 {
			cmd = exec.Command("sudo", append([]string{"-n", "-u", "postgres", "--", filepath.Join(bin, name)}, args...)...)
		}
		// pg_ctl leaves the server running, which would hold a pipe open.
		log, err := os.Create(dir + "/" + name + ".log")
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
		if err := cmd.Run(); err != nil {
			out, _ := os.ReadFile(log.Name())
			t.Fatalf("%s: %s\n%s", name, err, out)
		}
	}
	if os.Geteuid() == 0 {
		if out, err := exec.Command("chown", "postgres", dir).CombinedOutput(); err != nil {
			t.Fatalf("%s: %s", err, out)
		}
	}
	const port = "58447"
	data := dir + "/data"
	asPostgres("initdb", "-D", data, "--username=postgres", "--encoding=UTF-8", "--locale=en_US.UTF-8", "--auth=trust")
	asPostgres("pg_ctl", "-D", data, "-w", "-o", "-p "+port+" -c unix_socket_directories='' -c listen_addresses=127.0.0.1 -c fsync=off", "-l", data+"/log", "start")
	t.Cleanup(func() { asPostgres("pg_ctl", "-D", data, "-m", "immediate", "stop") })
	env = []string{"PGHOST=127.0.0.1", "PGPORT=" + port, "PGUSER=postgres", "PGSSLMODE=disable"}
	ownTool(t, env, "CREATE USER flynn WITH SUPERUSER CREATEDB CREATEROLE REPLICATION PASSWORD 'pw'", "psql", "-X", "-v", "ON_ERROR_STOP=1", "postgres")
	return append(env, "PGUSER=flynn")
}

func ownTool(t *testing.T, env []string, stdin, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, &stderr)
	}
	return string(out)
}

// A good backup gives errors too, so what they are is checked with the real pg_dumpall.
func TestAGoodBackupIsRestored(t *testing.T) {
	env := ownPostgres(t)
	ownTool(t, env, `CREATE USER tenant WITH PASSWORD 'pw' NOSUPERUSER;
CREATE DATABASE controller OWNER tenant;
REVOKE CONNECT ON DATABASE controller FROM PUBLIC;
GRANT CONNECT ON DATABASE controller TO tenant;
REVOKE CONNECT ON DATABASE "postgres" FROM tenant;
\connect controller
CREATE EXTENSION "uuid-ossp";
CREATE EXTENSION pgcrypto;
CREATE TABLE apps (app_id uuid PRIMARY KEY DEFAULT uuid_generate_v4(), name text);
CREATE TABLE releases (release_id serial PRIMARY KEY, file oid);
INSERT INTO apps (name) SELECT 'app-' || i FROM generate_series(1, 50) i;
INSERT INTO releases (file) VALUES (lo_from_bytea(0, 'hello'));
`, "psql", "-X", "-v", "ON_ERROR_STOP=1", "postgres")
	dump := ownTool(t, env, "", "pg_dumpall", "--clean", "--if-exists", "--exclude-database=template0", "--exclude-database=template1")
	for _, x := range []struct {
		name, dump string
		want       string
	}{
		{"over the old databases", dump, ""},
		{"again", dump, ""},
		{"without a table", regexp.MustCompile(`(?s)CREATE TABLE public\.apps \(.*?\);`).ReplaceAllString(dump, ""), "database controller: COPY public.apps (app_id, name) FROM stdin; - relation \"public.apps\" does not exist (42P01)"},
	} {
		t.Run(x.name, func(t *testing.T) {
			sql := io.MultiReader(backup.SkipDumpallTemplateDatabases(strings.NewReader(x.dump)), strings.NewReader("\\connect 'controller'\n"+controllerdata.RestoredEnvTable))
			err := runRestorePsql(localPsql(env...), sql, nil)
			if x.want == "" && err != nil {
				t.Errorf("a good restore fails: %s", err)
			}
			if x.want != "" && (err == nil || !strings.Contains(err.Error(), x.want)) {
				t.Errorf("got %v\nwant %s", err, x.want)
			}
			if x.want == "" {
				if n := ownTool(t, env, "SELECT count(*) FROM apps", "psql", "-XtA", "controller"); strings.TrimSpace(n) != "50" {
					t.Errorf("%q apps after the restore", n)
				}
			}
		})
	}
}

// Every psql of the restore must say when a statement failed.
func TestEveryPsqlOfARestoreStopsOnAnError(t *testing.T) {
	src, err := os.ReadFile("bootstrap.go")
	if err != nil {
		t.Fatal(err)
	}
	bare := strings.Count(string(src), `"psql"`) - strings.Count(string(src), `"psql", "-v", "ON_ERROR_STOP=1"`)
	if bare != 0 {
		t.Errorf("bootstrap.go runs psql %d times without ON_ERROR_STOP: use restorePsqlArgs or set it", bare)
	}
	if !strings.Contains(string(src), "restorePsqlArgs...)") || !strings.Contains(string(src), "runRestorePsql(") {
		t.Error("the restore of the dump does not look at the errors of psql")
	}
}

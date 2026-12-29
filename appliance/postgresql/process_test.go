package postgresql

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/flynn/go-check"
	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/sirenia/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
	"golang.org/x/sys/unix"
)

// Hook gocheck up to the "go test" runner
func Test(t *testing.T) { TestingT(t) }

// Client dials in these tests use an ephemeral source port. Those ports stay
// in TIME_WAIT after the connection closes, and postgres cannot bind them.
// Test listen ports have to stay outside that range.
func TestNextTestPortAvoidsEphemeralRange(t *testing.T) {
	low, high := 32768, 60999
	if b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range"); err == nil {
		if _, scanErr := fmt.Sscanf(string(b), "%d %d", &low, &high); scanErr != nil {
			t.Fatal(scanErr)
		}
	}
	for i := 0; i < 32; i++ {
		p := nextTestPort()
		n, err := strconv.Atoi(p)
		if err != nil {
			t.Fatal(err)
		}
		if n >= low && n <= high {
			t.Fatalf("postgres test port %d is inside the ephemeral range %d-%d", n, low, high)
		}
		ln, err := net.Listen("tcp", "0.0.0.0:"+p)
		if err != nil {
			t.Fatalf("bind 0.0.0.0:%s: %v", p, err)
		}
		ln.Close()
	}
}

// testPgSudoBinDir, when non-empty, points at initdb/postgres/pg_ctl/pg_basebackup
// wrappers that run the real binaries as the postgres OS user (initdb refuses root).
var testPgSudoBinDir string

func TestMain(m *testing.M) {
	if os.Geteuid() == 0 {
		dir, err := mkPostgresSudoWrappers()
		if err != nil {
			fmt.Fprintf(os.Stderr, "postgresql tests: %v\n", err)
			os.Exit(1)
		}
		testPgSudoBinDir = dir
		defer os.RemoveAll(dir)
	}
	os.Exit(m.Run())
}

func pickPostgreSQLBinDir() (string, error) {
	matches, err := filepath.Glob("/usr/lib/postgresql/*/bin")
	if err != nil {
		return "", err
	}
	best := ""
	bestMajor := -1
	for _, m := range matches {
		verDir := filepath.Base(filepath.Dir(m))
		var mj int
		_, _ = fmt.Sscanf(verDir, "%d", &mj)
		if mj > bestMajor {
			bestMajor = mj
			best = m
		}
	}
	if best == "" {
		return "", fmt.Errorf("no PostgreSQL installation under /usr/lib/postgresql")
	}
	return best + string(filepath.Separator), nil
}

func mkPostgresSudoWrappers() (string, error) {
	realBin, err := pickPostgreSQLBinDir()
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "flynn-postgresql-test-bin-*")
	if err != nil {
		return "", err
	}
	for _, name := range []string{"initdb", "postgres", "pg_ctl", "pg_basebackup", "pg_rewind", "pg_controldata"} {
		p := filepath.Join(dir, name)
		script := fmt.Sprintf("#!/bin/sh\nexec sudo -n --preserve-env=PGPASSWORD -u postgres -- %s%s \"$@\"\n", realBin, name)
		if err := os.WriteFile(p, []byte(script), 0755); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

func chownPostgres(c *C, dir string) {
	if testPgSudoBinDir == "" {
		return
	}
	for path := filepath.Dir(dir); path != "/" && path != "."; path = filepath.Dir(path) {
		_ = os.Chmod(path, 0755)
	}
	u, err := user.Lookup("postgres")
	c.Assert(err, IsNil)
	uid, err := strconv.Atoi(u.Uid)
	c.Assert(err, IsNil)
	gid, err := strconv.Atoi(u.Gid)
	c.Assert(err, IsNil)
	c.Assert(os.Chown(dir, uid, gid), IsNil)
	c.Assert(os.Chmod(dir, 0700), IsNil)
}

type PostgresSuite struct{}

var _ = Suite(&PostgresSuite{})

func (PostgresSuite) TestUpstreamTimeoutBudget(c *C) {
	c.Assert(upstreamTimeout >= 60*time.Second, Equals, true)
}

func (PostgresSuite) TestStopTimeoutFitsContainerWaitStop(c *C) {
	p := NewProcess(Config{ID: "n1"})
	// host/libcontainer_backend Container.WaitStop is 30s then SIGKILL.
	c.Assert(p.stopTimeout > 0, Equals, true)
	c.Assert(p.stopTimeout <= 15*time.Second, Equals, true)
	c.Assert(3*p.stopTimeout <= 30*time.Second, Equals, true)
}

func (PostgresSuite) TestCheckpointConfigKeepsRecoveryShort(c *C) {
	var buf bytes.Buffer
	c.Assert(configTemplate.Execute(&buf, configData{Port: "5432", ID: "primary"}), IsNil)
	out := buf.String()
	c.Assert(strings.Contains(out, "checkpoint_timeout = 30s"), Equals, true)
	c.Assert(strings.Contains(out, "max_wal_size = 256MB"), Equals, true)
}

func (PostgresSuite) TestInitDBSkipsWhenPGVersionExists(c *C) {
	dir := c.MkDir()
	bin := c.MkDir()
	called := filepath.Join(dir, "initdb-called")
	script := "#!/bin/sh\ntouch " + called + "\nexit 1\n"
	c.Assert(os.WriteFile(filepath.Join(bin, "initdb"), []byte(script), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dir, "PG_VERSION"), []byte("16\n"), 0600), IsNil)

	p := NewProcess(Config{ID: "n1", DataDir: dir, BinDir: bin})
	c.Assert(p.clusterAlreadyInitialized(), Equals, true)
	c.Assert(p.initDB(), IsNil)
	if _, err := os.Stat(called); err == nil {
		c.Fatal("initdb must not run when PG_VERSION already exists")
	}
	_, err := os.Stat(filepath.Join(dir, "pg_hba.conf"))
	c.Assert(err, IsNil)
}

func (PostgresSuite) TestSyncStandbyNamesConfigQuoting(c *C) {
	var buf bytes.Buffer
	syncID := "0ed77f6c-a2d1-461e-8f7d-09fd96fbeb3a"
	err := configTemplate.Execute(&buf, configData{Sync: syncID, Port: "5432", ID: "primary"})
	c.Assert(err, IsNil)
	c.Assert(strings.Contains(buf.String(), `synchronous_standby_names = '"`+syncID+`"'`), Equals, true)
}

func (PostgresSuite) TestTimescaleDBConfigSetsBackgroundWorkers(c *C) {
	var buf bytes.Buffer
	err := configTemplate.Execute(&buf, configData{TimescaleDB: true, Port: "5432", ID: "primary"})
	c.Assert(err, IsNil)
	out := buf.String()
	c.Assert(strings.Contains(out, "shared_preload_libraries = 'timescaledb'"), Equals, true)
	c.Assert(strings.Contains(out, "timescaledb.max_background_workers = 8"), Equals, true)
	c.Assert(strings.Contains(out, "max_worker_processes = 16"), Equals, true)
	c.Assert(strings.Contains(out, "max_parallel_workers = 4"), Equals, true)

	buf.Reset()
	err = configTemplate.Execute(&buf, configData{Port: "5432", ID: "primary"})
	c.Assert(err, IsNil)
	c.Assert(strings.Contains(buf.String(), "timescaledb.max_background_workers"), Equals, false)
}

func (PostgresSuite) TestSingletonPrimary(c *C) {
	dir := c.MkDir()
	chownPostgres(c, dir)
	cfg := Config{
		ID:        "node1",
		Singleton: true,
		DataDir:   dir,
		Port:      "6500",
		OpTimeout: 30 * time.Second,
	}
	if testPgSudoBinDir != "" {
		cfg.BinDir = testPgSudoBinDir
	}

	p := NewProcess(cfg)
	err := p.Reconfigure(&state.Config{Role: state.RolePrimary})
	c.Assert(err, IsNil)

	err = p.Start()
	c.Assert(err, IsNil)
	defer p.Stop()

	conn := connect(c, p, "postgres")
	_, err = conn.Exec("CREATE DATABASE test")
	conn.Close()
	c.Assert(err, IsNil)

	err = p.Stop()
	c.Assert(err, IsNil)

	// ensure that we can start a new instance from the same directory
	if testPgSudoBinDir != "" {
		cfg.BinDir = testPgSudoBinDir
	}
	p = NewProcess(cfg)
	err = p.Reconfigure(&state.Config{Role: state.RolePrimary})
	c.Assert(err, IsNil)
	c.Assert(p.Start(), IsNil)
	defer p.Stop()

	conn = connect(c, p, "test")
	_, err = conn.Exec("CREATE DATABASE foo")
	conn.Close()
	c.Assert(err, IsNil)

	err = p.Stop()
	c.Assert(err, IsNil)
}

func instance(p *Process) *discoverd.Instance {
	return &discoverd.Instance{
		ID:   p.id,
		Addr: "127.0.0.1:" + p.port,
		Meta: map[string]string{IDKey: p.id},
	}
}

var newPort uint32

// ephemeralPortRange is the kernel's automatic source-port span. Linux
// publishes it in ip_local_port_range; other systems use the IANA range.
// A postgres listen port inside that span collides with TIME_WAIT from the
// test's own client dials (the next sequential port is often the source port
// of the connection that just closed).
func ephemeralPortRange() (low, high int) {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err == nil {
		var lo, hi int
		if _, scanErr := fmt.Sscanf(string(b), "%d %d", &lo, &hi); scanErr == nil && lo > 1024 && hi > lo {
			return lo, hi
		}
	}
	return 32768, 60999
}

func init() {
	// Stay below the ephemeral range, and vary the start by pid so a
	// leftover postgres from an interrupted run is unlikely to own it.
	low, _ := ephemeralPortRange()
	floor := 10000
	if low-floor < 1000 {
		floor = 2048
	}
	span := low - floor
	if span < 1 {
		span = 1
	}
	newPort = uint32(floor + os.Getpid()%span)
}

func portInEphemeralRange(p int) bool {
	low, high := ephemeralPortRange()
	return p >= low && p <= high
}

func nextTestPort() string {
	for {
		p := int(atomic.AddUint32(&newPort, 1))
		if p >= 65535 {
			low, _ := ephemeralPortRange()
			floor := 10000
			if low-floor < 1000 {
				floor = 2048
			}
			atomic.StoreUint32(&newPort, uint32(floor))
			continue
		}
		if p < 1024 || portInEphemeralRange(p) {
			continue
		}
		return strconv.Itoa(p)
	}
}

func NewTestProcess(c *C, n int) *Process {
	dir := c.MkDir()
	chownPostgres(c, dir)
	cfg := Config{
		ID:        fmt.Sprintf("node%d", n),
		DataDir:   dir,
		Port:      nextTestPort(),
		OpTimeout: 30 * time.Second,
	}
	if testPgSudoBinDir != "" {
		cfg.BinDir = testPgSudoBinDir
	}
	return NewProcess(cfg)
}

func assertPostgresStart(c *C, n *Process) {
	var err error
	for i := 0; i < 3; i++ {
		err = n.Start()
		if err == nil && n.Running() {
			return
		}
		if n.Running() {
			_ = n.Stop()
		}
		time.Sleep(time.Duration(i+1) * 500 * time.Millisecond)
	}
	c.Assert(err, IsNil, Commentf("postgres start failed; running=%v", n.Running()))
	c.Assert(n.Running(), Equals, true)
}

func connect(c *C, p *Process, db string) *pgx.Conn {
	port, _ := strconv.Atoi(p.port)
	conn, err := pgx.Connect(pgx.ConnConfig{
		Host:     "127.0.0.1",
		Port:     uint16(port),
		User:     "flynn",
		Password: "password",
		Database: db,
	})
	c.Assert(err, IsNil)
	return conn
}

func pgConfig(role state.Role, upstream, downstream *Process) *state.Config {
	c := &state.Config{Role: role}
	if upstream != nil {
		c.Upstream = instance(upstream)
	}
	if downstream != nil {
		c.Downstream = instance(downstream)
	}
	return c
}

var queryAttempts = attempt.Strategy{
	Min:   5,
	Total: 30 * time.Second,
	Delay: 200 * time.Millisecond,
}

func assertDownstream(c *C, conn *pgx.Conn, n int) {
	var res string
	err := conn.QueryRow("SELECT client_addr FROM pg_stat_replication WHERE application_name = $1", fmt.Sprintf("node%d", n)).Scan(&res)
	c.Assert(err, IsNil)
}

func assertRecovery(c *C, conn *pgx.Conn) {
	var recovery bool
	err := conn.QueryRow("SELECT pg_is_in_recovery()").Scan(&recovery)
	c.Assert(err, IsNil)
	c.Assert(recovery, Equals, true)
}

func waitRow(c *C, conn *pgx.Conn, n int) {
	var res int64
	err := queryAttempts.Run(func() error {
		return conn.QueryRow("SELECT id FROM test WHERE id = $1", n).Scan(&res)
	})
	c.Assert(err, IsNil)
}

func createTable(c *C, conn *pgx.Conn) {
	_, err := conn.Exec("CREATE TABLE test (id bigint PRIMARY KEY)")
	c.Assert(err, IsNil)
	insertRow(c, conn, 1)
}

func insertRow(c *C, conn *pgx.Conn, n int) {
	_, err := conn.Exec("INSERT INTO test (id) VALUES ($1)", n)
	c.Assert(err, IsNil)
}

func waitReadWrite(c *C, conn *pgx.Conn) {
	var readOnly string
	err := queryAttempts.Run(func() error {
		if err := conn.QueryRow("SHOW default_transaction_read_only").Scan(&readOnly); err != nil {
			return err
		}
		if readOnly == "off" {
			return nil
		}
		return fmt.Errorf("transaction readonly is %q", readOnly)
	})
	c.Assert(err, IsNil)
}

var syncAttempts = attempt.Strategy{
	Min:   5,
	Total: 30 * time.Second,
	Delay: 200 * time.Millisecond,
}

func waitReplSync(c *C, p *Process, n int) {
	id := fmt.Sprintf("node%d", n)
	err := syncAttempts.Run(func() error {
		info, err := p.Info()
		if err != nil {
			return err
		}
		if info.SyncedDownstream == nil || info.SyncedDownstream.ID != id {
			return errors.New("downstream not synced")
		}
		return nil
	})
	c.Assert(err, IsNil, Commentf("up:%s down:%s", p.id, id))
}

func waitRecovered(c *C, conn *pgx.Conn) {
	var recovery bool
	err := queryAttempts.Run(func() error {
		err := conn.QueryRow("SELECT pg_is_in_recovery()").Scan(&recovery)
		if err != nil {
			return err
		}
		if recovery {
			return fmt.Errorf("in recovery")
		}
		return nil
	})
	c.Assert(err, IsNil)
}

func (PostgresSuite) TestIntegration(c *C) {
	node1 := NewTestProcess(c, 1) // primary
	node2 := NewTestProcess(c, 2) // sync
	node3 := NewTestProcess(c, 3) // async
	node4 := NewTestProcess(c, 4) // second async

	// Start a primary
	err := node1.Reconfigure(pgConfig(state.RolePrimary, nil, node2))
	c.Assert(err, IsNil)
	c.Assert(node1.Start(), IsNil)
	defer node1.Stop()

	// try to write to primary and make sure it's read-only
	node1Conn := connect(c, node1, "postgres")
	defer node1Conn.Close()
	_, err = node1Conn.Exec("CREATE DATABASE foo")
	c.Assert(err, NotNil)
	c.Assert(err.(pgx.PgError).Code, Equals, "25006") // can't write while read only

	// Start a sync
	err = node2.Reconfigure(pgConfig(state.RoleSync, node1, node3))
	c.Assert(err, IsNil)
	c.Assert(node2.Start(), IsNil)
	defer node2.Stop()

	// check it catches up
	waitReplSync(c, node1, 2)

	// try to query primary until it comes up as read-write
	waitReadWrite(c, node1Conn)

	for _, n := range []*Process{node1, node2} {
		pos, err := n.XLogPosition()
		c.Assert(err, IsNil)
		c.Assert(pos, Not(Equals), "")
		c.Assert(pos, Not(Equals), n.XLog().Zero())
	}

	// make sure the sync is listed as sync and remote_write is enabled
	assertDownstream(c, node1Conn, 2)
	var res string
	err = node1Conn.QueryRow("SHOW synchronous_standby_names").Scan(&res)
	c.Assert(err, IsNil)
	// Postgres 16+ quotes standby names in SHOW output ("node2"); older
	// versions returned the bare identifier.
	c.Assert(strings.Trim(res, `"`), Equals, "node2")
	err = node1Conn.QueryRow("SHOW synchronous_commit").Scan(&res)
	c.Assert(err, IsNil)
	c.Assert(res, Equals, "remote_write")

	// create a table and a row
	createTable(c, node1Conn)
	node1Conn.Close()

	// query the sync and see the database
	node2Conn := connect(c, node2, "postgres")
	defer node2Conn.Close()
	waitRow(c, node2Conn, 1)
	assertRecovery(c, node2Conn)

	// Start an async
	err = node3.Reconfigure(pgConfig(state.RoleAsync, node2, node4))
	c.Assert(err, IsNil)
	c.Assert(node3.Start(), IsNil)
	defer node3.Stop()

	// check it catches up
	waitReplSync(c, node2, 3)

	node3Conn := connect(c, node3, "postgres")
	defer node3Conn.Close()

	// check that data replicated successfully
	waitRow(c, node3Conn, 1)
	assertRecovery(c, node3Conn)
	assertDownstream(c, node2Conn, 3)

	// Start a second async
	err = node4.Reconfigure(pgConfig(state.RoleAsync, node3, nil))
	c.Assert(err, IsNil)
	c.Assert(node4.Start(), IsNil)
	defer node4.Stop()

	// check it catches up
	waitReplSync(c, node3, 4)

	node4Conn := connect(c, node4, "postgres")
	defer node4Conn.Close()

	// check that data replicated successfully
	waitRow(c, node4Conn, 1)
	assertRecovery(c, node4Conn)
	assertDownstream(c, node3Conn, 4)

	// promote node2 to primary
	c.Assert(node1.Stop(), IsNil)
	err = node2.Reconfigure(pgConfig(state.RolePrimary, nil, node3))
	c.Assert(err, IsNil)
	err = node3.Reconfigure(pgConfig(state.RoleSync, node2, node4))
	c.Assert(err, IsNil)

	// wait for recovery and read-write transactions to come up
	waitRecovered(c, node2Conn)
	waitReplSync(c, node2, 3)
	waitReadWrite(c, node2Conn)

	// check replication of each node
	assertDownstream(c, node2Conn, 3)
	assertDownstream(c, node3Conn, 4)

	// write to primary and ensure data propagates to followers
	insertRow(c, node2Conn, 2)
	node2Conn.Close()
	waitRow(c, node3Conn, 2)
	waitRow(c, node4Conn, 2)

	//  promote node3 to primary
	c.Assert(node2.Stop(), IsNil)
	err = node3.Reconfigure(pgConfig(state.RolePrimary, nil, node4))
	c.Assert(err, IsNil)
	err = node4.Reconfigure(pgConfig(state.RoleSync, node3, nil))
	c.Assert(err, IsNil)

	// check replication
	waitRecovered(c, node3Conn)
	waitReplSync(c, node3, 4)
	waitReadWrite(c, node3Conn)
	assertDownstream(c, node3Conn, 4)
	insertRow(c, node3Conn, 3)
}

func chownPostgresPath(c *C, path string) {
	if testPgSudoBinDir == "" {
		return
	}
	u, err := user.Lookup("postgres")
	c.Assert(err, IsNil)
	uid, err := strconv.Atoi(u.Uid)
	c.Assert(err, IsNil)
	gid, err := strconv.Atoi(u.Gid)
	c.Assert(err, IsNil)
	c.Assert(os.Chown(path, uid, gid), IsNil)
}

func (PostgresSuite) TestDataDirInitializedRequiresMatchingMarker(c *C) {
	p := NewTestProcess(c, 9)
	c.Assert(p.dataDirInitialized(), Equals, false)

	c.Assert(os.WriteFile(filepath.Join(p.dataDir, "PG_VERSION"), []byte("16\n"), 0644), IsNil)
	c.Assert(p.dataDirInitialized(), Equals, false)

	c.Assert(os.WriteFile(p.sireniaIDMarkerPath(), []byte("other-id"), 0644), IsNil)
	c.Assert(p.dataDirInitialized(), Equals, false)

	c.Assert(p.writeSireniaIDMarker(), IsNil)
	c.Assert(p.dataDirInitialized(), Equals, true)
}

func (PostgresSuite) TestAssumeStandbyReusesInitializedDataDir(c *C) {
	primary := NewTestProcess(c, 11)
	standby := NewTestProcess(c, 12)
	// Do not set waitUpstream: that polls the sirenia HTTP API on postgres
	// port+1, which NewTestProcess does not serve. The first Start() uses
	// pg_basebackup. The second Start() (primary down) is the reuse path.

	c.Assert(primary.Reconfigure(pgConfig(state.RolePrimary, nil, standby)), IsNil)
	c.Assert(primary.Start(), IsNil)
	defer primary.Stop()

	c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, nil)), IsNil)
	c.Assert(standby.Start(), IsNil)

	sentinel := filepath.Join(standby.dataDir, "reuse-sentinel")
	c.Assert(os.WriteFile(sentinel, []byte("keep"), 0644), IsNil)
	chownPostgresPath(c, sentinel)
	c.Assert(standby.dataDirInitialized(), Equals, true)

	c.Assert(standby.Stop(), IsNil)
	c.Assert(primary.Stop(), IsNil)

	// Primary is down; WaitUpstream would hang/fail without data-dir reuse.
	c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, nil)), IsNil)
	c.Assert(standby.Start(), IsNil)
	defer standby.Stop()

	c.Assert(standby.Running(), Equals, true)
	pos, err := standby.XLogPosition()
	c.Assert(err, IsNil)
	c.Assert(pos == "", Equals, false)

	_, err = os.Stat(sentinel)
	c.Assert(err, IsNil, Commentf("reused data dir should not wipe existing files"))
}

func (PostgresSuite) TestAssumeStandbyRejectsForeignDataDir(c *C) {
	primary := NewTestProcess(c, 13)
	standby := NewTestProcess(c, 14)

	c.Assert(primary.Reconfigure(pgConfig(state.RolePrimary, nil, standby)), IsNil)
	c.Assert(primary.Start(), IsNil)
	defer primary.Stop()

	// Foreign volume: PG_VERSION present but marker for a different peer.
	c.Assert(os.WriteFile(filepath.Join(standby.dataDir, "PG_VERSION"), []byte("16\n"), 0644), IsNil)
	c.Assert(os.WriteFile(standby.sireniaIDMarkerPath(), []byte("foreign-peer"), 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(standby.dataDir, "foreign-sentinel"), []byte("wipe-me"), 0644), IsNil)
	c.Assert(standby.dataDirInitialized(), Equals, false)

	c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, nil)), IsNil)
	c.Assert(standby.Start(), IsNil)
	defer standby.Stop()

	_, err := os.Stat(filepath.Join(standby.dataDir, "foreign-sentinel"))
	c.Assert(os.IsNotExist(err), Equals, true, Commentf("foreign data dir should be wiped before basebackup"))
	c.Assert(standby.dataDirInitialized(), Equals, true)
}

func (PostgresSuite) TestAssumeStandbyResumesStreamingOnReuse(c *C) {
	primary := NewTestProcess(c, 15)
	standby := NewTestProcess(c, 16)

	c.Assert(primary.Reconfigure(pgConfig(state.RolePrimary, nil, standby)), IsNil)
	c.Assert(primary.Start(), IsNil)
	defer primary.Stop()

	c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, nil)), IsNil)
	c.Assert(standby.Start(), IsNil)

	sentinel := filepath.Join(standby.dataDir, "stream-sentinel")
	c.Assert(os.WriteFile(sentinel, []byte("keep"), 0644), IsNil)
	chownPostgresPath(c, sentinel)

	c.Assert(standby.Stop(), IsNil)
	c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, nil)), IsNil)
	c.Assert(standby.Start(), IsNil)
	defer standby.Stop()

	_, err := os.Stat(sentinel)
	c.Assert(err, IsNil, Commentf("reuse with live upstream should not re-basebackup"))

	conn := connect(c, standby, "postgres")
	defer conn.Close()
	assertRecovery(c, conn)

	var status string
	err = queryAttempts.Run(func() error {
		return conn.QueryRow("SELECT status FROM pg_stat_wal_receiver").Scan(&status)
	})
	c.Assert(err, IsNil)
	c.Assert(status, Equals, "streaming")

	// A streaming reused standby must pass the health check, or
	// verifyOrReseedStandby replaces it with a full pg_basebackup.
	healthy, err := standby.standbyReplicationHealthy()
	c.Assert(err, IsNil)
	c.Assert(healthy, Equals, true)
}

// NEW-251: an async whose WAL is gone and whose volume has no room for a second copy.
func (PostgresSuite) TestAnAsyncWithoutRoomGetsItsCopy(c *C) {
	primary, standby := NewTestProcess(c, 17), NewTestProcess(c, 18)
	c.Assert(primary.Reconfigure(pgConfig(state.RolePrimary, nil, standby)), IsNil)
	c.Assert(primary.Start(), IsNil)
	defer primary.Stop()
	c.Assert(standby.Reconfigure(pgConfig(state.RoleAsync, primary, nil)), IsNil)
	c.Assert(standby.Start(), IsNil)
	defer standby.Stop()

	old := filepath.Join(standby.dataDir, "old")
	c.Assert(os.WriteFile(old, []byte("old"), 0644), IsNil)
	chownPostgresPath(c, old)
	size, err := standby.upstreamDatabaseSize(instance(primary))
	c.Assert(err, IsNil)
	c.Assert(size > 10<<20, Equals, true, Commentf("%d", size))
	standby.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Bsize, fs.Blocks, fs.Bavail = 1, uint64(size+copyWALRoom), uint64(copyWALRoom)
		return nil
	}
	standby.upstreamStatus = func(string) (*client.Status, error) {
		info, err := primary.Info()
		return &client.Status{Database: info}, err
	}
	asked := false
	standby.databaseSize = func(up *discoverd.Instance) (int64, error) {
		_, err := os.Stat(old)
		asked = err == nil
		return standby.upstreamDatabaseSize(up)
	}
	standby.setNeedsReseed(true)
	standby.reseedAfterWALRecycle()
	c.Assert(asked, Equals, true)
	c.Assert(standby.needsReseed(), Equals, false)
	_, err = os.Stat(old)
	c.Assert(os.IsNotExist(err), Equals, true)
	healthy, err := standby.standbyReplicationHealthy()
	c.Assert(err, IsNil)
	c.Assert(healthy, Equals, true)
}

type upstreamAnswer func(addr string) (*client.Status, error)

// answerFor makes what p hears about its upstream replaceable. The watchdog of a standby goes on
// asking after a Stop, so upstreamStatus itself is set only before the first Start.
func answerFor(p *Process) *atomic.Pointer[upstreamAnswer] {
	var answer atomic.Pointer[upstreamAnswer]
	first := upstreamAnswer(p.upstreamStatus)
	answer.Store(&first)
	p.upstreamStatus = func(addr string) (*client.Status, error) { return (*answer.Load())(addr) }
	return &answer
}

func primaryAnswers(primary *Process) *upstreamAnswer {
	answer := upstreamAnswer(func(string) (*client.Status, error) {
		info, err := primary.Info()
		return &client.Status{Peer: &state.PeerInfo{Role: state.RolePrimary}, Database: info}, err
	})
	return &answer
}

// divergedSync starts a primary and returns it with a stopped peer, node<n+2>, that has a
// row (2) which the primary never had: its WAL goes on after the point where the primary
// changed its timeline. Its volume has no room for a second copy. stop ends the peer.
func divergedSync(c *C, n int, stop func(standby *Process)) (primary, standby *Process, answer *atomic.Pointer[upstreamAnswer]) {
	old := NewTestProcess(c, n)
	primary, standby = NewTestProcess(c, n+1), NewTestProcess(c, n+2)
	answer = answerFor(standby)
	c.Assert(old.Reconfigure(pgConfig(state.RolePrimary, nil, nil)), IsNil)
	c.Assert(old.Start(), IsNil)
	defer old.Stop()
	for _, p := range []*Process{primary, standby} {
		c.Assert(p.Reconfigure(pgConfig(state.RoleSync, old, nil)), IsNil)
		c.Assert(p.Start(), IsNil)
	}
	conn := connect(c, old, "postgres")
	defer conn.Close()
	createTable(c, conn)
	behind, ahead := connect(c, primary, "postgres"), connect(c, standby, "postgres")
	defer behind.Close()
	defer ahead.Close()
	waitRow(c, behind, 1)
	waitRow(c, ahead, 1)

	// Only the standby gets row 2. Then the old primary is lost and the other one takes over.
	c.Assert(primary.Stop(), IsNil)
	insertRow(c, conn, 2)
	waitRow(c, ahead, 2)
	stop(standby)
	c.Assert(old.Stop(), IsNil)
	c.Assert(primary.Reconfigure(pgConfig(state.RoleSync, old, nil)), IsNil)
	c.Assert(primary.Start(), IsNil)
	c.Assert(primary.Reconfigure(pgConfig(state.RolePrimary, nil, standby)), IsNil)

	size, err := standby.upstreamDatabaseSize(instance(primary))
	c.Assert(err, IsNil)
	standby.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Bsize, fs.Blocks, fs.Bavail = 1, uint64(size+copyWALRoom), uint64(copyWALRoom)
		return nil
	}
	answer.Store(primaryAnswers(primary))
	return primary, standby, answer
}

// CORE-105: the primary takes no writes without its sync, and the sync cannot follow it.
func (PostgresSuite) TestADivergedSyncWithoutRoomFollowsAgain(c *C) {
	clean := func(p *Process) { c.Assert(p.Stop(), IsNil) }
	lost := func(p *Process) { // its host lost the power
		p.expectExit.Store(true)
		c.Assert(p.runCmd(exec.Command(p.binPath("pg_ctl"), "stop", "-m", "immediate", "-D", p.dataDir)), IsNil)
		p.killDaemon()
		out, err := exec.Command(p.binPath("pg_controldata"), "-D", p.dataDir).Output()
		c.Assert(err, IsNil)
		c.Assert(strings.Contains(string(out), "shut down"), Equals, false, Commentf("%s", out))
	}
	for n, stop := range map[int]func(*Process){20: clean, 30: lost} {
		primary, standby, _ := divergedSync(c, n, stop)
		assertFollowsAgain(c, n+2, primary, standby)
		out, err := exec.Command(standby.binPath("pg_controldata"), "-D", standby.dataDir).CombinedOutput()
		c.Assert(err, IsNil)
		c.Assert(strings.Contains(string(out), "wal_log_hints setting:                on"), Equals, true, Commentf("%s", out))
		c.Assert(standby.Stop(), IsNil)
		c.Assert(primary.Stop(), IsNil)
	}
}

// A sync that lost its power and is only behind needs no repair. The attempt must not add to its
// WAL: the primary has other WAL there, and then neither streaming nor pg_rewind works again.
func (PostgresSuite) TestARefusedRepairLeavesASyncThatIsOnlyBehind(c *C) {
	primary, standby := NewTestProcess(c, 60), NewTestProcess(c, 61)
	answer := answerFor(standby)
	c.Assert(primary.Reconfigure(pgConfig(state.RolePrimary, nil, standby)), IsNil)
	c.Assert(primary.Start(), IsNil)
	defer primary.Stop()
	c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, nil)), IsNil)
	c.Assert(standby.Start(), IsNil)
	conn := connect(c, primary, "postgres")
	defer conn.Close()
	waitReadWrite(c, conn)
	createTable(c, conn)
	down := connect(c, standby, "postgres")
	waitRow(c, down, 1)
	down.Close()
	standby.expectExit.Store(true)
	c.Assert(standby.runCmd(exec.Command(standby.binPath("pg_ctl"), "stop", "-m", "immediate", "-D", standby.dataDir)), IsNil)
	standby.killDaemon()
	_, err := conn.Exec("SET synchronous_commit = local")
	c.Assert(err, IsNil)
	for id := 100; id < 140; id++ {
		insertRow(c, conn, id)
	}

	answer.Store(primaryAnswers(primary))
	size, err := standby.upstreamDatabaseSize(instance(primary))
	c.Assert(err, IsNil)
	standby.statfs = func(_ string, fs *unix.Statfs_t) error {
		fs.Bsize, fs.Blocks, fs.Bavail = 1, uint64(size+copyWALRoom), uint64(copyWALRoom)
		return nil
	}
	mark := standby.dataPath("not-a-copy")
	c.Assert(os.WriteFile(mark, nil, 0600), IsNil)
	standby.wantedRole.Store(int64(state.RoleSync))
	_, err = standby.makeRoomForCopy(standby.log, instance(primary), nil)
	c.Assert(err, ErrorMatches, ".*it has not parted from the upstream.*")

	assertFollowsAgain(c, 61, primary, standby)
	c.Assert(fileExists(mark), Equals, true)
	c.Assert(standby.Stop(), IsNil)
}

// Data of an image without wal_log_hints cannot be repaired. The async has a copy.
func (PostgresSuite) TestADivergedSyncOfAnOldImageCopiesWhenTheAsyncHasData(c *C) {
	setting := []byte("\nwal_log_hints = on\n")
	primary, standby, answer := divergedSync(c, 40, func(p *Process) {
		c.Assert(p.Stop(), IsNil)
		// What an old image left: the setting of pg_control is the one of the last start.
		conf, err := os.ReadFile(p.configPath())
		c.Assert(err, IsNil)
		c.Assert(bytes.Contains(conf, setting), Equals, true)
		c.Assert(os.Remove(p.standbySignalPath()), IsNil)
		c.Assert(os.WriteFile(p.configPath(), bytes.Replace(conf, setting, []byte("\n"), 1), 0600), IsNil)
		// p was just stopped on purpose, so runCmd (which kills a command once
		// the process is stopped) would race the single-user backend and kill
		// it under load. This command must run to the end.
		c.Assert(p.runCmdToTheEnd(exec.Command(p.binPath("postgres"), "--single", "-D", p.dataDir, "template1"), func() error { return nil }), IsNil)
	})
	defer primary.Stop()
	async := NewTestProcess(c, 43)
	c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, async)), IsNil)
	ask := *answer.Load()
	var online atomic.Bool
	withAsync := upstreamAnswer(func(addr string) (*client.Status, error) {
		if addr == instance(async).Addr {
			return &client.Status{Database: &client.DatabaseInfo{Running: online.Load(), XLog: "0/1"}}, nil
		}
		return ask(addr)
	})
	answer.Store(&withAsync)
	err := standby.Start()
	c.Assert(err, ErrorMatches, "no room for a copy .*async has a copy .*not running.*wal_log_hints.*")
	c.Assert(standby.dataDirInitialized(), Equals, true)
	c.Assert(standby.Stop(), IsNil)

	online.Store(true)
	assertFollowsAgain(c, 42, primary, standby)
	c.Assert(standby.Stop(), IsNil)
}

// assertFollowsAgain starts the standby and checks that it has what the primary has.
func assertFollowsAgain(c *C, n int, primary, standby *Process) {
	if standby.config() == nil || standby.config().Downstream == nil {
		c.Assert(standby.Reconfigure(pgConfig(state.RoleSync, primary, nil)), IsNil)
	}
	c.Assert(standby.Start(), IsNil)
	waitReplSync(c, primary, n)
	up, down := connect(c, primary, "postgres"), connect(c, standby, "postgres")
	defer up.Close()
	defer down.Close()
	waitReadWrite(c, up)
	insertRow(c, up, 3)
	waitRow(c, down, 3)
	var extra int
	c.Assert(down.QueryRow("SELECT count(*) FROM test WHERE id = 2").Scan(&extra), IsNil)
	c.Assert(extra, Equals, 0)
	healthy, err := standby.standbyReplicationHealthy()
	c.Assert(err, IsNil)
	c.Assert(healthy, Equals, true)
}

func (PostgresSuite) TestRemoveNodes(c *C) {
	// start a chain of four nodes
	node1 := NewTestProcess(c, 1)
	node2 := NewTestProcess(c, 2)
	node3 := NewTestProcess(c, 3)
	node4 := NewTestProcess(c, 4)
	err := node1.Reconfigure(pgConfig(state.RolePrimary, nil, node2))
	c.Assert(err, IsNil)
	assertPostgresStart(c, node1)
	defer node1.Stop()

	err = node2.Reconfigure(pgConfig(state.RoleSync, node1, nil))
	c.Assert(err, IsNil)
	assertPostgresStart(c, node2)
	defer node2.Stop()

	err = node3.Reconfigure(pgConfig(state.RoleAsync, node2, nil))
	c.Assert(err, IsNil)
	assertPostgresStart(c, node3)
	defer node3.Stop()

	err = node4.Reconfigure(pgConfig(state.RoleAsync, node3, nil))
	c.Assert(err, IsNil)
	assertPostgresStart(c, node4)
	defer node4.Stop()

	// wait for cluster to come up
	node1Conn := connect(c, node1, "postgres")
	defer node1Conn.Close()
	node4Conn := connect(c, node4, "postgres")
	defer node4Conn.Close()
	waitReadWrite(c, node1Conn)
	createTable(c, node1Conn)
	waitRow(c, node4Conn, 1)
	node4Conn.Close()

	// remove first async
	c.Assert(node3.Stop(), IsNil)
	// reconfigure second async
	err = node4.Reconfigure(pgConfig(state.RoleAsync, node2, nil))
	c.Assert(err, IsNil)
	// run query
	node4Conn = connect(c, node4, "postgres")
	defer node4Conn.Close()
	insertRow(c, node1Conn, 2)
	waitRow(c, node4Conn, 2)
	node4Conn.Close()

	// remove sync and promote node4 to sync
	c.Assert(node2.Stop(), IsNil)
	err = node1.Reconfigure(pgConfig(state.RolePrimary, nil, node4))
	c.Assert(err, IsNil)
	err = node4.Reconfigure(pgConfig(state.RoleSync, node1, nil))
	c.Assert(err, IsNil)

	waitReadWrite(c, node1Conn)
	insertRow(c, node1Conn, 3)
	node4Conn = connect(c, node4, "postgres")
	defer node4Conn.Close()
	waitRow(c, node4Conn, 3)
}

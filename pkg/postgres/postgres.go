package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/attempt"
	"github.com/randy-girard/flynn/pkg/dialer"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
)

const (
	InvalidTextRepresentation = "22P02"
	CheckViolation            = "23514"
	UniqueViolation           = "23505"
	RaiseException            = "P0001"
	ForeignKeyViolation       = "23503"
	ReadOnlySQLTransaction    = "25006"

	// postgresReconnectBudget caps how long we retry transient discoverd/DNS
	// failures before failing hard. Restarts normally settle sooner; callers
	// (process restart or clients) should retry rather than wedging minutes.
	postgresReconnectBudget = 90 * time.Second

	// leaderDialBudget allows longer waits inside each TCP dial than the initial
	// Open() retry loop: sirenia postgres updates can leave leader.* NXDOMAIN
	// for minutes while roles move.
	leaderDialBudget = 4 * time.Minute

	// postgresReadWriteBudget caps how long Wait blocks for the sirenia primary
	// to accept write transactions after a restart or failover.
	postgresReadWriteBudget = 5 * time.Minute

	// MaxPoolConnections is per process (pgx default is 5). The pool used to
	// be 20, which matched the entire platform role CONNECTION LIMIT, so a
	// 3-node controller (web×2 + worker×2 + scheduler omni×3) tried to open
	// 140 connections and setDeploymentDone failed with SQLSTATE 53300.
	// Tenant plugin isolation is a separate CONNECTION LIMIT on the plugin
	// appliance, not this pool.
	MaxPoolConnections = 5
)

var readWritePollInterval = 100 * time.Millisecond

type Conf struct {
	Discoverd *discoverd.Client
	Service   string
	User      string
	Password  string
	Database  string

	// IdleTxTimeout ends the session of a transaction that does nothing for this long,
	// which gives its locks free. 0 is no limit.
	IdleTxTimeout time.Duration

	// AppName is the application_name of the connections, "" for none.
	AppName string

	// SingletonCluster is set by Wait from discoverd service meta when the
	// cluster runs in Sirenia singleton mode (typical single-host Flynn). It is
	// informational; leader host selection uses discoverd whenever leader.* DNS
	// is unavailable (not only for singleton clusters) so the controller can
	// reach Postgres while discoverd DNS catches up.
	SingletonCluster bool
}

var connectAttempts = attempt.Strategy{
	Min:   5,
	Total: postgresReconnectBudget,
	Delay: 300 * time.Millisecond,
}

// listenAttempts retries acquiring a dedicated connection for LISTEN after the
// pool was opened (e.g. controller EventListener). Unlike postgres.Wait at
// startup, a plain ConnPool.Acquire fails immediately when discoverd DNS for
// leader.<service>.discoverd returns NXDOMAIN during sirenia/postgres restarts.
var listenAttempts = attempt.Strategy{
	Min:   5,
	Total: postgresReconnectBudget,
	Delay: 300 * time.Millisecond,
}

// leaderDialAttempts retries a single net.Dial while leader DNS or the primary
// socket is unsettled (common during postgres appliance updates).
var leaderDialAttempts = attempt.Strategy{
	Min:   10,
	Total: leaderDialBudget,
	Delay: 400 * time.Millisecond,
}

func isTransientLeaderDialErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	if err == pgx.ErrDeadConn {
		return true
	}
	msg := strings.ToLower(err.Error())
	if dnerr, ok := err.(*net.DNSError); ok && dnerr.IsTemporary {
		return true
	}
	if dnerr, ok := err.(*net.DNSError); ok && dnerr.IsNotFound {
		return true
	}
	return strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "temporary failure") ||
		strings.Contains(msg, "server misbehaving") ||
		strings.Contains(msg, "context deadline exceeded")
}

// IsTransientLeaderDialErr reports whether err is retryable connectivity while
// discoverd DNS or sirenia-managed postgres is restarting (dead connections,
// NXDOMAIN, abrupt EOF from the remote, etc.).
func IsTransientLeaderDialErr(err error) bool {
	return isTransientLeaderDialErr(err)
}

var leaderDNSWait = attempt.Strategy{
	Min:   5,
	Total: postgresReconnectBudget,
	Delay: 400 * time.Millisecond,
}

// waitUntilPostgresResolvable blocks until connections can be established using
// postgresLeaderHost: either leader.<service>.discoverd resolves, or (singleton
// cluster only) discoverd reports a TCP leader instance with a literal IP so
// we are not stuck on NXDOMAIN on single-node setups where DNS trails HTTP state.
func waitUntilPostgresResolvable(conf *Conf) {
	fqdn := fmt.Sprintf("leader.%s.discoverd", conf.Service)
	_ = leaderDNSWait.Run(func() error {
		if _, err := net.LookupHost(fqdn); err == nil {
			return nil
		}
		if discoverdLeaderIPKnown(conf) {
			return nil
		}
		return fmt.Errorf("postgres leader not yet resolvable (DNS or discoverd)")
	})
}

func discoverdLeaderIPKnown(conf *Conf) bool {
	inst, err := conf.Discoverd.Service(conf.Service).Leader()
	if err != nil || inst == nil || inst.Addr == "" {
		return false
	}
	return net.ParseIP(inst.Host()) != nil
}

// postgresLeaderHost chooses the TCP host for pgx. Prefer the leader FQDN
// when discoverd DNS resolves it; otherwise use the discoverd-reported primary
// address (IP) so we can connect while leader.* DNS is missing or stale.
// retryingLeaderDial calls this on every dial attempt, so failover updates
// from discoverd are picked up without pinning an old address in the pool.
func postgresLeaderHost(conf *Conf) string {
	fqdn := fmt.Sprintf("leader.%s.discoverd", conf.Service)
	if _, err := net.LookupHost(fqdn); err == nil {
		return fqdn
	}
	if inst, err := conf.Discoverd.Service(conf.Service).Leader(); err == nil && inst != nil {
		if h := inst.Host(); net.ParseIP(h) != nil {
			return h
		}
	}
	return fqdn
}

// retryingLeaderDial returns a pgx.DialFunc that re-resolves the sirenia leader
// on every attempt (FQDN or singleton discoverd IP) and retries transient DNS /
// TCP failures. The address pgx passes through is only used for the port.
func retryingLeaderDial(conf *Conf) pgx.DialFunc {
	d := dialer.Database()
	return func(network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		var conn net.Conn
		dialErr := leaderDialAttempts.RunWithValidator(func() error {
			host := postgresLeaderHost(conf)
			tcpAddr := net.JoinHostPort(host, port)
			c, err := d.Dial(network, tcpAddr)
			if err != nil {
				return err
			}
			conn = c
			return nil
		}, isTransientLeaderDialErr)
		if dialErr != nil {
			return nil, dialErr
		}
		return conn, nil
	}
}

func New(connPool *pgx.ConnPool, conf *Conf) *DB {
	return &DB{ConnPool: connPool, conf: conf}
}

func Wait(conf *Conf, afterConn func(*pgx.Conn) error) *DB {
	if conf == nil {
		conf = confFromEnv()
	}
	if conf.Discoverd == nil {
		conf.Discoverd = discoverd.DefaultClient
	}

	metaReady := false
	if meta, err := conf.Discoverd.Service(conf.Service).GetMeta(); err == nil && meta != nil {
		if singleton, ok := sireniaMetaReady(meta.Data); ok {
			conf.SingletonCluster = singleton
			metaReady = true
		}
	}

	if !metaReady {
		// Retry watching the discoverd service to handle transient unavailability
		// during updates (e.g. when discoverd containers are being replaced and
		// DNS resolution temporarily fails).
		var watchAttempts = attempt.Strategy{
			Total: 2 * time.Minute,
			Delay: time.Second,
		}
		var watchStream interface{ Close() error }
		var events chan *discoverd.Event
		err := watchAttempts.Run(func() error {
			events = make(chan *discoverd.Event)
			var err error
			watchStream, err = conf.Discoverd.Service(conf.Service).Watch(events)
			return err
		})
		if err != nil {
			shutdown.Fatal(err)
		}
		// wait for service meta that has sync or singleton primary
		for e := range events {
			if e.Kind&discoverd.EventKindServiceMeta == 0 || e.ServiceMeta == nil || len(e.ServiceMeta.Data) == 0 {
				continue
			}
			state := &state.State{}
			json.Unmarshal(e.ServiceMeta.Data, state)
			if state.Singleton || state.Sync != nil {
				conf.SingletonCluster = state.Singleton
				break
			}
		}
		watchStream.Close()
		// TODO(titanous): handle discoverd disconnection
	}

	waitUntilPostgresResolvable(conf)

	// retry here as authentication may fail if DB is still
	// starting up.
	// TODO(jpg): switch this to use pgmanager to check if user
	// exists, we can also check for r/w with pgmanager
	var db *DB
	var err error
	err = connectAttempts.Run(func() error {
		db, err = Open(conf, afterConn)
		return err
	})
	if err != nil {
		panic(err)
	}
	for deadline := time.Now().Add(postgresReadWriteBudget); time.Now().Before(deadline); {
		var readonly string
		// wait until read-write transactions are allowed
		if err := db.QueryRow("SHOW default_transaction_read_only").Scan(&readonly); err == nil && readonly == "off" {
			return db
		}
		time.Sleep(readWritePollInterval)
	}
	panic(fmt.Errorf("timed out after %s waiting for postgres to accept write transactions", postgresReadWriteBudget))
}

func Open(conf *Conf, afterConn func(*pgx.Conn) error) (*DB, error) {
	host := postgresLeaderHost(conf)
	connConfig := pgx.ConnConfig{
		Host:     host,
		User:     conf.User,
		Database: conf.Database,
		Password: conf.Password,
		Dial:     retryingLeaderDial(conf),

		RuntimeParams: sessionSettings(conf),
	}
	connPool, err := pgx.NewConnPool(pgx.ConnPoolConfig{
		ConnConfig:     connConfig,
		AfterConnect:   afterConn,
		MaxConnections: MaxPoolConnections,
		AcquireTimeout: 30 * time.Second,
	})
	db := &DB{ConnPool: connPool, conf: conf, dialHost: host, connConfig: &connConfig}
	return db, err
}

// sessionSettings are what each connection of conf sets at its start.
func sessionSettings(conf *Conf) map[string]string {
	s := map[string]string{}
	if conf.AppName != "" {
		s["application_name"] = conf.AppName
	}
	if conf.IdleTxTimeout > 0 {
		s["idle_in_transaction_session_timeout"] = strconv.FormatInt(conf.IdleTxTimeout.Milliseconds(), 10)
	}
	return s
}

type DB struct {
	*pgx.ConnPool
	conf       *Conf
	dialHost   string // TCP host baked into ConnPool ConnConfig.Host at Open()
	connConfig *pgx.ConnConfig

	// Value belongs to whoever opened the database. Its transactions have it too.
	Value interface{}
}

// QueryOutsidePool runs a query for somebody who may hold connections of the pool
// already: were the pool empty, all of them could wait for each other. It uses a
// connection of its own, or the pool when the database was not opened by Open.
func (db *DB) QueryOutsidePool(query string, row func(*pgx.Rows) error) error {
	q := db.Query
	if db.connConfig != nil {
		conn, err := pgx.Connect(*db.connConfig)
		if err != nil {
			return err
		}
		defer conn.Close()
		q = conn.Query
	}
	rows, err := q(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// DialHost returns the pg host this pool opens connections to (set at Open).
func (db *DB) DialHost() string {
	if db == nil {
		return ""
	}
	return db.dialHost
}

// resetOnReadOnly drops every pooled connection when err is
// read_only_sql_transaction (25006): the connection reached a peer that is
// read-only now (the old primary after a failover), while a new connection
// dials the current leader. Connections in use close when they are
// released. Without this the pool kept writing to the old primary until the
// connection died, about a minute after a failover (NEW-46).
func (db *DB) resetOnReadOnly(err error) error {
	if err != nil && db != nil && db.ConnPool != nil && IsPostgresCode(err, ReadOnlySQLTransaction) {
		db.ConnPool.Reset()
	}
	return err
}

// watchRows resets the pool when rows end with a read-only error. It runs
// before the pool releases the connection, so that one is closed too.
func (db *DB) watchRows(rows *pgx.Rows) {
	if rows != nil {
		rows.AfterClose(func(r *pgx.Rows) { db.resetOnReadOnly(r.Err()) })
	}
}

func (db *DB) Exec(query string, args ...interface{}) error {
	_, err := db.ConnPool.Exec(query, args...)
	return db.resetOnReadOnly(err)
}

func (db *DB) Query(query string, args ...interface{}) (*pgx.Rows, error) {
	rows, err := db.ConnPool.Query(query, args...)
	if err != nil {
		db.resetOnReadOnly(err)
		return rows, err
	}
	db.watchRows(rows)
	return rows, nil
}

func (db *DB) ExecRetry(query string, args ...interface{}) error {
	retries := 0
	max := 30
	for {
		_, err := db.ConnPool.Exec(query, args...)
		if err == pgx.ErrDeadConn && retries < max {
			retries++
			time.Sleep(1 * time.Second)
			continue
		}
		return db.resetOnReadOnly(err)
	}
}

type Scanner interface {
	Scan(...interface{}) error
}

func (db *DB) QueryRow(query string, args ...interface{}) Scanner {
	rows, _ := db.Query(query, args...)
	return rowErrFixer{(*pgx.Row)(rows)}
}

func (db *DB) Begin() (*DBTx, error) {
	tx, err := db.ConnPool.Begin()
	return &DBTx{tx, db}, err
}

type DBTx struct {
	*pgx.Tx
	db *DB
}

// DB is the database of the transaction.
func (tx *DBTx) DB() *DB { return tx.db }

func (tx *DBTx) Exec(query string, args ...interface{}) error {
	_, err := tx.Tx.Exec(query, args...)
	return tx.db.resetOnReadOnly(err)
}

func (tx *DBTx) Query(query string, args ...interface{}) (*pgx.Rows, error) {
	rows, err := tx.Tx.Query(query, args...)
	if err != nil {
		tx.db.resetOnReadOnly(err)
		return rows, err
	}
	tx.db.watchRows(rows)
	return rows, nil
}

func (tx *DBTx) QueryRow(query string, args ...interface{}) Scanner {
	rows, _ := tx.Query(query, args...)
	return rowErrFixer{(*pgx.Row)(rows)}
}

func (tx *DBTx) Commit() error {
	return tx.db.resetOnReadOnly(tx.Tx.Commit())
}

type rowErrFixer struct {
	s Scanner
}

func (f rowErrFixer) Scan(args ...interface{}) error {
	err := f.s.Scan(args...)
	if e, ok := err.(pgx.PgError); ok && e.Code == InvalidTextRepresentation && e.File == "uuid.c" && e.Routine == "string_to_uuid" {
		// invalid input syntax for uuid
		err = pgx.ErrNoRows
	}
	return err
}

func IsUniquenessError(err error, constraint string) bool {
	if e, ok := err.(pgx.PgError); ok && e.Code == UniqueViolation {
		return constraint == "" || constraint == e.ConstraintName
	}
	return false
}

func IsPostgresCode(err error, code string) bool {
	if e, ok := err.(pgx.PgError); ok && e.Code == code {
		return true
	}
	return false
}

// confFromEnv is Wait(nil): libpq PG* vars, then DATABASE_URL. Resource
// attachments no longer copy PGUSER onto the app (MergeAttachment keeps
// connection info in *_URL), so blobstore/controller must read DATABASE_URL
// or they connect as the container user (root) and panic on 28P01.
// ConfFromEnv is the database that the environment of the app names.
func ConfFromEnv() *Conf { return confFromEnv() }

func confFromEnv() *Conf {
	conf := &Conf{
		Service:  os.Getenv("FLYNN_POSTGRES"),
		User:     os.Getenv("PGUSER"),
		Password: os.Getenv("PGPASSWORD"),
		Database: os.Getenv("PGDATABASE"),
	}
	fillConfFromDatabaseURL(conf, envDatabaseURL())
	return conf
}

func envDatabaseURL() string {
	for _, k := range []string{"DATABASE_URL", "POSTGRES_URL"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func fillConfFromDatabaseURL(conf *Conf, raw string) {
	if conf == nil {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return
	}
	if conf.User == "" {
		conf.User = u.User.Username()
	}
	if conf.Password == "" {
		if p, ok := u.User.Password(); ok {
			conf.Password = p
		}
	}
	if conf.Database == "" {
		db := strings.TrimPrefix(u.Path, "/")
		if i := strings.IndexByte(db, '/'); i >= 0 {
			db = db[:i]
		}
		conf.Database = db
	}
	if conf.Service == "" {
		conf.Service = serviceFromPostgresHost(u.Hostname())
	}
}

func serviceFromPostgresHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".discoverd")
	return strings.TrimPrefix(host, "leader.")
}

// sireniaMetaReady reports whether discoverd postgres service metadata indicates
// the sirenia cluster has a primary ready for connections.
func sireniaMetaReady(data []byte) (singleton bool, ok bool) {
	if len(data) == 0 {
		return false, false
	}
	st := &state.State{}
	if err := json.Unmarshal(data, st); err != nil {
		return false, false
	}
	if st.Singleton || st.Sync != nil {
		return st.Singleton, true
	}
	return false, false
}

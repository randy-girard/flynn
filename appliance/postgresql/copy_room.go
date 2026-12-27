package postgresql

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/jackc/pgx"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
	"golang.org/x/sys/unix"
)

// copyWALRoom is added to the size of the databases: pg_basebackup also stores the WAL
// that the upstream writes during the copy.
const copyWALRoom = 1 << 30

// copyRetryDelay is the pause before a copy into an emptied data directory runs again.
var copyRetryDelay = 10 * time.Second

// makeRoomForCopy empties the data directory of an async when the volume cannot hold it
// and the new copy at once (NEW-251): each copy failed when the volume was full, and
// began again, so no database above half the volume (20 GiB) could be updated. The data
// of an async that needs a copy is out of date, and the primary and the sync have it.
// A sync keeps its data: it can be the only other copy. superseded is closed when the
// peer gets another upstream.
func (p *Process) makeRoomForCopy(log log15.Logger, upstream *discoverd.Instance, superseded <-chan struct{}) error {
	if entries, err := os.ReadDir(p.dataDir); err != nil || len(entries) == 0 {
		return nil
	}
	size, err := p.databaseSize(upstream)
	if err != nil {
		log.Warn("cannot ask the upstream for its size, so the copy goes next to the old data", "err", err)
		return nil
	}
	var fs unix.Statfs_t
	if err := p.statfs(filepath.Dir(p.dataDir), &fs); err != nil {
		log.Warn("cannot read the free space of the volume, so the copy goes next to the old data", "err", err)
		return nil
	}
	need, free, total := size+copyWALRoom, int64(fs.Bavail)*int64(fs.Bsize), int64(fs.Blocks)*int64(fs.Bsize)
	if free >= need {
		return nil
	}
	if need > total {
		// Unless the file system compresses the data, the copy fails too.
		log.Warn("the volume is smaller than the databases of the upstream, so the copy goes next to the old data", "need_mib", need>>20, "volume_mib", total>>20)
		return nil
	}
	if ok, reason := upstreamOnline(p.upstreamStatus(upstream.Addr)); !ok {
		return fmt.Errorf("no room for a copy next to the old data, which stays while the upstream has no good copy: %s", reason)
	}
	select {
	case <-superseded:
		return errBasebackupSuperseded
	default:
	}
	if p.stopped() {
		return errors.New("stopped")
	}
	if state.Role(p.wantedRole.Load()) != state.RoleAsync && p.dataDirInitialized() {
		return fmt.Errorf("no room for a copy of the upstream next to the old data, which only an async gives up: %d MiB needed, %d MiB free", need>>20, free>>20)
	}
	log.Warn("no room for the copy next to the old data, so the old data is deleted first", "need_mib", need>>20, "free_mib", free>>20)
	return p.clearDataDir()
}

// retryCopy makes the copy again if the data directory is empty: there is nothing that
// Postgres can start on, and sirenia sends no new configuration. It needs mtx.
func (p *Process) retryCopy() {
	if p.dataDirInitialized() || p.stopped() {
		return
	}
	p.setNeedsReseed(true)
	time.AfterFunc(copyRetryDelay, func() {
		p.mtx.Lock()
		empty := !p.dataDirInitialized()
		p.mtx.Unlock()
		if empty {
			p.reseedAfterWALRecycle()
		}
	})
}

func (p *Process) upstreamDatabaseSize(upstream *discoverd.Instance) (size int64, err error) {
	port, err := strconv.ParseUint(upstream.Port(), 10, 16)
	if err != nil {
		return 0, err
	}
	conn, err := pgx.Connect(pgx.ConnConfig{
		Host: upstream.Host(), Port: uint16(port), User: "flynn", Password: p.password, Database: "postgres",
		Dial: func(network, addr string) (net.Conn, error) {
			c, err := net.DialTimeout(network, addr, 5*time.Second)
			if err == nil {
				err = c.SetDeadline(time.Now().Add(30 * time.Second)) // one short query
			}
			return c, err
		},
	})
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	err = conn.QueryRow("SELECT COALESCE(sum(pg_database_size(oid)), 0)::bigint FROM pg_database").Scan(&size)
	return size, err
}

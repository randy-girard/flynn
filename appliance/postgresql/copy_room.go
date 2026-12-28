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
const copyRetryDelay = 10 * time.Second

// makeRoomForCopy empties the data directory when the volume cannot hold it and the new
// copy at once (NEW-251): each copy failed when the volume was full, and began again, so no
// database above half the volume (20 GiB) could be updated. The data of an async that needs
// a copy is out of date, and the primary and the sync have it.
//
// The primary takes no writes without its sync, so a sync must not stop here for ever
// (CORE-105). Its data is repaired in place, and then there is nothing to copy (rewound).
// If that is not possible, it gives up its data only when the async has a copy as well.
// superseded is closed when the peer gets another upstream.
func (p *Process) makeRoomForCopy(log log15.Logger, upstream *discoverd.Instance, superseded <-chan struct{}) (rewound bool, err error) {
	if entries, err := os.ReadDir(p.dataDir); err != nil || len(entries) == 0 {
		return false, nil
	}
	size, err := p.databaseSize(upstream)
	if err != nil {
		log.Warn("cannot ask the upstream for its size, so the copy goes next to the old data", "err", err)
		return false, nil
	}
	var fs unix.Statfs_t
	if err := p.statfs(filepath.Dir(p.dataDir), &fs); err != nil {
		log.Warn("cannot read the free space of the volume, so the copy goes next to the old data", "err", err)
		return false, nil
	}
	need, free, total := size+copyWALRoom, int64(fs.Bavail)*int64(fs.Bsize), int64(fs.Blocks)*int64(fs.Bsize)
	if free >= need {
		return false, nil
	}
	if need > total {
		// Unless the file system compresses the data, the copy fails too.
		log.Warn("the volume is smaller than the databases of the upstream, so the copy goes next to the old data", "need_mib", need>>20, "volume_mib", total>>20)
		return false, nil
	}
	// keeps is true for a sync with data that is its own: it can be the only other copy.
	mayChange := func() (keeps bool, err error) {
		status, err := p.upstreamStatus(upstream.Addr)
		if ok, reason := upstreamOnline(status, err); !ok {
			return false, fmt.Errorf("no room for a copy next to the old data, which stays while the upstream has no good copy: %s", reason)
		}
		select {
		case <-superseded:
			return false, errBasebackupSuperseded
		default:
		}
		if p.stopped() {
			return false, errors.New("stopped")
		}
		keeps = state.Role(p.wantedRole.Load()) != state.RoleAsync && p.dataDirInitialized()
		if keeps && (status.Peer == nil || status.Peer.Role != state.RolePrimary) {
			return false, errors.New("no room for a copy next to the old data, which a sync keeps while its upstream is not the primary")
		}
		return keeps, nil
	}
	keeps, err := mayChange()
	if err != nil {
		return false, err
	}
	if keeps {
		// A rewind that ends halfway costs the data, like a delete.
		rewindErr := p.rewind(log, upstream, superseded, func(mib int64) error {
			if ok, reason := p.asyncHasCopy(); !ok && free>>20 <= mib {
				return fmt.Errorf("the repair can need %d MiB and has %d MiB, and the async has no copy (%s)", mib, free>>20, reason)
			}
			return nil
		})
		if rewindErr == nil {
			return true, nil
		}
		log.Warn("the old data cannot be repaired", "err", rewindErr)
		// That took some time.
		if keeps, err = mayChange(); err != nil {
			return false, err
		}
		if keeps {
			if ok, reason := p.asyncHasCopy(); !ok {
				return false, fmt.Errorf("no room for a copy of the upstream next to the old data, which a sync gives up only when the async has a copy (%s): %d MiB needed, %d MiB free; give the volume more room; %s",
					reason, need>>20, free>>20, rewindErr)
			}
		}
	}
	log.Warn("no room for the copy next to the old data, so the old data is deleted first", "need_mib", need>>20, "free_mib", free>>20)
	return false, p.clearDataDir()
}

// asyncHasCopy reports whether the peer behind this sync runs on data of its own.
func (p *Process) asyncHasCopy() (bool, string) {
	cfg := p.config()
	if cfg == nil || cfg.Downstream == nil {
		return false, "there is none"
	}
	return upstreamOnline(p.upstreamStatus(cfg.Downstream.Addr))
}

// retryCopy makes the copy again if the data directory is empty: there is nothing that
// Postgres can start on, and sirenia sends no new configuration. It needs mtx.
func (p *Process) retryCopy() {
	if p.dataDirInitialized() || p.stopped() {
		return
	}
	p.setNeedsReseed(true)
	time.AfterFunc(p.copyRetryDelay, func() {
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

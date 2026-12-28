package postgresql

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/inconshreveable/log15"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/sirenia/client"
)

// rewind takes the data directory back to the point where it and the upstream parted, and
// brings only the pages that changed since then (CORE-105). A sync that has WAL which the
// primary never had cannot follow it, and the primary takes no writes without its sync. A
// new copy needs room for a second database; this needs almost none.
//
// When it returns an error, the data directory is as good as before, or empty: pg_rewind
// changes files in place, so data that it left half done is of no use. enough is asked
// first, with the most that it can write in MiB. pg_rewind refuses data that Postgres wrote
// without wal_log_hints.
func (p *Process) rewind(log log15.Logger, upstream *discoverd.Instance, superseded <-chan struct{}, enough func(mib int64) error) error {
	log = log.New("fn", "rewind")
	p.basebackup.Store(&client.BasebackupProgress{UpdatedAt: time.Now().UTC()})
	defer p.basebackup.Store(nil)

	if err := p.finishRecovery(log, superseded); err != nil {
		return err
	}
	out, err := p.runRewind(p.runCmdUntil, upstream, superseded, "--dry-run")
	if err != nil {
		return fmt.Errorf("pg_rewind cannot repair the data: %s", err)
	}
	if strings.Contains(out, "no rewind required") {
		return errors.New("pg_rewind cannot repair the data: it has not parted from the upstream")
	}
	m := rewindSize.FindStringSubmatch(out)
	if m == nil {
		return errors.New("pg_rewind does not say how much it has to write")
	}
	mib, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return err
	}
	if err := enough(mib); err != nil {
		return err
	}

	log.Warn("no room for a copy next to the old data, so the old data is taken back to where it parted from the upstream")
	// Without the marker no standby starts on the data. The upstream's own one comes with the
	// rewind, and the caller writes ours. From here neither a new upstream nor a stop ends the
	// command: the data would be lost, and an upstream that is away ends it by itself. A host
	// that kills the job first leaves data without a marker, and then the next start copies.
	if err := os.Remove(p.sireniaIDMarkerPath()); err != nil {
		return err
	}
	if _, err := p.runRewind(p.runCmdToTheEnd, upstream, nil); err != nil {
		if clearErr := p.clearDataDir(); clearErr != nil {
			log.Error("error deleting the data that pg_rewind left half done", "err", clearErr)
		}
		return fmt.Errorf("pg_rewind stopped halfway: %s", err)
	}
	log.Info("the data follows the upstream again")
	return nil
}

// rewindSize is the line that pg_rewind --progress prints before it changes something.
var rewindSize = regexp.MustCompile(`need to copy (\d+) MB`)

func (p *Process) runRewind(run func(*exec.Cmd, func() error) error, upstream *discoverd.Instance, superseded <-chan struct{}, args ...string) (string, error) {
	cmd := exec.Command(p.binPath("pg_rewind"), append([]string{
		"--target-pgdata", p.dataDir,
		"--source-server", fmt.Sprintf("host=%s port=%s user=flynn dbname=postgres %s", upstream.Host(), upstream.Port(), basebackupConnTimeouts),
		"--progress",
	}, args...)...)
	cmd.Env = append(envWithPGPassword(os.Environ(), p.password), "LC_ALL=C")
	var out bytes.Buffer
	activity := &activityWriter{}
	activity.touch()
	cmd.Stderr = io.MultiWriter(os.Stderr, activity, &out)
	err := run(cmd, func() error {
		select {
		case <-superseded:
			return errBasebackupSuperseded
		default:
		}
		if idle := activity.idle(); idle > basebackupStallTimeout {
			return fmt.Errorf("pg_rewind made no progress for %s", idle.Round(time.Second))
		}
		return nil
	})
	if err != nil && !errors.Is(err, errBasebackupSuperseded) {
		if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); lines[len(lines)-1] != "" {
			err = fmt.Errorf("%s: %s", err, lines[len(lines)-1])
		}
	}
	return out.String(), err
}

// recoverySettled is how long the replay must stand still to be at the end of the WAL.
var recoverySettled = 2 * time.Second

// finishRecoveryTimeout is for all of it. The next attempt goes on where this one ended.
const finishRecoveryTimeout = 30 * time.Minute

// finishRecovery replays what a server that did not stop cleanly left in its WAL. pg_rewind
// asks for that, and does it itself only when it is not a dry run.
//
// The server that does it is a standby without an upstream, because a standby adds nothing to
// the WAL. pg_rewind, and every other server, writes a checkpoint at the end. Data that is only
// behind has not parted from the upstream before that, and could not follow it afterwards.
func (p *Process) finishRecovery(log log15.Logger, superseded <-chan struct{}) error {
	data, err := p.controlData()
	if err != nil {
		return err
	}
	if s := data["Database cluster state"]; s == "shut down" || s == "shut down in recovery" {
		return nil
	}
	log.Info("replaying the WAL of a server that did not stop cleanly")
	if err := p.createStandbySignal(); err != nil {
		return err
	}
	// Not the latest one, which is perhaps the timeline of the upstream: this data has parted
	// from it. What the standby followed last can be newer than its last checkpoint.
	timeline := "current"
	if last := data["Min recovery ending loc's timeline"]; last != "" && last != "0" && last != data["Latest checkpoint's TimeLineID"] {
		timeline = last
	}
	os.Remove(p.dataPath("postmaster.pid"))
	cmd := exec.Command(p.binPath("postgres"), "-D", p.dataDir,
		"-c", "listen_addresses=127.0.0.1", "-c", "hot_standby=on",
		"-c", "primary_conninfo=", "-c", "restore_command=", "-c", "recovery_target_timeline="+timeline)
	var last string
	var moved time.Time
	start, done := time.Now(), false
	err = p.runCmdUntil(cmd, func() error {
		select {
		case <-superseded:
			return errBasebackupSuperseded
		default:
		}
		if time.Since(start) > finishRecoveryTimeout {
			return fmt.Errorf("not done after %s", finishRecoveryTimeout)
		}
		if done {
			return nil
		}
		// It takes connections when the data is consistent, and reads the rest of the WAL then.
		if lsn, err := p.replayedTo(); err != nil || lsn != last {
			last, moved = lsn, time.Now()
		} else if time.Since(moved) >= recoverySettled {
			done = true
			return cmd.Process.Signal(syscall.SIGINT) // a fast shutdown
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("cannot replay the WAL: %s", err)
	}
	return nil
}

// controlData is what pg_controldata prints, by name.
func (p *Process) controlData() (map[string]string, error) {
	cmd := exec.Command(p.binPath("pg_controldata"), "-D", p.dataDir)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("cannot read the state of the data: %s", err)
	}
	data := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		if name, value, ok := strings.Cut(line, ":"); ok {
			data[name] = strings.TrimSpace(value)
		}
	}
	return data, nil
}

// localReplay is how far the standby of this process has replayed its WAL.
func (p *Process) localReplay() (lsn string, err error) {
	pool, err := newLocalPool(p.port)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	err = pool.QueryRow("SELECT COALESCE(pg_last_wal_replay_lsn()::text, '')").Scan(&lsn)
	return lsn, err
}

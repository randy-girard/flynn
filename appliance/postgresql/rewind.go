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
func (p *Process) rewind(log log15.Logger, upstream *discoverd.Instance, superseded <-chan struct{}, enough func(mib int64) error) (err error) {
	log = log.New("fn", "rewind")
	p.basebackup.Store(&client.BasebackupProgress{UpdatedAt: time.Now().UTC()})
	defer p.basebackup.Store(nil)

	// A single-user server does not run on a standby's data. Whoever starts Postgres on
	// this data again needs the file.
	if err := p.removeStandbySignal(); err != nil {
		return err
	}
	defer func() {
		if err != nil && p.dataDirInitialized() {
			if signalErr := p.createStandbySignal(); signalErr != nil {
				log.Error("error creating standby.signal", "err", signalErr)
			}
		}
	}()
	if err := p.finishRecovery(log); err != nil {
		return err
	}
	out, err := p.runRewind(upstream, superseded, "--dry-run")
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
	// Without the marker nothing starts on the data. The upstream's own one comes with the
	// rewind, and the caller writes ours. From here a new upstream does not end the command:
	// the data would be lost, and one that is away ends it by itself.
	if err := os.Remove(p.sireniaIDMarkerPath()); err != nil {
		return err
	}
	if _, err := p.runRewind(upstream, nil); err != nil {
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

func (p *Process) runRewind(upstream *discoverd.Instance, superseded <-chan struct{}, args ...string) (string, error) {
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
	err := p.runCmdUntil(cmd, func() error {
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

// finishRecovery replays what a server that did not stop cleanly left in its WAL. pg_rewind
// asks for that, and does it itself only when it is not a dry run.
func (p *Process) finishRecovery(log log15.Logger) error {
	cmd := exec.Command(p.binPath("pg_controldata"), "-D", p.dataDir)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("cannot read the state of the data: %s", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if name, value, _ := strings.Cut(line, ":"); name == "Database cluster state" {
			if s := strings.TrimSpace(value); s == "shut down" || s == "shut down in recovery" {
				return nil
			}
		}
	}
	log.Info("replaying the WAL of a server that did not stop cleanly")
	os.Remove(p.dataPath("postmaster.pid"))
	if err := p.runCmd(exec.Command(p.binPath("postgres"), "--single", "-D", p.dataDir, "template1")); err != nil {
		return fmt.Errorf("cannot replay the WAL: %s", err)
	}
	return nil
}

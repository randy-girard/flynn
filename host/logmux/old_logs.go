package logmux

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	// deletedAppLogAge is how long the files of a deleted app stay after its last line. It
	// is the default of LOG_BUFFER_TTL: no aggregator gets older lines.
	deletedAppLogAge = 7 * 24 * time.Hour
	// rotatedLogAge is how long logrotate keeps its copies. It leaves those of a file that
	// is gone, or that its rule does not name any more.
	rotatedLogAge = 14 * 24 * time.Hour
)

// appLogFileName matches every file of an app: the current one, lumberjack's backup
// (<id>-<time>.log), and the copies that logrotate made of either.
var appLogFileName = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(-[^/]*)?\.log(\.[0-9]+(\.gz)?)?$`)

// watchOldLogs removes the log files of deleted apps, now and then, until stop is closed.
func (sm *SinkManager) watchOldLogs(stop <-chan struct{}) {
	// A host that starts with its cluster cannot ask the controller yet.
	for wait := 15 * time.Minute; ; wait = 6 * time.Hour {
		select {
		case <-stop:
			return
		case <-time.After(wait):
			sm.removeOldLogs()
		}
	}
}

func (sm *SinkManager) removeOldLogs() {
	log := sm.logger.New("fn", "removeOldLogs")
	asked := time.Now()
	known, err := sm.knownApps()
	if err != nil {
		log.Info("app list unavailable, no app counts as deleted", "err", err)
	}
	files, err := ioutil.ReadDir(sm.mux.logDir)
	if err != nil {
		log.Error("error listing the log files", "err", err)
		return
	}
	newest := make(map[string]time.Time) // by app
	apps := files[:0]
	for _, f := range files {
		if !f.Mode().IsRegular() || !appLogFileName.MatchString(f.Name()) {
			continue
		}
		apps = append(apps, f)
		if app := f.Name()[:36]; f.ModTime().After(newest[app]) {
			newest[app] = f.ModTime()
		}
	}
	n, size := 0, int64(0)
	for _, f := range apps {
		app, ext := f.Name()[:36], filepath.Ext(f.Name())
		deleted := known != nil && !known[app] && newest[app].Before(asked.Add(-deletedAppLogAge)) && !sm.mux.writes(app)
		if !deleted && (ext == ".log" || f.ModTime().After(asked.Add(-rotatedLogAge)) || logrotated.MatchString(f.Name())) {
			continue
		}
		if err := os.Remove(filepath.Join(sm.mux.logDir, f.Name())); err != nil {
			log.Error("error removing an old log file", "file", f.Name(), "err", err)
			continue
		}
		n, size = n+1, size+f.Size()
	}
	if n > 0 {
		log.Info("removed old log files", "files", n, "bytes", size)
	}
}

// logrotated matches the copies that logrotate counts and removes itself.
var logrotated = regexp.MustCompile(`^.{36}\.log\.`)

// writes is whether a job of the app has its log file open.
func (m *Mux) writes(app string) bool {
	m.appLogsMtx.Lock()
	defer m.appLogsMtx.Unlock()
	return m.appLogs[app] != nil
}

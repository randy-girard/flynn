package logmux

import (
	"errors"
	"io/ioutil"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
)

// EDGE-87: nothing removed the files of a deleted app, 6 GB on one host.
func TestDeletedAppLogFilesAreRemovedAfterTTL(t *testing.T) {
	const (
		live  = "11111111-1111-4111-8111-111111111111"
		gone  = "22222222-2222-4222-8222-222222222222"
		fresh = "33333333-3333-4333-8333-333333333333"
		open  = "44444444-4444-4444-8444-444444444444"
		day   = 24 * time.Hour
	)
	for name, tc := range map[string]struct {
		known []string
		err   error
		want  []string // removed
	}{
		"the controller answers": {[]string{live}, nil, []string{
			gone + ".log", gone + "-2026-11-01T00-00-00.000.log", gone + ".log.1", gone + ".log.2.gz", live + "-2026-11-02T00-00-00.000.log.3.gz",
		}},
		"it does not":       {nil, errors.New("refused"), []string{live + "-2026-11-02T00-00-00.000.log.3.gz"}},
		"it knows no app":   {[]string{}, nil, []string{live + "-2026-11-02T00-00-00.000.log.3.gz"}},
		"all apps are live": {[]string{live, gone, fresh, open}, nil, []string{live + "-2026-11-02T00-00-00.000.log.3.gz"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]time.Duration{
				live + ".log":       30 * day, // quiet
				live + ".log.13.gz": 30 * day, // logrotate's
				live + "-2026-11-02T00-00-00.000.log.3.gz":    15 * day, // of a backup, from the old rule
				live + "-2026-11-03T00-00-00.000.log.1":       day,
				gone + ".log":                                 8 * day,
				gone + "-2026-11-01T00-00-00.000.log":         40 * day,
				gone + ".log.1":                               9 * day,
				gone + ".log.2.gz":                            10 * day,
				fresh + ".log":                                6 * day,
				fresh + ".log.2.gz":                           20 * day,
				open + ".log":                                 20 * day,
				"flynn-host.log":                              90 * day,
				"flynn-host.log.9.gz":                         90 * day,
				"notes-22222222-2222-4222-8222-222222222.txt": 90 * day,
			}
			var before []string
			for f, age := range files {
				p, at := filepath.Join(dir, f), time.Now().Add(-age)
				if err := ioutil.WriteFile(p, []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, at, at); err != nil {
					t.Fatal(err)
				}
				before = append(before, f)
			}
			if err := os.Mkdir(filepath.Join(dir, gone+".log.d"), 0700); err != nil {
				t.Fatal(err)
			}
			m := New("host", dir, log15.New())
			l := m.appLog(open) // a job still writes
			defer l.Release()
			sm := NewSinkManager("", m, nil, log15.New())
			sm.SetAppLister(func() ([]string, error) { return tc.known, tc.err })
			sm.removeOldLogs()
			var removed []string
			for _, f := range before {
				if _, err := os.Stat(filepath.Join(dir, f)); os.IsNotExist(err) {
					removed = append(removed, f)
				}
			}
			sort.Strings(removed)
			sort.Strings(tc.want)
			if got, want := strings.Join(removed, "\n"), strings.Join(tc.want, "\n"); got != want {
				t.Errorf("removed:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

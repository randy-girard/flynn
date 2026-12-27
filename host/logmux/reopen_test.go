package logmux

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
)

// syslogServer sends each line that it gets to the channel.
func syslogServer(t *testing.T) (string, <-chan string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	lines := make(chan string, 1000)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for s := bufio.NewScanner(c); s.Scan(); {
					lines <- s.Text()
				}
			}()
		}
	}()
	return "syslog://" + l.Addr().String(), lines
}

type noJobs struct{}

func (noJobs) GetJob(string) *host.ActiveJob { return nil }

func syslogSink(url string) *SinkInfo {
	cfg, _ := json.Marshal(ct.SyslogSinkConfig{URL: url, Format: ct.SyslogFormatNewline})
	return &SinkInfo{Kind: ct.SinkKindSyslog, Config: cfg}
}

// CORE-71: flynn-host closes the database for an update. When the update fails it opens
// it again, and every sink stayed off until the next restart.
func TestSinksWorkAfterTheDatabaseWasClosed(t *testing.T) {
	mux := newTestMux(t)
	logger := log15.New()
	logger.SetHandler(log15.DiscardHandler())
	path := filepath.Join(t.TempDir(), "sinks.bolt")
	sm := NewSinkManager(path, mux, noJobs{}, logger)
	if err := sm.OpenDB(); err != nil {
		t.Fatal(err)
	}
	urls, lines := map[string]string{}, map[string]<-chan string{}
	for _, name := range []string{"kept", "removed", "new"} {
		urls[name], lines[name] = syslogServer(t)
	}
	n := 0
	arrives := func(name string, limit time.Duration) bool {
		t.Helper()
		n++
		word := fmt.Sprintf("word-%d-", n)
		for end := time.Now().Add(limit); time.Now().Before(end); {
			mux.Write(logagg.MsgIDSystem, &Config{AppID: "app", HostID: "h", JobID: "h-1"}, word)
			select {
			case l := <-lines[name]:
				if strings.Contains(l, word) {
					return true
				}
			case <-time.After(20 * time.Millisecond):
			}
		}
		return false
	}
	for _, name := range []string{"kept", "removed"} {
		if err := sm.AddSink(name, syslogSink(urls[name])); err != nil {
			t.Fatal(err)
		}
		if !arrives(name, 10*time.Second) {
			t.Fatalf("setup: nothing comes to %s", name)
		}
	}

	if err := sm.CloseDB(); err != nil {
		t.Fatal(err)
	}
	// What discoverd says about the logaggregators meanwhile counts.
	sm.RemoveSink("removed")
	sm.AddSink("new", syslogSink(urls["new"]))
	if err := sm.OpenDB(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"kept", "new"} {
		if !arrives(name, 10*time.Second) {
			t.Errorf("nothing comes to %s", name)
		}
	}
	if arrives("removed", 500*time.Millisecond) {
		t.Error("a removed sink gets the log")
	}

	// The same after a restart, and a second close ends them again.
	if err := sm.CloseDB(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if arrives("kept", 500*time.Millisecond) {
		t.Error("a closed sink gets the log")
	}
	next := NewSinkManager(path, mux, noJobs{}, logger)
	if err := next.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer next.CloseDB()
	if len(next.sinks) != 2 || next.sinks["kept"] == nil || next.sinks["new"] == nil {
		t.Errorf("sinks after a restart: %v", next.sinks)
	}
}

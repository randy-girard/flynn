package pluginkit

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/logaggregator/utils"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
)

func isInstance(app string) bool { return strings.HasPrefix(app, "db-") }

type fakeLogClient struct {
	apps    map[string]string // name -> id
	jobs    map[string][]*ct.Job
	listErr error
	lists   []string
}

func (f *fakeLogClient) GetApp(ref string) (*ct.App, error) {
	if id, ok := f.apps[ref]; ok {
		return &ct.App{ID: id, Name: ref}, nil
	}
	return nil, ct.ErrNotFound
}

func (f *fakeLogClient) JobList(app string) ([]*ct.Job, error) {
	f.lists = append(f.lists, app)
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.jobs[app], nil
}

func TestTopologyApps(t *testing.T) {
	got := TopologyApps(isInstance, " db-a ", "app-one", "db-b", "db-a", "")
	if !reflect.DeepEqual(got, []string{"db-a", "db-b"}) {
		t.Fatalf("%v", got)
	}
	if TopologyApps(isInstance, "db-plugin-x"[3:], "") != nil {
		t.Fatal("no instance apps, nil")
	}
}

func TestRunningJob(t *testing.T) {
	c := &fakeLogClient{jobs: map[string][]*ct.Job{"db-a": {
		{Type: "web", State: ct.JobStateUp, UUID: "web1"},
		{Type: "db", State: ct.JobStateStopping, ID: "old"},
		{Type: "db", State: ct.JobStatePending, ID: "pending"},
		{Type: "db", State: ct.JobStateUp, ID: "up"},
	}}}
	if j := RunningJob(c, "db-a", "db"); j == nil || j.ID != "up" {
		t.Fatalf("up first: %+v", j)
	}
	c.jobs["db-a"] = c.jobs["db-a"][:3]
	if j := RunningJob(c, "db-a", "db"); j == nil || j.ID != "old" {
		t.Fatalf("else the first pending or stopping: %+v", j)
	}
	// A job without a type (older host) matches by its display name.
	c.jobs["db-a"] = []*ct.Job{{State: ct.JobStateStarting, ID: "named", Name: "db.7"}}
	if j := RunningJob(c, "db-a", "db"); j == nil || j.ID != "named" {
		t.Fatalf("by name: %+v", j)
	}
	c.jobs["db-a"] = []*ct.Job{{Type: "web", State: ct.JobStateUp}, {Type: "db", State: ct.JobStateDown}}
	if RunningJob(c, "db-a", "db") != nil {
		t.Fatal("no live instance job")
	}
	if RunningJob(&fakeLogClient{listErr: errors.New("x")}, "db-a", "db") != nil || RunningJob(nil, "db-a", "db") != nil || RunningJob(c, " ", "db") != nil {
		t.Fatal("errors are no job")
	}
}

func TestResourceLogMessageIsFlynnSystemLine(t *testing.T) {
	l := ResourceLog{Hostname: "db-plugin", ProcessName: "db"}
	msg := l.Message(&LogTarget{AppID: "app-uuid-1", JobID: "host-a-jobuuid", JobName: "db.2702", ProcessType: "db"}, "event#swap-start")
	if string(msg.AppName) != "app-uuid-1" || string(msg.Hostname) != "db-plugin" || string(msg.ProcID) != "db.host-a-jobuuid" {
		t.Fatalf("app %q host %q procid %q", msg.AppName, msg.Hostname, msg.ProcID)
	}
	if string(msg.MsgID) != string(logagg.MsgIDSystem) || utils.StreamType(msg) != logagg.StreamTypeSystem {
		t.Fatalf("msgid %q stream %s", msg.MsgID, utils.StreamType(msg))
	}
	parsed, err := rfc5424.Parse(msg.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sd, err := rfc5424.ParseStructuredData(parsed.StructuredData)
	if err != nil || sd == nil {
		t.Fatalf("sd %v %v", sd, err)
	}
	params := map[string]string{}
	for _, p := range sd.Params {
		params[string(p.Name)] = string(p.Value)
	}
	if params["job_name"] != "db.2702" || params["seq"] == "" {
		t.Fatalf("params %v", params)
	}
	// No job: the process name alone.
	if got := string(l.Message(&LogTarget{AppID: "a"}, "x").ProcID); got != "db" {
		t.Fatalf("procid %q", got)
	}
}

func TestResourceLogWriteSendsToEveryAggregator(t *testing.T) {
	c := &fakeLogClient{
		apps: map[string]string{"db-a": "app-id"},
		jobs: map[string][]*ct.Job{"app-id": {{Type: "db", State: ct.JobStateUp, ID: "h-j", Name: "db.1"}}},
	}
	var sent []string
	l := ResourceLog{
		Hostname: "db-plugin", ProcessName: "db", IsInstanceApp: isInstance,
		Addrs: func() []string { return []string{"a:1", "b:1"} },
		WriteAddr: func(addr string, p []byte) error {
			sent = append(sent, addr+"|"+string(p))
			if addr == "a:1" {
				return errors.New("down")
			}
			return nil
		},
	}
	if err := l.Write(c, "db-a", "  hello\n"); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 || !strings.Contains(sent[1], "app-id") || !strings.Contains(sent[1], "db.h-j") || !strings.HasSuffix(sent[1], "hello") {
		t.Fatalf("sent %q", sent)
	}
	// The app name is tried first, then its id.
	if !reflect.DeepEqual(c.lists, []string{"db-a", "app-id"}) {
		t.Fatalf("job lookups %v", c.lists)
	}

	l.WriteAddr = func(string, []byte) error { return errors.New("down") }
	if err := l.Write(c, "db-a", "x"); err == nil || err.Error() != "down" {
		t.Fatalf("every write failed: %v", err)
	}
	l.Addrs = func() []string { return nil }
	if err := l.Write(c, "db-a", "x"); err == nil {
		t.Fatal("no aggregator is an error")
	}
	// Not an instance app, an empty line or no client: nothing to do.
	for _, tc := range []struct {
		c    LogClient
		app  string
		line string
	}{{c, "shop", "x"}, {c, "db-a", " \n"}, {nil, "db-a", "x"}} {
		if err := l.Write(tc.c, tc.app, tc.line); err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

// Outside a job (tests, a laptop) there is no discoverd to ask; the lookup
// must not stall each topology note on a dial to the default address.
func TestLogaggregatorAddrsNeedsDiscoverd(t *testing.T) {
	t.Setenv("DISCOVERD", "")
	t.Setenv("DISCOVERD_AUTH_KEY", "")
	if got := LogaggregatorAddrs(); got != nil {
		t.Fatalf("%v", got)
	}
}

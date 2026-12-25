package tenantbackup

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// pgHost is the postgres plugin's host function: followers and deposed
// primaries are not backup sources.
func pgHost(hosts map[string]string) func(*ct.Resource) (string, bool) {
	return func(res *ct.Resource) (string, bool) {
		role := res.Env["FLYNN_POSTGRES_ROLE"]
		if role == "" {
			role = res.Env["POSTGRES_ROLE"]
		}
		if !PrimaryRole(role) {
			return "", false
		}
		return hosts[res.ID], true
	}
}

// From the postgres backup_schedule_test.go (planBackupPass).
func TestPlanSpreadsHostsAndSkipsFollowers(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	resources := []*ct.Resource{
		{ID: "b", Env: map[string]string{"FLYNN_POSTGRES_ROLE": "primary", "FLYNN_POSTGRES": "pg-b"}},
		{ID: "a", Env: map[string]string{"FLYNN_POSTGRES_ROLE": "primary", "FLYNN_POSTGRES": "pg-a"}},
		{ID: "c", Env: map[string]string{"FLYNN_POSTGRES": "pg-c"}},
		{ID: "f", Env: map[string]string{"FLYNN_POSTGRES_ROLE": "follower"}},
		{ID: "d", Env: map[string]string{"POSTGRES_ROLE": "deposed"}},
	}
	hosts := map[string]string{"a": "host-a", "b": "host-a", "c": "host-b", "f": "host-c", "d": "host-d"}
	got := Plan(now, resources, nil, map[string]bool{"b": true}, pgHost(hosts))
	if strings.Join(got, ",") != "c" {
		t.Fatalf("host-a is full, admitted %v", got)
	}
	one := pgHost(map[string]string{"a": "host-a", "b": "host-a"})
	if open := Plan(now, resources[:2], nil, nil, one); strings.Join(open, ",") != "a" {
		t.Fatalf("cap admitted %v", open)
	}
	notDue := Plan(now, resources[:1], map[string]Status{"b": {LastSuccessAt: now.Add(-time.Hour)}}, nil, one)
	if len(notDue) != 0 {
		t.Fatalf("fresh success was due: %v", notDue)
	}
}

func TestPlanSkipsRecentlyFailedResource(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	res := []*ct.Resource{{ID: "b", Env: map[string]string{"FLYNN_POSTGRES_ROLE": "primary"}}}
	host := func(*ct.Resource) (string, bool) { return "h", true }
	failed := map[string]Status{"b": {AttemptState: "failed", AttemptFinishedAt: now.Add(-time.Minute)}}
	if got := Plan(now, res, failed, nil, host); len(got) != 0 {
		t.Fatalf("retried a minute after failure: %v", got)
	}
	failed["b"] = Status{AttemptState: "failed", AttemptFinishedAt: now.Add(-RetryMax - time.Minute)}
	if got := Plan(now, res, failed, nil, host); len(got) != 1 {
		t.Fatalf("never retried: %v", got)
	}
}

type recordLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *recordLog) add(level, msg string, ctx []interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf("%s %s %v", level, msg, ctx))
}
func (l *recordLog) Error(msg string, ctx ...interface{}) { l.add("error", msg, ctx) }
func (l *recordLog) Warn(msg string, ctx ...interface{})  { l.add("warn", msg, ctx) }
func (l *recordLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type recordRuns struct {
	mu  sync.Mutex
	ids []string
}

func (r *recordRuns) run(id string) (Result, error) {
	r.mu.Lock()
	r.ids = append(r.ids, id)
	r.mu.Unlock()
	return Result{Timestamp: "20261111T120000Z", Skipped: []string{"odd-name"}}, nil
}

func (r *recordRuns) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

// From the postgres backup_schedule_test.go: only the lease holder dumps.
func TestPassSkipsFollowersOfTheLease(t *testing.T) {
	runs := &recordRuns{}
	log := &recordLog{}
	lists := 0
	s := &Scheduler{
		Service: "test-backup",
		Resources: func() ([]*ct.Resource, error) {
			lists++
			return []*ct.Resource{{ID: "a", Env: map[string]string{"FLYNN_POSTGRES_ROLE": "primary"}}}, nil
		},
		Statuses: func() (map[string]Status, error) { return map[string]Status{}, nil },
		Host:     func(*ct.Resource) (string, bool) { return "h", true },
		Run:      runs.run,
		Log:      log,
	}
	s.SetLeader(func() bool { return false })
	s.Pass(time.Now())
	// The runs of a pass start in the background.
	if got := runs.list(); lists != 0 || len(got) != 0 {
		t.Fatalf("follower of the lease listed resources %d times and dumped %v", lists, got)
	}
	s.SetLeader(func() bool { return true })
	s.Pass(time.Now())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (strings.Join(runs.list(), ",") != "a" || !strings.Contains(log.text(), "odd-name")) {
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Join(runs.list(), ",") != "a" {
		t.Fatalf("leader created %v", runs.list())
	}
	if !strings.Contains(log.text(), "warn scheduled tenant backup skipped databases") {
		t.Fatalf("skipped names were not logged: %s", log.text())
	}
}

// DATA-30: mongodb, kafka and clickhouse returned silently when listing the
// resources or the catalog failed, so a broken pass looked like a quiet one.
func TestRunBackupPassLogsListErrors(t *testing.T) {
	log := &recordLog{}
	runs := &recordRuns{}
	s := &Scheduler{
		Service:   "test-backup",
		Resources: func() ([]*ct.Resource, error) { return nil, errors.New("controller unreachable") },
		Statuses:  func() (map[string]Status, error) { return nil, errors.New("catalog unreachable") },
		Run:       runs.run,
		Log:       log,
	}
	s.SetLeader(func() bool { return true })
	s.Pass(time.Now())
	if !strings.Contains(log.text(), "controller unreachable") {
		t.Fatalf("resource list error was swallowed: %q", log.text())
	}
	s.Resources = func() ([]*ct.Resource, error) { return []*ct.Resource{{ID: "a"}}, nil }
	s.Pass(time.Now())
	if !strings.Contains(log.text(), "catalog unreachable") {
		t.Fatalf("status list error was swallowed: %q", log.text())
	}
	if len(runs.list()) != 0 {
		t.Fatalf("ran without a catalog: %v", runs.list())
	}
}

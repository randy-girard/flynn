package pluginkit

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
	"github.com/randy-girard/flynn/pkg/syslog/rfc6587"
)

// JobLister lists an app's jobs.
type JobLister interface {
	JobList(string) ([]*ct.Job, error)
}

// LogClient is the controller subset ResourceLog needs.
type LogClient interface {
	GetApp(string) (*ct.App, error)
	JobLister
}

// ResourceLog writes plugin notes (topology changes) into an instance app's
// log stream as Flynn system lines, so `flynn -a <instance> log` shows them.
type ResourceLog struct {
	// Hostname is the syslog HOSTNAME, "<plugin>-plugin". It must not be a
	// flynn-host ID: host sinks resume from logaggregator cursors keyed by
	// hostname, and a colliding seq would skip real job logs.
	Hostname string
	// ProcessName is the instance process type.
	ProcessName string
	// IsInstanceApp reports whether an app is one of the plugin's instance
	// apps; notes for any other app are dropped.
	IsInstanceApp func(string) bool
	// Addrs and WriteAddr default to LogaggregatorAddrs and WriteSyslog;
	// tests replace them.
	Addrs     func() []string
	WriteAddr func(addr string, payload []byte) error
}

// LogTarget is the app and job a note is written for.
type LogTarget struct {
	AppID       string
	JobID       string
	JobName     string
	ProcessType string
}

// TopologyApps returns the instance apps among apps, trimmed, once each, in
// order.
func TopologyApps(isInstance func(string) bool, apps ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range apps {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] || isInstance == nil || !isInstance(s) {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// Write sends line to appRef's log. It does nothing (nil) for an empty
// line, a nil client or an app that is not an instance app.
func (l ResourceLog) Write(c LogClient, appRef, line string) error {
	line = strings.TrimSpace(line)
	appRef = strings.TrimSpace(appRef)
	if c == nil || line == "" || appRef == "" || l.IsInstanceApp == nil || !l.IsInstanceApp(appRef) {
		return nil
	}
	return l.Send(l.Message(l.Target(c, appRef), line))
}

// Target resolves appRef to its app ID and its running instance job (looked
// up by name, then by ID).
func (l ResourceLog) Target(c LogClient, appRef string) *LogTarget {
	t := &LogTarget{AppID: appRef, ProcessType: l.ProcessName}
	if app, err := c.GetApp(appRef); err == nil && app != nil && strings.TrimSpace(app.ID) != "" {
		t.AppID = app.ID
	}
	job := RunningJob(c, appRef, l.ProcessName)
	if job == nil && t.AppID != appRef {
		job = RunningJob(c, t.AppID, l.ProcessName)
	}
	if job != nil {
		t.JobID = firstNonEmpty(job.ID, job.UUID)
		t.JobName = ct.JobDisplayName(job)
		if typ := strings.TrimSpace(job.Type); typ != "" {
			t.ProcessType = typ
		}
	}
	return t
}

// RunningJob is app's up (or starting) instance job, else the first one that is
// about to start or stopping. A job without a host has no log. A job is an instance
// job by its type, or by its display name "<process>.N" when the type is empty.
func RunningJob(c JobLister, app, process string) *ct.Job {
	if c == nil || strings.TrimSpace(app) == "" {
		return nil
	}
	jobs, err := c.JobList(app)
	if err != nil {
		return nil
	}
	var fallback *ct.Job
	for _, j := range jobs {
		if !isProcessJob(j, process) {
			continue
		}
		switch j.State {
		case ct.JobStateUp, ct.JobStateStarting:
			return j
		case ct.JobStatePending, ct.JobStateStopping:
			if fallback == nil && JobRuns(j) {
				fallback = j
			}
		}
	}
	return fallback
}

func isProcessJob(j *ct.Job, process string) bool {
	if j == nil {
		return false
	}
	if strings.TrimSpace(j.Type) == process {
		return true
	}
	return strings.HasPrefix(strings.ToLower(ct.JobDisplayName(j)), process+".")
}

// Message is the RFC 5424 system line for t: HOSTNAME l.Hostname, APP-NAME
// the app ID, PROCID <type>.<job id>, and seq and job_name structured data.
func (l ResourceLog) Message(t *LogTarget, line string) *rfc5424.Message {
	if t == nil {
		t = &LogTarget{}
	}
	procID := firstNonEmpty(t.ProcessType, l.ProcessName)
	if id := strings.TrimSpace(t.JobID); id != "" {
		procID += "." + id
	}
	hdr := &rfc5424.Header{
		Hostname: []byte(l.Hostname),
		AppName:  []byte(strings.TrimSpace(t.AppID)),
		ProcID:   []byte(procID),
		MsgID:    []byte(logagg.MsgIDSystem),
		Severity: 6,
		Facility: 23,
		Version:  1,
	}
	msg := rfc5424.NewMessage(hdr, []byte(line))
	sd := &rfc5424.StructuredData{
		ID: []byte("flynn"),
		Params: []rfc5424.StructuredDataParam{
			{Name: []byte("seq"), Value: []byte(strconv.FormatUint(uint64(time.Now().UnixNano()), 10))},
		},
	}
	if name := strings.TrimSpace(t.JobName); name != "" {
		sd.Params = append(sd.Params, rfc5424.StructuredDataParam{Name: []byte("job_name"), Value: []byte(name)})
	}
	var buf bytes.Buffer
	_ = sd.Encode(&buf)
	msg.StructuredData = buf.Bytes()
	return msg
}

// Send writes msg to every logaggregator; it fails only when none took it.
func (l ResourceLog) Send(msg *rfc5424.Message) error {
	if msg == nil || len(msg.AppName) == 0 || len(msg.Msg) == 0 {
		return nil
	}
	addrsFn, write := l.Addrs, l.WriteAddr
	if addrsFn == nil {
		addrsFn = LogaggregatorAddrs
	}
	if write == nil {
		write = WriteSyslog
	}
	addrs := addrsFn()
	if len(addrs) == 0 {
		return fmt.Errorf("no logaggregator syslog addrs")
	}
	frame := rfc6587.Bytes(msg)
	var last error
	ok := 0
	for _, addr := range addrs {
		if err := write(addr, frame); err != nil {
			last = err
			continue
		}
		ok++
	}
	if ok > 0 {
		return nil
	}
	return last
}

// LogaggregatorAddrs are the logaggregator syslog addresses from discoverd
// (DISCOVERD_AUTH_KEY when set). Without DISCOVERD or DISCOVERD_AUTH_KEY in
// the env (not in a Flynn job) it is nil at once, rather than a lookup on the
// default address.
func LogaggregatorAddrs() []string {
	if strings.TrimSpace(os.Getenv("DISCOVERD")) == "" && strings.TrimSpace(os.Getenv("DISCOVERD_AUTH_KEY")) == "" {
		return nil
	}
	c := discoverd.NewClient()
	if k := strings.TrimSpace(os.Getenv("DISCOVERD_AUTH_KEY")); k != "" {
		c.Key = k
	}
	insts, err := c.Instances("logaggregator", time.Second)
	if err != nil {
		return nil
	}
	var out []string
	for _, inst := range insts {
		if inst != nil && strings.TrimSpace(inst.Addr) != "" {
			out = append(out, strings.TrimSpace(inst.Addr))
		}
	}
	return out
}

// WriteSyslog sends one framed message to addr over TCP with short timeouts.
func WriteSyslog(addr string, payload []byte) error {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Write(payload)
	return err
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

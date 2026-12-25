package fixer

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flynn/go-docopt"
	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/plugin"
)

type ClusterFixer struct {
	hosts []*cluster.Host
	c     *cluster.Client
	l     log15.Logger
	// ConnectPeerIP, if set, replaces HTTP GetStatus against ip:1113 (tests).
	ConnectPeerIP func(ip string) (*cluster.Host, error)
	// LocalPeerIPs, if set, replaces interface enumeration (tests).
	LocalPeerIPs func() []string
	// HostStatus, if set, replaces h.GetStatus (tests).
	HostStatus func(*cluster.Host) (*host.HostStatus, error)
	// Stdin/Stdout used for interactive prompts (tests).
	Stdin  io.Reader
	Stdout io.Writer
	// Interactive, if set, overrides TTY detection.
	Interactive func() bool

	in *bufio.Reader
}

func NewClusterFixer(hosts []*cluster.Host, c *cluster.Client, l log15.Logger) *ClusterFixer {
	return &ClusterFixer{
		hosts: hosts,
		c:     c,
		l:     l,
	}
}

func (f *ClusterFixer) stdin() io.Reader {
	if f.Stdin != nil {
		return f.Stdin
	}
	return os.Stdin
}

func (f *ClusterFixer) stdout() io.Writer {
	if f.Stdout != nil {
		return f.Stdout
	}
	return os.Stdout
}

func (f *ClusterFixer) isInteractive() bool {
	if f.Interactive != nil {
		return f.Interactive()
	}
	file, ok := f.stdin().(*os.File)
	if !ok {
		return false
	}
	st, err := file.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

// FixMinHosts returns the expected host count. An omitted flag uses detected
// discoverd members, or 1 when none are visible.
func FixMinHosts(flag string, detected int) (int, error) {
	flag = strings.TrimSpace(flag)
	if flag != "" {
		n, err := strconv.Atoi(flag)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("invalid or missing --min-hosts value")
		}
		return n, nil
	}
	if detected > 0 {
		return detected, nil
	}
	return 1, nil
}

// Run asks discoverd for the host list up to hostListAttempts times,
// hostListDelay apart, and stops asking once hostListBudget has passed: the
// discoverd client already retries for about 10s inside one call, so a
// discoverd that is down costs one call, and the extra attempts are for
// errors that come back at once.
var (
	hostListAttempts = 3
	hostListDelay    = time.Second
	hostListBudget   = 5 * time.Second
)

var errNoHostsListed = errors.New("discoverd listed no hosts")

// listHosts calls list until it answers with at least one host. An empty
// list is a failed list (fix runs on a host, so discoverd has not settled),
// as in updaterdeploy.ListHostsWithRetry. When no attempt answers, the last
// error is returned; the caller must not read that as "no hosts".
func listHosts(list func() ([]*cluster.Host, error), l log15.Logger) ([]*cluster.Host, error) {
	start := time.Now()
	var err error
	for attempt := 1; attempt <= hostListAttempts; attempt++ {
		var hosts []*cluster.Host
		hosts, err = list()
		if err == nil && len(hosts) > 0 {
			return hosts, nil
		}
		if err == nil {
			err = errNoHostsListed
		}
		if attempt == hostListAttempts || time.Since(start) >= hostListBudget {
			break
		}
		if l != nil {
			l.Warn("error listing hosts from discoverd, retrying", "attempt", attempt, "err", shortCause(err))
		}
		time.Sleep(hostListDelay)
	}
	return nil, err
}

// shortCause is the end of an error's text. The discoverd client joins the
// error of every retry into one string of several kilobytes; the last one
// is enough to say what is wrong.
func shortCause(err error) string {
	const max = 200
	msg := strings.TrimSpace(err.Error())
	if len(msg) <= max {
		return msg
	}
	msg = msg[len(msg)-max:]
	if i := strings.IndexAny(msg, " ,;"); i >= 0 && i < max/2 {
		msg = msg[i+1:]
	}
	return "... " + strings.TrimSpace(msg)
}

// resolveFixOptions returns the expected host count and the peer IPs.
// detected is the number of hosts discoverd listed. listErr is set when the
// list failed: there is then no count to take a default from, so the count
// must come from --min-hosts or from the operator at the prompt.
func (f *ClusterFixer) resolveFixOptions(args *docopt.Args, detected int, listErr error) (int, string, error) {
	yes := args.Bool["--yes"]
	peer := args.String["--peer-ips"]
	minStr := args.String["--min-hosts"]
	if minStr == "" {
		minStr = args.String["-n"]
	}
	needCount := listErr != nil && strings.TrimSpace(minStr) == ""
	if needCount && (yes || !f.isInteractive()) {
		return 0, "", fmt.Errorf("pass --min-hosts N (1 on a single-node cluster), and --peer-ips if the other hosts are then not found: discoverd did not list the hosts, so there is no host count to default to (%s)", shortCause(listErr))
	}
	minHosts, err := FixMinHosts(minStr, detected)
	if err != nil {
		return 0, "", err
	}
	if yes || !f.isInteractive() {
		return minHosts, peer, nil
	}
	if needCount {
		fmt.Fprintf(f.stdout(), "Could not list hosts from discoverd: %s\n", shortCause(listErr))
		minHosts = 0
	}
	minHosts, peer, err = f.promptFixOptions(minHosts, peer, detected)
	if err != nil {
		return 0, "", err
	}
	peerNote := peer
	if peerNote == "" {
		peerNote = "(probe this host)"
	}
	if !f.confirm(fmt.Sprintf("Run cluster fix with min-hosts=%d peer-ips=%s?", minHosts, peerNote)) {
		return 0, "", fmt.Errorf("aborted")
	}
	return minHosts, peer, nil
}

func (f *ClusterFixer) promptFixOptions(minHosts int, peer string, detected int) (int, string, error) {
	hint := strconv.Itoa(minHosts)
	if detected > 0 {
		hint = fmt.Sprintf("%d (discovered %d)", minHosts, detected)
	}
	if minHosts < 1 {
		// No default: the host list failed and no flag gave a count. Ask
		// until a count is typed; only the end of the input gives up.
		for {
			fmt.Fprint(f.stdout(), "Minimum expected hosts [no default]: ")
			line, rerr := f.reader().ReadString('\n')
			if n, perr := strconv.Atoi(strings.TrimSpace(line)); perr == nil && n >= 1 {
				minHosts = n
				break
			}
			if rerr != nil {
				return 0, "", fmt.Errorf("a host count is required (discoverd did not list the hosts): type one at the prompt or pass --min-hosts N")
			}
			fmt.Fprintln(f.stdout(), "Please type the number of hosts in the cluster (1 or more).")
		}
	} else {
		line, err := f.readLine(fmt.Sprintf("Minimum expected hosts [%s]", hint))
		if err != nil {
			return 0, "", err
		}
		if strings.TrimSpace(line) != "" {
			n, err := FixMinHosts(line, detected)
			if err != nil {
				return 0, "", err
			}
			minHosts = n
		}
	}
	line, err := f.readLine(fmt.Sprintf("Peer IPs if discoverd is down [%s]", emptyDefault(peer, "probe this host")))
	if err != nil {
		return 0, "", err
	}
	if strings.TrimSpace(line) != "" {
		peer = strings.TrimSpace(line)
	}
	return minHosts, peer, nil
}

func emptyDefault(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}

func (f *ClusterFixer) reader() *bufio.Reader {
	if f.in == nil {
		f.in = bufio.NewReader(f.stdin())
	}
	return f.in
}

func (f *ClusterFixer) readLine(prompt string) (string, error) {
	fmt.Fprintf(f.stdout(), "%s: ", prompt)
	line, err := f.reader().ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (f *ClusterFixer) confirm(msg string) bool {
	fmt.Fprintf(f.stdout(), "%s (yes/no): ", msg)
	for {
		line, err := f.reader().ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		switch answer {
		case "y", "yes":
			return true
		case "n", "no":
			return false
		}
		if err != nil {
			return false
		}
		fmt.Fprint(f.stdout(), "Please type 'yes' or 'no': ")
	}
}

// resolveHosts sets f.hosts and returns the expected host count. list asks
// discoverd. A list that failed is not a count of 0 (CORE-47-F1): the count
// then comes from --min-hosts or the prompt, and the hosts from their HTTP
// API.
func (f *ClusterFixer) resolveHosts(args *docopt.Args, list func() ([]*cluster.Host, error)) (int, error) {
	hosts, listErr := listHosts(list, f.l)
	minHosts, peerIPs, err := f.resolveFixOptions(args, len(hosts), listErr)
	if err != nil {
		return 0, err
	}
	if listErr != nil && !args.Bool["--yes"] && f.isInteractive() {
		// The operator has been at the prompt since the list failed;
		// discoverd may be back.
		if again, err := list(); err == nil && len(again) > 0 {
			hosts, listErr = again, nil
		}
	}
	f.hosts = hosts
	if listErr != nil {
		if f.l != nil {
			f.l.Error("unable to list hosts from discoverd, falling back to host HTTP API", "error", shortCause(listErr))
		}
		if f.hosts, err = f.hostsWhenDiscoverdDown(minHosts, peerIPs); err != nil {
			return 0, err
		}
	}
	return minHosts, nil
}

func (f *ClusterFixer) Run(args *docopt.Args, c *cluster.Client) error {
	f.c = c
	f.l = log15.New()
	var err error

	minHosts, err := f.resolveHosts(args, c.Hosts)
	if err != nil {
		return err
	}
	// check expected number of hosts
	if len(f.hosts) < minHosts {
		// TODO(titanous): be smarter about this
		return fmt.Errorf("expected at least %d hosts, but %d found", minHosts, len(f.hosts))
	}
	f.l.Info("found expected hosts", "n", len(f.hosts))

	if err := f.FixDiscoverd(); err != nil {
		return err
	}
	if err := f.FixFlannel(); err != nil {
		return err
	}
	if err := f.FixLocalDisk(); err != nil {
		return err
	}

	f.l.Info("waiting for discoverd to be available")
	timeout := time.After(time.Minute)
	for {
		var err error
		if _, err = discoverd.GetInstances("discoverd", 30*time.Second); err != nil {
			time.Sleep(100 * time.Millisecond)
		} else {
			break
		}
		select {
		case <-timeout:
			return fmt.Errorf("timed out waiting for discoverd, last error: %s", err)
		}
	}

	if err := f.FixHostBackend(); err != nil {
		f.l.Error("error ensuring host backends", "err", err)
	}

	f.l.Info("checking for running controller API")
	controllerService := discoverd.NewService("controller")
	controllerInstances, _ := controllerService.Instances()
	if len(controllerInstances) > 0 {
		f.l.Info("found running controller API instances", "n", len(controllerInstances))
		if err := f.FixController(controllerInstances, false); err != nil {
			f.l.Error("error fixing controller", "err", err)
			// if unable to write correct formations, we need to kill the scheduler so that the rest of this works
			if err := f.KillSchedulers(); err != nil {
				return err
			}
		}
	}

	f.l.Info("checking status of sirenia databases")
	for _, db := range plugin.SireniaServiceNames() {
		f.l.Info("checking for database state", "db", db)
		if _, err := discoverd.NewService(db).GetMeta(); err != nil {
			if discoverd.IsNotFound(err) {
				f.l.Info("skipping recovery of db, no state in discoverd", "db", db)
				continue
			}
			f.l.Error("error checking database state", "db", db)
			return err
		}
		if err := f.CheckSirenia(db); err != nil {
			if err := f.KillSchedulers(); err != nil {
				return err
			}
			if err := f.FixSirenia(db); err != nil {
				f.l.Error("error fixing sirenia database", "db", db, "err", err)
			}
		}
	}

	f.l.Info("checking for running controller API")
	controllerInstances, _ = controllerService.Instances()
	if len(controllerInstances) == 0 {
		// kill schedulers to prevent interference
		if err := f.KillSchedulers(); err != nil {
			return err
		}
		controllerInstances, err = f.StartAppJob("controller", "web", "controller")
		if err != nil {
			return err
		}
	} else {
		f.l.Info("found running controller API instances", "n", len(controllerInstances))
	}

	if err := f.FixController(controllerInstances, true); err != nil {
		f.l.Error("error fixing controller", "err", err)
	} else if err := f.ensureSingleScheduler(); err != nil {
		f.l.Error("error enforcing scheduler singleton", "err", err)
	}

	f.l.Info("cluster fix complete")

	return nil
}

func (f *ClusterFixer) Host(id string) *cluster.Host {
	for _, h := range f.hosts {
		if h.ID() == id {
			return h
		}
	}
	return nil
}

func (f *ClusterFixer) StartAppJob(app, typ, service string) ([]*discoverd.Instance, error) {
	f.l.Info(fmt.Sprintf("no %s %s process running, getting release details from hosts", app, typ))
	releases := f.FindAppReleaseJobs(app, typ)
	if len(releases) == 0 {
		return nil, fmt.Errorf("didn't find any %s %s release jobs", app, typ)
	}

	// get a job template from the first release
	var job *host.Job
	for _, job = range releases[0] {
		break
	}
	host := f.hosts[0]
	job.ID = cluster.GenerateJobID(host.ID(), "")
	// provision new temporary volumes
	for i, v := range job.Config.Volumes {
		if v.DeleteOnStop {
			f.l.Info(fmt.Sprintf("provisioning volume for %s %s job", app, typ), "job.id", job.ID, "release", job.Metadata["flynn-controller.release"])
			vol := &volume.Info{}
			if err := host.CreateVolume("default", vol); err != nil {
				return nil, fmt.Errorf("error provisioning volume for %s %s job: %s", app, typ, err)
			}
			job.Config.Volumes[i].VolumeID = vol.ID
		}
	}
	f.FixJobEnv(job)
	// run it on the host
	f.l.Info(fmt.Sprintf("starting %s %s job", app, typ), "job.id", job.ID, "release", job.Metadata["flynn-controller.release"])
	if err := host.AddJob(job); err != nil {
		return nil, fmt.Errorf("error starting %s %s job: %s", app, typ, err)
	}
	f.l.Info("waiting for job to start")
	return discoverd.GetInstances(service, time.Minute)
}

func (f *ClusterFixer) GetJob(jobID string) (*host.Job, *cluster.Host, error) {
	hostID, err := cluster.ExtractHostID(jobID)
	if err != nil {
		return nil, nil, fmt.Errorf("error parsing host ID from %q", jobID)
	}
	host, err := f.c.Host(hostID)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to get host for job lookup: %s", err)
	}
	job, err := host.GetJob(jobID)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to get job from host: %s", err)
	}
	return job.Job, host, nil
}

// lookupSireniaJob returns a job template for a sirenia process. It prefers
// the job ID recorded in discoverd state, but falls back to any known job for
// the app on the expected host so volume bindings are preserved.
func (f *ClusterFixer) lookupSireniaJob(jobID, app, typ, hostID string) (*host.Job, *cluster.Host, error) {
	if jobID != "" {
		if job, host, err := f.GetJob(jobID); err == nil {
			return job, host, nil
		}
		if hostID == "" {
			hostID, _ = cluster.ExtractHostID(jobID)
		}
	}
	if hostID != "" {
		if h := f.Host(hostID); h != nil {
			for _, release := range f.FindAppReleaseJobs(app, typ) {
				if job, ok := release[hostID]; ok {
					return job, h, nil
				}
			}
		}
	}
	for _, release := range f.FindAppReleaseJobs(app, typ) {
		for id, job := range release {
			if h := f.Host(id); h != nil {
				return job, h, nil
			}
		}
	}
	return nil, nil, fmt.Errorf("no %s %s job template found", app, typ)
}

// isSireniaJobUp reports whether a sirenia job is registered in discoverd or
// actively running on its host. Addr-based checks go stale when containers are
// restarted on new overlay addresses.
func (f *ClusterFixer) isSireniaJobUp(jobID string, instances []*discoverd.Instance) bool {
	if jobID == "" {
		return false
	}
	for _, i := range instances {
		if i.Meta["FLYNN_JOB_ID"] == jobID {
			return true
		}
	}
	hostID, err := cluster.ExtractHostID(jobID)
	if err != nil {
		return false
	}
	h := f.Host(hostID)
	if h == nil {
		return false
	}
	aj, err := h.GetJob(jobID)
	if err != nil {
		return false
	}
	if aj.Status != host.StatusRunning && aj.Status != host.StatusStarting {
		return false
	}
	// A container can remain "running" on the host with a stale overlay IP
	// after a flannel subnet change while discoverd registration is gone.
	// Treat it as down so recovery restarts it on the current subnet.
	if aj.InternalIP != "" {
		if cfg, err := f.inferHostNetworkConfig(h); err == nil {
			if !jobIPOnSubnet(aj.InternalIP, cfg.Subnet) {
				return false
			}
		}
	}
	return true
}

func jobIPOnSubnet(ipAddr, subnet string) bool {
	ip := net.ParseIP(ipAddr)
	if ip == nil {
		return true
	}
	_, ipnet, err := net.ParseCIDR(subnet)
	if err != nil {
		return true
	}
	return ipnet.Contains(ip)
}

// FindAppReleaseJobs returns a slice with one map of host id to job for each
// known release of the given app and type. Running releases rank first so a
// leftover formation that started more recently cannot beat the live one.
func (f *ClusterFixer) FindAppReleaseJobs(app, typ string) []map[string]*host.Job {
	releases := make(map[string]map[string]*host.ActiveJob) // map of releaseID -> hostID -> job
	for _, h := range f.hosts {
		jobs, err := h.ListJobs()
		if err != nil {
			f.l.Error("error listing jobs", "host", h.ID(), "error", err)
			continue
		}
		for _, j := range jobs {
			if j.Job == nil {
				continue
			}
			if j.Job.Metadata["flynn-controller.app_name"] != app || j.Job.Metadata["flynn-controller.type"] != typ {
				continue
			}
			id := j.Job.Metadata["flynn-controller.release"]
			if id == "" {
				continue
			}
			m, ok := releases[id]
			if !ok {
				m = make(map[string]*host.ActiveJob)
				releases[id] = m
			}
			if curr, ok := m[h.ID()]; ok && !preferActiveJob(&j, curr) {
				continue
			}
			jobCopy := j
			m[h.ID()] = &jobCopy
		}
	}
	return rankAppReleaseJobs(releases)
}

func jobIsActive(j *host.ActiveJob) bool {
	return j != nil && (j.Status == host.StatusRunning || j.Status == host.StatusStarting)
}

func preferActiveJob(a, b *host.ActiveJob) bool {
	if a == nil {
		return false
	}
	if b == nil {
		return true
	}
	aRun := jobIsActive(a)
	bRun := jobIsActive(b)
	if aRun != bRun {
		return aRun
	}
	return a.StartedAt.After(b.StartedAt)
}

func rankAppReleaseJobs(releases map[string]map[string]*host.ActiveJob) []map[string]*host.Job {
	type ranked struct {
		id         string
		hasRunning bool
		latest     time.Time
	}
	order := make([]ranked, 0, len(releases))
	for id, m := range releases {
		r := ranked{id: id}
		for _, j := range m {
			if j == nil {
				continue
			}
			if jobIsActive(j) {
				r.hasRunning = true
			}
			if j.StartedAt.After(r.latest) {
				r.latest = j.StartedAt
			}
		}
		order = append(order, r)
	}
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].hasRunning != order[j].hasRunning {
			return order[i].hasRunning
		}
		return order[i].latest.After(order[j].latest)
	})
	res := make([]map[string]*host.Job, len(order))
	for i, r := range order {
		res[i] = make(map[string]*host.Job, len(releases[r.id]))
		for k, v := range releases[r.id] {
			if v != nil {
				res[i][k] = v.Job
			}
		}
	}
	return res
}

func (f *ClusterFixer) FixJobEnv(job *host.Job) {
	job.Config.Env["FLYNN_JOB_ID"] = job.ID
}

// sireniaDataProcessType returns the controller process type for a sirenia
// database's data node (distinct from its API "web" process).
func sireniaDataProcessType(svc string) string {
	return svc
}

type SortableRelease struct {
	id string
	ts time.Time
}

type ReleasesByCreate []SortableRelease

func (p ReleasesByCreate) Len() int           { return len(p) }
func (p ReleasesByCreate) Less(i, j int) bool { return p[i].ts.After(p[j].ts) }
func (p ReleasesByCreate) Swap(i, j int)      { p[i], p[j] = p[j], p[i] }

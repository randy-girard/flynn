package fixer

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/flynn/go-docopt"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
)

func TestJobIPOnSubnet(t *testing.T) {
	if !jobIPOnSubnet("100.100.83.5", "100.100.83.1/24") {
		t.Fatal("expected 83.5 on 83.x subnet")
	}
	if jobIPOnSubnet("100.100.38.5", "100.100.83.1/24") {
		t.Fatal("expected stale 38.x address to be rejected")
	}
}

func TestFixMinHosts(t *testing.T) {
	n, err := FixMinHosts("3", 1)
	if err != nil || n != 3 {
		t.Fatalf("flag 3: %d %v", n, err)
	}
	n, err = FixMinHosts("", 5)
	if err != nil || n != 5 {
		t.Fatalf("detected: %d %v", n, err)
	}
	n, err = FixMinHosts("", 0)
	if err != nil || n != 1 {
		t.Fatalf("default 1: %d %v", n, err)
	}
	if _, err := FixMinHosts("0", 1); err == nil {
		t.Fatal("expected invalid 0")
	}
}

func TestResolveFixOptionsNonInteractive(t *testing.T) {
	f := &ClusterFixer{
		Interactive: func() bool { return false },
		Stdout:      ioDiscard(),
	}
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": "2", "--peer-ips": "10.0.0.1", "-n": ""},
		Bool:   map[string]bool{"--yes": true},
	}
	min, peer, err := f.resolveFixOptions(args, 9, nil)
	if err != nil || min != 2 || peer != "10.0.0.1" {
		t.Fatalf("got min=%d peer=%q err=%v", min, peer, err)
	}
}

func TestResolveFixOptionsInteractive(t *testing.T) {
	var out bytes.Buffer
	f := &ClusterFixer{
		Interactive: func() bool { return true },
		Stdin:       strings.NewReader("3\n10.0.0.5\nyes\n"),
		Stdout:      &out,
	}
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": "", "--peer-ips": "", "-n": ""},
		Bool:   map[string]bool{"--yes": false},
	}
	min, peer, err := f.resolveFixOptions(args, 1, nil)
	if err != nil || min != 3 || peer != "10.0.0.5" {
		t.Fatalf("got min=%d peer=%q err=%v out=%s", min, peer, err, out.String())
	}
	if !strings.Contains(out.String(), "Run cluster fix") {
		t.Fatalf("missing confirm prompt: %s", out.String())
	}
}

func TestResolveFixOptionsYesSkipsPrompts(t *testing.T) {
	var out bytes.Buffer
	f := &ClusterFixer{
		Interactive: func() bool { return true },
		Stdin:       strings.NewReader("this would hang if we prompted\n"),
		Stdout:      &out,
	}
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": "4", "--peer-ips": "10.1.1.1", "-n": ""},
		Bool:   map[string]bool{"--yes": true},
	}
	min, peer, err := f.resolveFixOptions(args, 1, nil)
	if err != nil || min != 4 || peer != "10.1.1.1" {
		t.Fatalf("got min=%d peer=%q err=%v", min, peer, err)
	}
	if strings.Contains(out.String(), "yes/no") {
		t.Fatalf("--yes must not prompt, got %s", out.String())
	}
}

func TestResolveFixOptionsAborted(t *testing.T) {
	f := &ClusterFixer{
		Interactive: func() bool { return true },
		Stdin:       strings.NewReader("\n\nno\n"),
		Stdout:      ioDiscard(),
	}
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": "1", "--peer-ips": "", "-n": ""},
		Bool:   map[string]bool{"--yes": false},
	}
	if _, _, err := f.resolveFixOptions(args, 1, nil); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatalf("want aborted, got %v", err)
	}
}

// A failed host list is not "0 hosts": without --min-hosts there is nothing
// to take the default from, so a scripted run stops (CORE-47-F1).
func TestResolveFixOptionsListErrorNeedsMinHosts(t *testing.T) {
	listErr := errors.New("discoverd: connection refused")
	for _, yes := range []bool{true, false} {
		f := &ClusterFixer{Interactive: func() bool { return false }, Stdout: ioDiscard()}
		args := &docopt.Args{
			String: map[string]string{"--min-hosts": "", "--peer-ips": "", "-n": ""},
			Bool:   map[string]bool{"--yes": yes},
		}
		_, _, err := f.resolveFixOptions(args, 0, listErr)
		if err == nil || !strings.Contains(err.Error(), "--min-hosts") || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("yes=%v: want an error that names --min-hosts and the list error, got %v", yes, err)
		}
		// an explicit count is the operator's answer; the fix goes on and
		// finds the hosts over their HTTP API
		args.String["--min-hosts"] = "3"
		min, _, err := f.resolveFixOptions(args, 0, listErr)
		if err != nil || min != 3 {
			t.Fatalf("yes=%v with --min-hosts=3: min=%d err=%v", yes, min, err)
		}
		args.String["--min-hosts"], args.String["-n"] = "", "2"
		if min, _, err = f.resolveFixOptions(args, 0, listErr); err != nil || min != 2 {
			t.Fatalf("yes=%v with -n 2: min=%d err=%v", yes, min, err)
		}
	}
}

// On a terminal the operator is told the list failed and must type a count:
// Enter does not accept a default made from nothing.
func TestResolveFixOptionsListErrorInteractive(t *testing.T) {
	listErr := errors.New("discoverd: connection refused")
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": "", "--peer-ips": "", "-n": ""},
		Bool:   map[string]bool{"--yes": false},
	}
	var out bytes.Buffer
	f := &ClusterFixer{Interactive: func() bool { return true }, Stdin: strings.NewReader("\n\nyes\n"), Stdout: &out}
	if _, _, err := f.resolveFixOptions(args, 0, listErr); err == nil || !strings.Contains(err.Error(), "host count") {
		t.Fatalf("Enter at the host count prompt: want an error, got %v (out %s)", err, out.String())
	}
	if !strings.Contains(out.String(), "connection refused") {
		t.Fatalf("the prompt does not say the list failed: %s", out.String())
	}
	if !strings.Contains(out.String(), "Minimum expected hosts [no default]") {
		t.Fatalf("the prompt does not say there is no default: %s", out.String())
	}
	out.Reset()
	f = &ClusterFixer{Interactive: func() bool { return true }, Stdin: strings.NewReader("3\n\nyes\n"), Stdout: &out}
	min, _, err := f.resolveFixOptions(args, 0, listErr)
	if err != nil || min != 3 {
		t.Fatalf("typed 3: min=%d err=%v out=%s", min, err, out.String())
	}
}

// --yes on a terminal is a scripted run too, and a blank flag is no flag.
func TestResolveFixOptionsListErrorYesOnTerminal(t *testing.T) {
	f := &ClusterFixer{Interactive: func() bool { return true }, Stdin: strings.NewReader("3\n\nyes\n"), Stdout: ioDiscard()}
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": " ", "--peer-ips": "", "-n": ""},
		Bool:   map[string]bool{"--yes": true},
	}
	if _, _, err := f.resolveFixOptions(args, 0, errors.New("down")); err == nil || !strings.Contains(err.Error(), "--min-hosts") {
		t.Fatalf("want an error that names --min-hosts, got %v", err)
	}
}

// The prompt with no default asks again on Enter or a typo, and names
// --min-hosts when the input ends.
func TestPromptWithoutDefaultAsksAgain(t *testing.T) {
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": "", "--peer-ips": "", "-n": ""},
		Bool:   map[string]bool{"--yes": false},
	}
	var out bytes.Buffer
	f := &ClusterFixer{Interactive: func() bool { return true }, Stdin: strings.NewReader("\nthree\n0\n3\n\nyes\n"), Stdout: &out}
	min, _, err := f.resolveFixOptions(args, 0, errors.New("down"))
	if err != nil || min != 3 {
		t.Fatalf("min=%d err=%v out=%s", min, err, out.String())
	}
	if n := strings.Count(out.String(), "Minimum expected hosts [no default]"); n != 4 {
		t.Fatalf("asked %d times, want 4: %s", n, out.String())
	}
	if !strings.Contains(out.String(), "min-hosts=3") {
		t.Fatalf("the confirmation does not show the typed count: %s", out.String())
	}
	f = &ClusterFixer{Interactive: func() bool { return true }, Stdin: strings.NewReader(""), Stdout: ioDiscard()}
	if _, _, err = f.resolveFixOptions(args, 0, errors.New("down")); err == nil || !strings.Contains(err.Error(), "--min-hosts") {
		t.Fatalf("end of input: want an error that names --min-hosts, got %v", err)
	}
}

// The discoverd client joins the error of every retry into one string of
// about 10 KB. The instruction comes first and the cause is cut short.
func TestListErrorMessageIsShort(t *testing.T) {
	long := errors.New(strings.Repeat("dial tcp 127.0.0.1:1111: connect: connection refused, ", 97) + "last attempt: no route to host")
	f := &ClusterFixer{Interactive: func() bool { return false }, Stdout: ioDiscard()}
	args := &docopt.Args{
		String: map[string]string{"--min-hosts": "", "--peer-ips": "", "-n": ""},
		Bool:   map[string]bool{"--yes": true},
	}
	_, _, err := f.resolveFixOptions(args, 0, long)
	if err == nil || len(err.Error()) > 500 || !strings.HasPrefix(err.Error(), "pass --min-hosts") || !strings.Contains(err.Error(), "no route to host") || !strings.Contains(err.Error(), "--peer-ips") {
		t.Fatalf("len %d: %v", len(err.Error()), err)
	}
	var out bytes.Buffer
	f = &ClusterFixer{Interactive: func() bool { return true }, Stdin: strings.NewReader("1\n\nyes\n"), Stdout: &out}
	args.Bool["--yes"] = false
	if _, _, err = f.resolveFixOptions(args, 0, long); err != nil {
		t.Fatal(err)
	}
	if len(out.String()) > 700 || !strings.Contains(out.String(), "no route to host") {
		t.Fatalf("prompt output is %d bytes: %s", len(out.String()), out.String())
	}
	if got := shortCause(errors.New("short")); got != "short" {
		t.Fatalf("shortCause(short) = %q", got)
	}
}

func TestListHostsRetriesThenReports(t *testing.T) {
	defer func(d, b time.Duration, n int) { hostListDelay, hostListBudget, hostListAttempts = d, b, n }(hostListDelay, hostListBudget, hostListAttempts)
	if hostListAttempts != 3 || hostListDelay != time.Second || hostListBudget != 5*time.Second {
		t.Fatalf("retry settings changed: %d attempts, %s apart, %s budget", hostListAttempts, hostListDelay, hostListBudget)
	}
	hostListDelay = 20 * time.Millisecond
	two := []*cluster.Host{{}, {}}
	calls := 0
	start := time.Now()
	hosts, err := listHosts(func() ([]*cluster.Host, error) {
		calls++
		if calls < 3 {
			return nil, errors.New("transient")
		}
		return two, nil
	}, nil)
	if err != nil || len(hosts) != 2 || calls != 3 {
		t.Fatalf("a list that recovers: hosts=%d err=%v calls=%d", len(hosts), err, calls)
	}
	if d := time.Since(start); d < 2*hostListDelay || d > 2*time.Second {
		t.Fatalf("two retries took %s, want two delays of %s", d, hostListDelay)
	}
	calls = 0
	hosts, err = listHosts(func() ([]*cluster.Host, error) {
		calls++
		return nil, errors.New("discoverd down")
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "discoverd down") || hosts != nil || calls != 3 {
		t.Fatalf("a list that keeps failing: hosts=%v err=%v calls=%d", hosts, err, calls)
	}
	// an empty list is a failed list: discoverd has not settled
	calls = 0
	hosts, err = listHosts(func() ([]*cluster.Host, error) { calls++; return nil, nil }, nil)
	if err != errNoHostsListed || hosts != nil || calls != 3 {
		t.Fatalf("an empty list: hosts=%v err=%v calls=%d", hosts, err, calls)
	}
	// a call that used up the budget (the discoverd client retries inside
	// one call) is not repeated
	hostListBudget = 30 * time.Millisecond
	calls = 0
	_, err = listHosts(func() ([]*cluster.Host, error) {
		calls++
		time.Sleep(40 * time.Millisecond)
		return nil, errors.New("slow failure")
	}, nil)
	if err == nil || calls != 1 {
		t.Fatalf("a slow failing list was asked %d times, want 1 (err %v)", calls, err)
	}
}

// resolveHosts is what Run does with the list. probes counts calls to the
// hosts' HTTP API, the fallback.
func resolveHostsFixer(stdin string, interactive bool, probes *int) *ClusterFixer {
	return &ClusterFixer{
		Interactive:  func() bool { return interactive },
		Stdin:        strings.NewReader(stdin),
		Stdout:       ioDiscard(),
		LocalPeerIPs: func() []string { return []string{"127.0.0.1"} },
		ConnectPeerIP: func(ip string) (*cluster.Host, error) {
			*probes++
			return cluster.NewHost("node1", "http://"+ip+":1113", nil, nil), nil
		},
		HostStatus: func(*cluster.Host) (*host.HostStatus, error) {
			return &host.HostStatus{ID: "node1", URL: "http://127.0.0.1:1113"}, nil
		},
	}
}

func fixArgs(min string, yes bool) *docopt.Args {
	return &docopt.Args{
		String: map[string]string{"--min-hosts": min, "--peer-ips": "", "-n": ""},
		Bool:   map[string]bool{"--yes": yes},
	}
}

func TestResolveHosts(t *testing.T) {
	defer func(d time.Duration) { hostListDelay = d }(hostListDelay)
	hostListDelay = 0
	three := []*cluster.Host{
		cluster.NewHost("a", "http://10.0.0.1:1113", nil, nil),
		cluster.NewHost("b", "http://10.0.0.2:1113", nil, nil),
		cluster.NewHost("c", "http://10.0.0.3:1113", nil, nil),
	}
	down := func() ([]*cluster.Host, error) { return nil, errors.New("discoverd down") }

	// the list fails, scripted, no count: stop, and do not probe
	probes := 0
	f := resolveHostsFixer("", false, &probes)
	if _, err := f.resolveHosts(fixArgs("", true), down); err == nil || !strings.Contains(err.Error(), "--min-hosts") {
		t.Fatalf("scripted run without a count: %v", err)
	}
	if probes != 0 || f.hosts != nil {
		t.Fatalf("a refused run probed %d hosts and kept %d", probes, len(f.hosts))
	}

	// the list fails, --min-hosts 1: the hosts come from their HTTP API
	probes = 0
	f = resolveHostsFixer("", false, &probes)
	min, err := f.resolveHosts(fixArgs("1", true), down)
	if err != nil || min != 1 || len(f.hosts) != 1 || f.hosts[0].ID() != "node1" || probes == 0 {
		t.Fatalf("min=%d err=%v hosts=%d probes=%d", min, err, len(f.hosts), probes)
	}

	// the list fails once, then answers: the default is what it lists
	probes = 0
	calls := 0
	f = resolveHostsFixer("", false, &probes)
	min, err = f.resolveHosts(fixArgs("", true), func() ([]*cluster.Host, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("transient")
		}
		return three, nil
	})
	if err != nil || min != 3 || len(f.hosts) != 3 || probes != 0 {
		t.Fatalf("min=%d err=%v hosts=%d probes=%d", min, err, len(f.hosts), probes)
	}

	// an empty list does not make a default of 1 either, and with a count
	// the HTTP API is tried
	probes = 0
	f = resolveHostsFixer("", false, &probes)
	empty := func() ([]*cluster.Host, error) { return nil, nil }
	if _, err = f.resolveHosts(fixArgs("", true), empty); err == nil || !strings.Contains(err.Error(), "--min-hosts") {
		t.Fatalf("empty list without a count: %v", err)
	}
	if min, err = f.resolveHosts(fixArgs("1", true), empty); err != nil || min != 1 || len(f.hosts) != 1 || probes == 0 {
		t.Fatalf("empty list with --min-hosts 1: min=%d err=%v hosts=%d probes=%d", min, err, len(f.hosts), probes)
	}

	// discoverd comes back while the operator is at the prompt: the list
	// is asked once more instead of the stale failure being kept
	probes = 0
	calls = 0
	f = resolveHostsFixer("3\n\nyes\n", true, &probes)
	min, err = f.resolveHosts(fixArgs("", false), func() ([]*cluster.Host, error) {
		calls++
		if calls <= hostListAttempts {
			return nil, errors.New("discoverd down")
		}
		return three, nil
	})
	if err != nil || min != 3 || len(f.hosts) != 3 || probes != 0 {
		t.Fatalf("recovered during the prompt: min=%d err=%v hosts=%d probes=%d calls=%d", min, err, len(f.hosts), probes, calls)
	}
}

func TestFixControllerLoadsKeyFromJobs(t *testing.T) {
	src, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	if !strings.Contains(body, "controllerkey.FromHosts(") {
		t.Fatal("FixController must load AUTH_KEY from running controller jobs after SEC-028")
	}
}

func TestFixControllerTriesEveryInstance(t *testing.T) {
	src, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	if !strings.Contains(body, "for _, inst := range instances") {
		t.Fatal("FixController must try every controller instance; the first overlay IP may be on a dead host")
	}
	if !strings.Contains(body, "controller instance unreachable, trying next") {
		t.Fatal("FixController must skip a stale overlay IP and try the next replica")
	}
}

func TestStartSchedulerWaitsForRunningJob(t *testing.T) {
	src, err := os.ReadFile("controller.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	if !strings.Contains(body, "scheduler job is running, waiting for discoverd registration") {
		t.Fatal("StartScheduler must wait for an already-running scheduler to register instead of returning immediately")
	}
	if !strings.Contains(body, "schedulerRegisterTimeout = 5 * time.Minute") {
		t.Fatal("scheduler registration wait must be 5 minutes so large job history can finish followHost")
	}
}

func TestHasRunningSchedulerEmpty(t *testing.T) {
	f := &ClusterFixer{}
	if f.HasRunningScheduler() {
		t.Fatal("expected false with no hosts")
	}
}

func TestPickSireniaSyncHostID(t *testing.T) {
	hosts := []string{"devnode1", "devnode2", "devnode3"}
	if got := pickSireniaSyncHostID("devnode3", "devnode3", hosts); got == "devnode3" {
		t.Fatal("sync must not restart on the primary host when another host exists")
	}
	if got := pickSireniaSyncHostID("devnode1", "devnode2", hosts); got != "devnode2" {
		t.Fatalf("preferred other host: got %s want devnode2", got)
	}
	if got := pickSireniaSyncHostID("only", "only", []string{"only"}); got != "only" {
		t.Fatalf("single host cluster: got %s", got)
	}
	if got := pickSireniaSyncHostID("devnode3", "", hosts); got == "" || got == "devnode3" {
		t.Fatalf("empty preferred must still pick a different host, got %s", got)
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func ioDiscard() discard { return discard{} }

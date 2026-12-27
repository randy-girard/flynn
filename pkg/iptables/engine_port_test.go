package iptables

import (
	"net"
	"os"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// NEW-161: user jobs may open the client port of an engine that Flynn has no
// port list for, and nothing else of it. DataPortSet has 100.64.14.2:7654.
func TestUserJobsOpenTheClientPortOfAPluginEngine(t *testing.T) {
	chain := installed(JobIsolationForwardRules(testOverlay, testBridgeName, testBridge))
	entry := []string{"100.64.14.2:7654/" + DataPortSet}
	user, data, build := []string{netpolicy.ServiceUser}, []string{netpolicy.ServiceData}, []string{netpolicy.ServiceBuild}
	for _, tc := range []struct {
		name string
		p    packet
		want string
	}{
		{"client port", packet{src: user, dst: data, dstIP: "100.64.14.2", dport: "7654"}, "ACCEPT"},
		{"admin port", packet{src: user, dst: data, dstIP: "100.64.14.2", dport: "7655"}, "DROP"},
		{"client port, udp", packet{src: user, dst: data, dstIP: "100.64.14.2", proto: "udp", dport: "7654"}, "DROP"},
		{"same port of another engine", packet{src: user, dst: data, dstIP: "100.64.14.3", dport: "7654"}, "DROP"},
		// An entry can outlive its engine for a moment. The address must be
		// an engine's at the time.
		{"entry whose address is a system job", packet{src: user, dst: []string{netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		{"entry whose address is a user job", packet{src: user, dst: user, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		// An engine can register any overlay address as an engine, also before
		// a job of another class gets it. What the address really is counts.
		{"registered address of a system job", packet{src: user, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		{"registered address of a user job", packet{src: user, dst: []string{netpolicy.ServiceData, netpolicy.ServiceUser}, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		{"registered address of a build job", packet{src: user, dst: []string{netpolicy.ServiceData, netpolicy.ServiceBuild}, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		{"the same, port of a built-in engine", packet{src: user, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "5432"}, "DROP"},
		{"the same, from an engine", packet{src: data, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "5432"}, "DROP"},
		{"the same, paired with the engine", packet{src: data, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, pairs: []string{DataPeerSet}, dstIP: "100.64.14.2", dport: "80"}, "DROP"},
		{"the same, reply to an open connection", packet{src: data, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "80", state: "ESTABLISHED"}, ""},
		{"the same, from a system job", packet{src: []string{netpolicy.ServiceSys}, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "80"}, ""},
		{"build job", packet{src: build, dst: data, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		// A follower in an app of its own replicates on the client port, as one
		// of the six engines does (NEW-191).
		{"engine of another app", packet{src: data, dst: data, dstIP: "100.64.14.2", dport: "7654"}, "ACCEPT"},
		{"engine of another app, admin port", packet{src: data, dst: data, dstIP: "100.64.14.2", dport: "7655"}, "DROP"},
		{"engine of another app, udp", packet{src: data, dst: data, dstIP: "100.64.14.2", proto: "udp", dport: "7654"}, "DROP"},
		{"engine of another app, same port of a third", packet{src: data, dst: data, dstIP: "100.64.14.3", dport: "7654"}, "DROP"},
		{"engine to the platform Postgres", packet{src: data, dst: []string{netpolicy.ServiceData, DataSystemSet}, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		{"engine to an entry whose address is a system job", packet{src: data, dst: []string{netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		{"engine to a registered address of a system job", packet{src: data, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "7654"}, "DROP"},
		{"overlay address in no set", packet{dst: data, dstIP: "100.64.14.2", dport: "7654"}, ""},
		{"admin port of a built-in engine", packet{src: user, dst: data, dstIP: "100.64.14.4", dport: "5433"}, "DROP"},
	} {
		tc.p.ports = entry
		if tc.p.src != nil && tc.p.src[0] == netpolicy.ServiceUser {
			tc.p.pairs = []string{UserEngineSet} // the add-on is attached (TestOnlyAttachedJobsOpenAnEngine)
		}
		if got := verdict(t, chain, tc.p); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

// The set is rebuilt like the others: an entry that stays is never missing.
func TestReplaceSetPortsIsAtomicAndTyped(t *testing.T) {
	k := &fakeIPSetKernel{
		t:       t,
		live:    DataPortSet,
		sets:    map[string]map[string]bool{DataPortSet: {"100.64.1.2,tcp:7654": true, "100.64.9.9,tcp:7654": true}},
		mustHas: []string{"100.64.1.2,tcp:7654"},
	}
	defer stubIPSetExec(t, k.run)()
	if err := ReplaceSetPorts(DataPortSet, []netpolicy.EnginePort{
		{IP: net.ParseIP("100.64.1.2"), Port: 7654}, {IP: net.ParseIP("100.64.2.3"), Port: 7660}, {Port: 1},
	}); err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(k.calls, "\n")
	if !strings.Contains(calls, "create "+DataPortSet+" hash:ip,port family inet") {
		t.Fatalf("the live set must be created as hash:ip,port:\n%s", calls)
	}
	got := k.sets[DataPortSet]
	if len(got) != 2 || !got["100.64.1.2,tcp:7654"] || !got["100.64.2.3,tcp:7660"] {
		t.Fatalf("live set = %v", got)
	}
	if len(k.sets) != 1 {
		t.Fatalf("temporary set left behind: %v", k.sets)
	}
}

func TestEnableJobIsolationCreatesThePortSets(t *testing.T) {
	src, err := os.ReadFile("iptables.go")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(string(src), "func EnableJobIsolation(")
	set, rule := strings.Index(body, "EnsurePortSets(JobIsolationPortSets()...)"), strings.Index(body, "JobIsolationForwardRules(")
	if set < 0 || set > rule {
		t.Fatal("EnableJobIsolation must create the port sets before the rules that match them")
	}
}

// An engine can register the address of a user or build job as an engine, of any
// app. The address is then in flynn-net-data and in the pairs too, but its class
// still decides: a user job gets the client ports of its add-ons and nothing else.
func TestAJobRegisteredAsAnEngineGetsNoPeerPorts(t *testing.T) {
	chain := installed(JobIsolationForwardRules(testOverlay, testBridgeName, testBridge))
	engine := []string{netpolicy.ServiceData}
	for _, tc := range []struct {
		class, port, want string
	}{
		{netpolicy.ServiceUser, "9093", "DROP"}, // Kafka KRaft, no password
		{netpolicy.ServiceUser, "5433", "DROP"}, // an admin port, open between engines
		{netpolicy.ServiceUser, "5432", "DROP"}, // not attached
		{netpolicy.ServiceBuild, "9093", "DROP"},
		{netpolicy.ServiceBuild, "5432", "DROP"},
	} {
		for _, src := range [][]string{{tc.class}, {tc.class, netpolicy.ServiceData}} {
			for _, pairs := range [][]string{nil, {DataPeerSet}} {
				p := packet{src: src, dst: engine, pairs: pairs, dstIP: "100.64.14.2", dport: tc.port}
				if got := verdict(t, chain, p); got != tc.want {
					t.Errorf("%v, pairs %v, to port %s: got %q want %q", src, pairs, tc.port, got, tc.want)
				}
				// The answer to an engine that opened the connection.
				p.state = "ESTABLISHED"
				if got := verdict(t, chain, p); got == "DROP" {
					t.Errorf("%v, pairs %v, to port %s: an answer is dropped", src, pairs, tc.port)
				}
			}
		}
	}
}

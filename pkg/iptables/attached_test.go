package iptables

import (
	"errors"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// DATA-77: only the jobs of an app with the add-on may open the engine, by its address too.
// The host of a job decides: it knows what is attached. The host of the engine takes what
// comes from another one.
func TestOnlyAttachedJobsOpenAnEngine(t *testing.T) {
	chain := installed(JobIsolationForwardRules(testOverlay, testBridgeName, testBridge))
	user, data := []string{netpolicy.ServiceUser}, []string{netpolicy.ServiceData}
	const engine = "100.64.14.2"
	// The engine is one of a plugin too, with the client port 7654.
	ports := []string{engine + ":7654/" + DataPortSet}
	attached := []string{UserEngineSet}
	platform := []string{netpolicy.ServiceData, DataSystemSet}
	for _, port := range append([]string{"7654"}, netpolicy.UserDatastoreTCPPorts...) {
		for _, tc := range []struct {
			name string
			p    packet
			want string
		}{
			{"attached", packet{src: user, dst: data, pairs: attached}, "ACCEPT"},
			{"attached, plugin CLI job", packet{src: append([]string{UserPluginAPISet}, user...), dst: data, pairs: attached}, "ACCEPT"},
			{"attached, udp", packet{src: user, dst: data, pairs: attached, proto: "udp"}, "DROP"},
			{"not attached", packet{src: user, dst: data}, "DROP"},
			{"not attached, plugin CLI job", packet{src: append([]string{UserPluginAPISet}, user...), dst: data}, "DROP"},
			{"not attached, platform Postgres", packet{src: user, dst: platform}, "DROP"},
			{"attached, platform Postgres", packet{src: user, dst: platform, pairs: attached}, "ACCEPT"},
			// The engine is gone, and another job has its address already.
			{"attached, no engine any more", packet{src: user, dst: user, pairs: attached}, "DROP"},
			{"attached, a system job in the end", packet{src: user, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, pairs: attached}, "DROP"},
			// An engine can register the address of a job as an engine of any app.
			{"not attached, registered as an engine too", packet{src: []string{netpolicy.ServiceUser, netpolicy.ServiceData}, dst: data, pairs: []string{DataPeerSet}}, "DROP"},
			{"a build", packet{src: []string{netpolicy.ServiceBuild}, dst: data}, "DROP"},
			{"from another host", packet{src: user, dst: data, from: "flannel.1"}, "ACCEPT"},
			{"from another host, udp", packet{src: user, dst: data, from: "flannel.1", proto: "udp"}, "DROP"},
			{"from another host, a system job in the end", packet{src: user, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, from: "flannel.1"}, "DROP"},
			{"from another host, a build", packet{src: []string{netpolicy.ServiceBuild}, dst: data, from: "flannel.1"}, "DROP"},
			// A connection that is open stays, also when the add-on is detached.
			{"open already", packet{src: user, dst: data, state: "ESTABLISHED"}, ""},
		} {
			tc.p.dstIP, tc.p.dport, tc.p.ports = engine, port, ports
			if got := verdict(t, chain, tc.p); got != tc.want {
				t.Errorf("%s, port %s: got %q want %q", tc.name, port, got, tc.want)
			}
		}
	}
	for _, port := range []string{"5433", "3307", "27018", "6380", "9090", "9095", "9093", "9009", "7655"} {
		for _, from := range []string{"", "flannel.1"} {
			if got := verdict(t, chain, packet{src: user, dst: data, pairs: attached, ports: ports, from: from, dstIP: engine, dport: port}); got != "DROP" {
				t.Errorf("attached, from %q, port %s for administration: got %q", from, port, got)
			}
		}
	}
}

// An update replaces the rules that let every job open every engine. The jobs run on, and
// flynn-host fills UserEngineSet only when it has discoverd again: until then, an attached
// app would lose its database.
func TestTheOpenRulesStayUntilTheAddOnsAreKnown(t *testing.T) {
	user, data := []string{netpolicy.ServiceUser}, []string{netpolicy.ServiceData}
	rules := JobIsolationForwardRules(testOverlay, testBridgeName, testBridge)
	c := &fakeChain{t: t, name: "FORWARD"}
	insert := func(rules [][]string) {
		for _, r := range rules {
			if _, err := c.run(append([]string{"-C"}, r...)...); err == nil {
				continue
			}
			if _, err := c.run(append([]string{"-I"}, r...)...); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The version before: the same rules, but for those of the engines.
	n := len(UserToDatastoreRules(testBridgeName))
	at := len(rules) - len(OtherClassDropRules()) - n
	insert(slices.Concat(rules[:at], OpenUserToDatastoreRules(), rules[at+n:]))
	open := packet{src: user, dst: data, dstIP: "100.64.14.2", dport: "5432"}
	attached := open
	attached.pairs = []string{UserEngineSet}
	if got := verdict(t, c.chain(), open); got != "ACCEPT" {
		t.Fatalf("fixture: %q", got)
	}

	insert(rules)
	if err := EnsureRuleOrder(c.run, "FORWARD", forwardRuleOrder(testOverlay, testBridgeName, testBridge)); err != nil {
		t.Fatal(err)
	}
	sys := packet{src: user, dst: []string{netpolicy.ServiceData, netpolicy.ServiceSys}, dstIP: "100.64.14.2", dport: "5432"}
	if got := verdict(t, c.chain(), open); got != "ACCEPT" {
		t.Errorf("before the set is filled: %q", got)
	}
	if got := verdict(t, c.chain(), sys); got != "DROP" {
		t.Errorf("a system job in the end, before the set is filled: %q", got)
	}
	if err := closeDatastores(c.run); err != nil {
		t.Fatal(err)
	}
	if got := verdict(t, c.chain(), open); got != "DROP" {
		t.Errorf("not attached, after it: %q", got)
	}
	if got := verdict(t, c.chain(), attached); got != "ACCEPT" {
		t.Errorf("attached, after it: %q", got)
	}
	if len(c.rules) != len(rules) {
		t.Errorf("%d rules, want %d", len(c.rules), len(rules))
	}
	// Without an answer, or when one cannot be deleted, flynn-host must try again.
	open77 := strings.Join(OpenUserToDatastoreRules()[1], " ")
	for _, fails := range []string{"-S", "-D"} {
		err := closeDatastores(func(args ...string) ([]byte, error) {
			if args[0] == fails {
				return nil, errors.New("xtables lock")
			}
			return []byte("-P FORWARD ACCEPT\n-A " + open77), nil
		})
		if err == nil || !strings.Contains(err.Error(), "xtables lock") {
			t.Errorf("%s fails: %v", fails, err)
		}
	}
}

func TestReplaceUserEngines(t *testing.T) {
	access := func(from, to string) netpolicy.EngineAccess {
		return netpolicy.EngineAccess{From: netip.MustParsePrefix(from), To: netip.MustParseAddr(to)}
	}
	const kept = "100.64.1.2,100.64.2.3"
	k := &fakeIPSetKernel{
		t:       t,
		live:    UserEngineSet,
		sets:    map[string]map[string]bool{UserEngineSet: {kept: true, "100.64.1.9,100.64.2.3": true}},
		mustHas: []string{kept},
	}
	defer stubIPSetExec(t, k.run)()
	if err := ReplaceUserEngines([]netpolicy.EngineAccess{access("100.64.1.2/32", "100.64.2.3"), access("100.64.0.0/16", "100.64.3.4")}); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(k.sets[UserEngineSet])); strings.Join(got, " ") != "100.64.0.0/16,100.64.3.4 "+kept || len(k.sets) != 1 {
		t.Fatalf("live set %v, sets %v", got, k.sets)
	}
	// It has room for each of 500 jobs with each of 200 engines. A set with other settings
	// than the ones that it was created with is an error.
	if want := "create " + UserEngineSet + " hash:net,net family inet maxelem 1048576 -exist"; !slices.Contains(k.calls, want) {
		t.Errorf("no %q in %q", want, k.calls)
	}
	k.calls = nil
	if err := EnsurePairSets(UserEngineSet); err != nil || len(k.calls) != 1 || !strings.Contains(k.calls[0], "maxelem 1048576") {
		t.Errorf("%v %q", err, k.calls)
	}
}

// A new job must not get the engines of the one that had its address.
func TestDropUserEngines(t *testing.T) {
	const other, all = "100.64.1.20,100.64.2.3", "100.64.0.0/16,100.64.3.4"
	k := &fakeIPSetKernel{
		t:       t,
		live:    UserEngineSet,
		sets:    map[string]map[string]bool{UserEngineSet: {"100.64.1.2,100.64.2.3": true, "100.64.1.2,100.64.3.4": true, other: true, all: true}},
		mustHas: []string{other, all},
	}
	defer stubIPSetExec(t, k.run)()
	for range 2 {
		if err := DropUserEngines(net.ParseIP("100.64.1.2")); err != nil {
			t.Fatal(err)
		}
		if got := k.sets[UserEngineSet]; len(got) != 2 {
			t.Fatalf("left %v", got)
		}
	}
	if err := DropUserEngines(nil); err != nil {
		t.Error(err)
	}
}

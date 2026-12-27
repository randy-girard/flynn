package iptables

import (
	"bytes"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/tcprouteport"
)

func ipsetBin() (string, error) {
	path, err := exec.LookPath("ipset")
	if err != nil {
		return "", fmt.Errorf("ipset not found (install the ipset package): %w", err)
	}
	return path, nil
}

// ipsetExec runs the ipset binary with args, feeding stdin when it is not
// nil. Tests replace it with a recorder.
var ipsetExec = func(stdin []byte, args ...string) ([]byte, error) {
	bin, err := ipsetBin()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.CombinedOutput()
}

func ipset(args ...string) error {
	out, err := ipsetExec(nil, args...)
	if err != nil {
		return fmt.Errorf("ipset %s: %s (%s)", strings.Join(args, " "), bytesPreview(out), err)
	}
	return nil
}

// UnionIPs returns unique IPs from a then b. Used so a discoverd snapshot
// cannot drop overlay IPs this host already tracks.
func UnionIPs(a, b []net.IP) []net.IP {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]net.IP, 0, len(a)+len(b))
	for _, group := range [][]net.IP{a, b} {
		for _, ip := range group {
			if ip == nil {
				continue
			}
			k := ip.String()
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, ip)
		}
	}
	return out
}

func bytesPreview(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

// The types of the sets.
const (
	typeIP   = "hash:ip family inet"
	typePair = "hash:net,net family inet" // matched as `src,dst`
	typePort = "hash:ip,port family inet" // matched as `dst,dst`
	// typeAccess is typePair for more than the 65536 entries that a set has room for
	// unless told otherwise: 500 jobs with 200 engines are 100000. Only entries take memory.
	typeAccess = typePair + " maxelem 1048576"
	// typeRoutePort has the window of the ports of TCP routes (tcprouteport), and
	// 3000-3500, which older routes keep. It is matched as `dst`.
	typeRoutePort = "bitmap:port range 3000-29999"
)

// ownTypes are the sets with another type than the rest of their list.
var ownTypes = map[string]string{UserEngineSet: typeAccess, RoutePortSet: typeRoutePort}

func ensureSets(typ string, names ...string) error {
	for _, name := range names {
		typ := typ
		if own, ok := ownTypes[name]; ok {
			typ = own
		}
		if err := ipset(append(append([]string{"create", name}, strings.Fields(typ)...), "-exist")...); err != nil {
			return err
		}
	}
	return nil
}

// EnsureSets creates hash:ip sets if missing.
func EnsureSets(names ...string) error { return ensureSets(typeIP, names...) }

// EnsurePairSets creates hash:net,net sets if missing.
func EnsurePairSets(names ...string) error { return ensureSets(typePair, names...) }

// EnsurePortSets creates hash:ip,port sets, and RoutePortSet, if missing.
func EnsurePortSets(names ...string) error { return ensureSets(typePort, names...) }

// AddSetIP adds addr to set. Missing sets are created.
func AddSetIP(set string, addr net.IP) error {
	if addr == nil {
		return nil
	}
	unlock := lockSet(set)
	defer unlock()
	if err := EnsureSets(set); err != nil {
		return err
	}
	return ipset("add", set, addr.String(), "-exist")
}

// DelSetIP removes addr from set. Missing entries are ignored.
func DelSetIP(set string, addr net.IP) error {
	if addr == nil {
		return nil
	}
	unlock := lockSet(set)
	defer unlock()
	err := ipset("del", set, addr.String())
	if err != nil && strings.Contains(err.Error(), "not added") {
		return nil
	}
	return err
}

// setLocks serialises changes to one named set, so an incremental add or
// delete cannot land on the temporary set between fill and swap, and two
// replaces of the same set cannot share the temporary name.
var setLocks sync.Map // set name -> *sync.Mutex

func lockSet(set string) func() {
	m, _ := setLocks.LoadOrStore(set, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// tempSetName is the scratch set ReplaceSetIPs fills before the swap. ipset
// names are at most 31 characters.
func tempSetName(set string) string { return set + "-swap" }

// ReplaceSetIPs makes set contain exactly addrs.
func ReplaceSetIPs(set string, addrs []net.IP) error {
	var entries []string
	for _, addr := range addrs {
		if addr != nil {
			entries = append(entries, addr.String())
		}
	}
	return replaceSet(set, typeIP, entries)
}

// ReplaceSetPairs makes the pair set contain exactly pairs (source,
// destination).
func ReplaceSetPairs(set string, pairs [][2]net.IP) error {
	var entries []string
	for _, p := range pairs {
		if p[0] != nil && p[1] != nil {
			entries = append(entries, p[0].String()+","+p[1].String())
		}
	}
	return replaceSet(set, typePair, entries)
}

// ReplaceUserEngines makes UserEngineSet contain exactly access.
func ReplaceUserEngines(access []netpolicy.EngineAccess) error {
	entries := make([]string, len(access))
	for i, a := range access {
		entries[i] = a.String()
	}
	return replaceSet(UserEngineSet, typeAccess, entries)
}

// ReplaceRoutePorts makes RoutePortSet contain exactly these ports of TCP routes. No route
// has another port than the ones that a new route can get, or 3000-3500 when it is older.
func ReplaceRoutePorts(ports []int) error {
	var entries []string
	for _, p := range ports {
		if tcprouteport.Allowed(p) || p >= 3000 && p <= 3500 {
			entries = append(entries, strconv.Itoa(p))
		}
	}
	return replaceSet(RoutePortSet, typeRoutePort, entries)
}

// DropUserEngines takes every engine of the job with this address out of UserEngineSet.
func DropUserEngines(job net.IP) error {
	if job == nil {
		return nil
	}
	unlock := lockSet(UserEngineSet)
	defer unlock()
	if err := EnsurePairSets(UserEngineSet); err != nil {
		return err
	}
	out, err := ipsetExec(nil, "save", UserEngineSet)
	if err != nil {
		return fmt.Errorf("ipset save %s: %s (%s)", UserEngineSet, bytesPreview(out), err)
	}
	var del strings.Builder
	for _, line := range strings.Split(string(out), "\n") {
		if entry, ok := strings.CutPrefix(line, "add "+UserEngineSet+" "+job.String()+","); ok {
			fmt.Fprintf(&del, "del %s %s,%s\n", UserEngineSet, job, entry)
		}
	}
	if del.Len() == 0 {
		return nil
	}
	if out, err := ipsetExec([]byte(del.String()), "-exist", "restore"); err != nil {
		return fmt.Errorf("ipset restore %s: %s (%s)", UserEngineSet, bytesPreview(out), err)
	}
	return nil
}

// ReplaceSetPorts makes the port set contain exactly the TCP ports.
func ReplaceSetPorts(set string, ports []netpolicy.EnginePort) error {
	var entries []string
	for _, p := range ports {
		if p.IP != nil {
			entries = append(entries, fmt.Sprintf("%s,tcp:%d", p.IP, p.Port))
		}
	}
	return replaceSet(set, typePort, entries)
}

// replaceSet makes set contain exactly entries without ever emptying it.
// Every isolation rule matches `--match-set <set>`, so a flush followed by
// one add per IP left user jobs unmatched (unrestricted) until the last add.
// One `ipset restore` fills a temporary set and swaps it with the live set;
// the swap is a single kernel operation, so a packet sees either the old or
// the new contents. On error the live set is left as it was.
func replaceSet(set, typ string, entries []string) error {
	unlock := lockSet(set)
	defer unlock()
	if err := ensureSets(typ, set); err != nil {
		return err
	}
	tmp := tempSetName(set)
	var b strings.Builder
	fmt.Fprintf(&b, "create %s %s\n", tmp, typ)
	fmt.Fprintf(&b, "flush %s\n", tmp)
	for _, e := range entries {
		fmt.Fprintf(&b, "add %s %s\n", tmp, e)
	}
	fmt.Fprintf(&b, "swap %s %s\n", tmp, set)
	fmt.Fprintf(&b, "destroy %s\n", tmp)
	out, err := ipsetExec([]byte(b.String()), "-exist", "restore")
	if err != nil {
		return fmt.Errorf("ipset restore %s: %s (%s)", set, bytesPreview(out), err)
	}
	return nil
}

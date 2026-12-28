package iptables

// UnknownJobDropRules drop NEW packets that come from the jobs of this host with a source
// in none of the class sets. Every rule of EnableJobIsolation asks for one, so without these
// such a packet passes. The host lets a job send only with its own address (host/portguard),
// which is in a set before the job starts, so nothing should match.
func UnknownJobDropRules(bridge string) [][]string {
	var rules [][]string
	for _, chain := range []string{"FORWARD", "INPUT"} {
		rule := []string{chain, "-i", bridge}
		for _, set := range IsolationSets() {
			rule = append(rule, "-m", "set", "!", "--match-set", set, "src")
		}
		rules = append(rules, append(rule, "-m", "conntrack", "--ctstate", "NEW", "-j", "DROP"))
	}
	return rules
}

// DropUnknownJobs installs UnknownJobDropRules. Call it after EnableJobIsolation, which makes
// the sets, and not on a host whose jobs run virtual machines with addresses of their own.
func DropUnknownJobs(bridge string) error {
	for _, args := range UnknownJobDropRules(bridge) {
		if err := insertIfMissing(args[0]+" unknown jobs", args); err != nil {
			return err
		}
	}
	return nil
}

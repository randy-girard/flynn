package iptables

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// BlockIPv6 drops all IPv6 that comes from the jobs behind bridge: to other jobs of the host,
// and to the host. Their network has no IPv6, but the kernel gives each interface a
// link-local address, and the rules of EnableJobIsolation are for IPv4 only.
func BlockIPv6(bridge string) error {
	if _, err := os.Stat("/proc/net/if_inet6"); os.IsNotExist(err) {
		return nil // no IPv6 in this kernel
	}
	// Frames between two ports of the bridge pass ip6tables only with this.
	if err := os.WriteFile("/proc/sys/net/bridge/bridge-nf-call-ip6tables", []byte("1\n"), 0644); err != nil {
		return err
	}
	return blockIPv6(func(args ...string) ([]byte, error) {
		out, err := exec.Command("ip6tables", append([]string{"--wait"}, args...)...).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("ip6tables %s: %s (%s)", strings.Join(args, " "), out, err)
		}
		return out, nil
	}, bridge)
}

func blockIPv6(run IPTables, bridge string) error {
	for _, chain := range []string{"FORWARD", "INPUT"} {
		rule := []string{chain, "-i", bridge, "-j", "DROP"}
		if _, err := run(append([]string{"-C"}, rule...)...); err == nil {
			continue
		}
		if _, err := run(append([]string{"-I"}, rule...)...); err != nil {
			return err
		}
	}
	return nil
}

package portguard

import (
	"net"
	"testing"

	"github.com/vishvananda/netlink"
)

var (
	testMAC = net.HardwareAddr{0xfe, 1, 2, 3, 4, 5}
	testIP  = net.IPv4(100, 100, 7, 9)
)

func TestCheckRefusesWhatIsNoAddressOfAJob(t *testing.T) {
	if ip, err := check(testMAC, testIP); err != nil || len(ip) != 4 {
		t.Fatalf("check = %v, %v", ip, err)
	}
	for name, c := range map[string]struct {
		mac net.HardwareAddr
		ip  net.IP
	}{
		"no address":    {testMAC, nil},
		"IPv6":          {testMAC, net.ParseIP("fd00::1")},
		"0.0.0.0":       {testMAC, net.IPv4zero},
		"no MAC":        {nil, testIP},
		"a short MAC":   {testMAC[:5], testIP},
		"a zero MAC":    {make(net.HardwareAddr, 6), testIP},
		"an EUI-64 MAC": {make(net.HardwareAddr, 8), testIP},
	} {
		if _, err := check(c.mac, c.ip); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestFiltersEndWithADropOfEverything(t *testing.T) {
	fs := filters(4, testMAC, testIP.To4())
	last := fs[len(fs)-1]
	if last.Priority != prioDrop || last.Protocol != ethAll || last.Sel.Keys[0].Mask != 0 || last.Actions[0].Attrs().Action != netlink.TC_ACT_SHOT {
		t.Errorf("the last filter does not drop everything: %+v", last)
	}
	for _, f := range fs[:len(fs)-1] {
		if f.Priority >= prioDrop {
			t.Errorf("the filter for protocol %#x comes after the drop", f.Protocol)
		}
		if f.Protocol != ethIPv4 && f.Protocol != ethARP {
			t.Errorf("protocol %#x is let through", f.Protocol)
		}
	}
}

// Package portguard ties the host side of a job's network interface to the one address that
// the job got (CORE-102).
//
// Every isolation rule of pkg/iptables knows a job by its source address. A build job runs
// the code of a tenant with CAP_NET_ADMIN and CAP_NET_RAW, so it can send with any address:
// one that no rule knows, that of another job, or that of the host. The kernel therefore
// drops what comes out of the job's interface unless the source is the job's own MAC and
// IPv4 address, before the bridge learns the MAC or a rule sees the packet. Everything but
// IPv4 and ARP is dropped too: IPv6, and frames with a VLAN tag, which iptables does not see.
//
// The filters belong to the interface and go with it, so nothing is left to clean up.
package portguard

import (
	"encoding/binary"
	"fmt"
	"net"
	"unsafe"

	"github.com/vishvananda/netlink"
)

const (
	ethIPv4 = 0x0800
	ethARP  = 0x0806
	ethAll  = 0x0003

	// ingress is the parent of the filters of an ingress qdisc ("ffff:").
	ingress = 0xffff0000
)

// The priorities say which filter is which. The drop is added last, so an interface that
// has it has all of them. A new set of filters needs new priorities.
const (
	prioIPv4 = 10
	prioARP  = 11
	prioDrop = 12
)

// key is one comparison of 4 bytes at off. off counts from the network header, so the
// Ethernet header is at -14 to -1.
type key struct {
	off       int32
	mask, val [4]byte
}

func exact(off int32, v ...byte) key {
	k := key{off: off}
	for i := range v {
		k.mask[i], k.val[i] = 0xff, v[i]
	}
	return k
}

// sourceMAC compares the source address of the Ethernet header.
func sourceMAC(mac net.HardwareAddr) []key {
	return []key{exact(-8, mac[:4]...), exact(-4, mac[4:]...)}
}

func ipv4Keys(mac net.HardwareAddr, ip net.IP) []key {
	return append(sourceMAC(mac), exact(12, ip...))
}

// arpKeys compares the Ethernet header, the form of the ARP packet (Ethernet and IPv4) and
// the sender in it, for requests and answers alike.
func arpKeys(mac net.HardwareAddr, ip net.IP) []key {
	return append(sourceMAC(mac),
		exact(0, 0, 1, 8, 0),
		exact(4, 6, 4),
		exact(8, mac[:4]...),
		exact(12, mac[4], mac[5], ip[0], ip[1]),
		exact(16, ip[2], ip[3]),
	)
}

// raw is the bytes of a key as netlink wants them. The type of the field is a number, but
// this version of the library passes it on without a change of the byte order.
func raw(b [4]byte) uint32 { return *(*uint32)(unsafe.Pointer(&b)) }

func filter(index int, prio, proto uint16, act netlink.TcAct, keys []key) *netlink.U32 {
	sel := &netlink.TcU32Sel{Flags: netlink.TC_U32_TERMINAL}
	for _, k := range keys {
		sel.Keys = append(sel.Keys, netlink.TcU32Key{Off: k.off, Mask: raw(k.mask), Val: raw(k.val)})
	}
	return &netlink.U32{
		FilterAttrs: netlink.FilterAttrs{LinkIndex: index, Parent: ingress, Priority: prio, Protocol: proto},
		Sel:         sel,
		Actions:     []netlink.Action{&netlink.GenericAction{ActionAttrs: netlink.ActionAttrs{Action: act}}},
	}
}

func filters(index int, mac net.HardwareAddr, ip net.IP) []*netlink.U32 {
	return []*netlink.U32{
		filter(index, prioIPv4, ethIPv4, netlink.TC_ACT_OK, ipv4Keys(mac, ip)),
		filter(index, prioARP, ethARP, netlink.TC_ACT_OK, arpKeys(mac, ip)),
		filter(index, prioDrop, ethAll, netlink.TC_ACT_SHOT, []key{{}}),
	}
}

// check is what both addresses must be. A filter for an address that is cut short would
// let more through than one job may send.
func check(mac net.HardwareAddr, ip net.IP) (net.IP, error) {
	v4 := ip.To4()
	if v4 == nil || v4.IsUnspecified() {
		return nil, fmt.Errorf("%q is no IPv4 address of a job", ip)
	}
	if len(mac) != 6 || binary.BigEndian.Uint32(mac[:4]) == 0 && mac[4] == 0 && mac[5] == 0 {
		return nil, fmt.Errorf("%q is no MAC address of a job", mac)
	}
	return v4, nil
}

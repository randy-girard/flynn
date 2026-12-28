package portguard

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// lab is a host with a bridge and two jobs on it, each in a network namespace of its own.
type lab struct {
	host, a, b space
	index      int // of the host side of a
}

const (
	bridgeIP = "10.77.0.1"
	jobAIP   = "10.77.0.2"
	jobBIP   = "10.77.0.3"
	otherIP  = "10.77.0.99" // nobody has it
)

var (
	bridgeMAC = net.HardwareAddr{0xfe, 0, 0, 0, 0, 1}
	jobAMAC   = net.HardwareAddr{0xfe, 0, 0, 0, 0, 2}
	jobBMAC   = net.HardwareAddr{0xfe, 0, 0, 0, 0, 3}
	broadcast = net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
)

// space runs functions in one network namespace.
type space chan func()

func newSpace(t *testing.T) (space, netns.NsHandle) {
	s, ready := make(space), make(chan error)
	var ns netns.NsHandle
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		err := syscall.Unshare(syscall.CLONE_NEWNET)
		if err == nil {
			// netns.Get asks for the namespace of the process, which is another one.
			ns, err = netns.GetFromPath(fmt.Sprintf("/proc/self/task/%d/ns/net", syscall.Gettid()))
		}
		ready <- err
		for f := range s {
			f()
		}
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(s); ns.Close() })
	return s, ns
}

func (s space) do(t *testing.T, what string, f func() error) {
	t.Helper()
	done := make(chan error)
	s <- func() { done <- f() }
	if err := <-done; err != nil {
		t.Fatalf("%s: %s", what, err)
	}
}

func newLab(t *testing.T) *lab {
	if os.Geteuid() != 0 {
		t.Skip("needs root to make network namespaces")
	}
	l := &lab{}
	var aNS, bNS netns.NsHandle
	l.host, _ = newSpace(t)
	l.a, aNS = newSpace(t)
	l.b, bNS = newSpace(t)
	l.host.do(t, "bridge", func() error {
		attrs := netlink.NewLinkAttrs()
		attrs.Name = "br0"
		br := &netlink.Bridge{LinkAttrs: attrs}
		if err := netlink.LinkAdd(br); err != nil {
			return err
		}
		if err := netlink.LinkSetHardwareAddr(br, bridgeMAC); err != nil {
			return err
		}
		addr, _ := netlink.ParseAddr(bridgeIP + "/24")
		if err := netlink.AddrAdd(br, addr); err != nil {
			return err
		}
		for name, ns := range map[string]netns.NsHandle{"hosta": aNS, "hostb": bNS} {
			attrs := netlink.NewLinkAttrs()
			attrs.Name = name
			if err := netlink.LinkAdd(&netlink.Veth{LinkAttrs: attrs, PeerName: "p" + name}); err != nil {
				return err
			}
			peer, err := netlink.LinkByName("p" + name)
			if err != nil {
				return err
			}
			if err := netlink.LinkSetNsFd(peer, int(ns)); err != nil {
				return err
			}
			link, err := netlink.LinkByName(name)
			if err != nil {
				return err
			}
			if err := netlink.LinkSetMaster(link, br); err != nil {
				return err
			}
			if err := netlink.LinkSetUp(link); err != nil {
				return err
			}
			if name == "hosta" {
				l.index = link.Attrs().Index
			}
		}
		return netlink.LinkSetUp(br)
	})
	up := func(peer, ip string, mac net.HardwareAddr) func() error {
		return func() error {
			link, err := netlink.LinkByName(peer)
			if err != nil {
				return err
			}
			if err := netlink.LinkSetHardwareAddr(link, mac); err != nil {
				return err
			}
			addr, _ := netlink.ParseAddr(ip + "/24")
			if err := netlink.AddrAdd(link, addr); err != nil {
				return err
			}
			return netlink.LinkSetUp(link)
		}
	}
	l.a.do(t, "job a", up("phosta", jobAIP, jobAMAC))
	l.b.do(t, "job b", up("phostb", jobBIP, jobBMAC))
	return l
}

func htons(v uint16) int { return int(v<<8 | v>>8) }

// capture returns a socket for all frames that reach the interface name of the namespace.
func capture(name string) (int, *net.Interface, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return 0, nil, err
	}
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW, htons(syscall.ETH_P_ALL))
	if err != nil {
		return 0, nil, err
	}
	if err := syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: uint16(htons(syscall.ETH_P_ALL)), Ifindex: iface.Index}); err != nil {
		return 0, nil, err
	}
	return fd, iface, syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Usec: 50000})
}

func send(t *testing.T, s space, name string, frame []byte) {
	t.Helper()
	s.do(t, "send", func() error {
		fd, iface, err := capture(name)
		if err != nil {
			return err
		}
		defer syscall.Close(fd)
		return syscall.Sendto(fd, frame, 0, &syscall.SockaddrLinklayer{Ifindex: iface.Index, Halen: 6})
	})
}

// markLen is the length of what arrives puts behind a frame.
const markLen = 24

// arrives sends frame from job a and reports whether it reaches job b or the host.
func (l *lab) arrives(t *testing.T, frame []byte) bool {
	t.Helper()
	mark := []byte(fmt.Sprintf("%0*d", markLen, time.Now().UnixNano()))
	frame = append(append([]byte(nil), frame...), mark...)
	fds := map[string]int{}
	for name, s := range map[string]space{"phostb": l.b, "br0": l.host} {
		s.do(t, "capture", func() error {
			fd, _, err := capture(name)
			fds[name] = fd
			return err
		})
	}
	// The frame before can have moved the MAC of job b in the table of the bridge.
	send(t, l.b, "phostb", ether(broadcast, jobBMAC, ethARP, arp(1, jobBMAC, jobBIP, jobBIP)))
	send(t, l.a, "phosta", frame)
	got := false
	buf := make([]byte, 2048)
	for _, fd := range fds {
		for end := time.Now().Add(150 * time.Millisecond); !got && time.Now().Before(end); {
			n, _, err := syscall.Recvfrom(fd, buf, 0)
			got = err == nil && bytes.Contains(buf[:n], mark)
		}
		syscall.Close(fd)
	}
	return got
}

func ether(dst, src net.HardwareAddr, proto uint16, body []byte) []byte {
	f := append(append([]byte(nil), dst...), src...)
	return append(binary.BigEndian.AppendUint16(f, proto), body...)
}

// ipv4 is a UDP packet, or a later fragment of one. A bridge drops one whose length or
// checksum is wrong.
func ipv4(src, dst string, fragment uint16) []byte {
	h := make([]byte, 28)
	h[0], h[8], h[9] = 0x45, 64, 17
	binary.BigEndian.PutUint16(h[2:], uint16(len(h)+markLen))
	binary.BigEndian.PutUint16(h[6:], fragment)
	copy(h[12:], net.ParseIP(src).To4())
	copy(h[16:], net.ParseIP(dst).To4())
	sum := uint32(0)
	for i := 0; i < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(h[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(h[10:], ^uint16(sum))
	return h
}

func arp(op byte, senderMAC net.HardwareAddr, sender, target string) []byte {
	p := append([]byte{0, 1, 8, 0, 6, 4, 0, op}, senderMAC...)
	p = append(p, net.ParseIP(sender).To4()...)
	p = append(p, make([]byte, 6)...)
	return append(p, net.ParseIP(target).To4()...)
}

func vlan(frame []byte) []byte {
	return append(append(append([]byte(nil), frame[:12]...), 0x81, 0, 0, 5), frame[12:]...)
}

func TestAJobSendsOnlyWithItsOwnAddress(t *testing.T) {
	l := newLab(t)
	own := ether(jobBMAC, jobAMAC, ethIPv4, ipv4(jobAIP, jobBIP, 0))
	good := map[string][]byte{
		"its own address":               own,
		"its own address, to the host":  ether(bridgeMAC, jobAMAC, ethIPv4, ipv4(jobAIP, bridgeIP, 0)),
		"a later fragment":              ether(jobBMAC, jobAMAC, ethIPv4, ipv4(jobAIP, jobBIP, 100)),
		"ARP request":                   ether(broadcast, jobAMAC, ethARP, arp(1, jobAMAC, jobAIP, jobBIP)),
		"ARP answer":                    ether(jobBMAC, jobAMAC, ethARP, arp(2, jobAMAC, jobAIP, jobBIP)),
		"ARP that announces an address": ether(broadcast, jobAMAC, ethARP, arp(1, jobAMAC, jobAIP, jobAIP)),
	}
	otherHardware := arp(1, jobAMAC, jobAIP, jobBIP)
	otherHardware[1] = 6
	longAddress := arp(1, jobAMAC, jobAIP, jobBIP)
	longAddress[4] = 8
	bad := map[string][]byte{
		"an address that nobody has":           ether(jobBMAC, jobAMAC, ethIPv4, ipv4(otherIP, jobBIP, 0)),
		"the address of the other job":         ether(bridgeMAC, jobAMAC, ethIPv4, ipv4(jobBIP, bridgeIP, 0)),
		"the address of the host":              ether(jobBMAC, jobAMAC, ethIPv4, ipv4(bridgeIP, jobBIP, 0)),
		"an address outside":                   ether(jobBMAC, jobAMAC, ethIPv4, ipv4("8.8.8.8", jobBIP, 0)),
		"0.0.0.0":                              ether(jobBMAC, jobAMAC, ethIPv4, ipv4("0.0.0.0", jobBIP, 0)),
		"one bit off":                          ether(jobBMAC, jobAMAC, ethIPv4, ipv4("10.77.0.6", jobBIP, 0)),
		"the MAC of the other job":             ether(bridgeMAC, jobBMAC, ethIPv4, ipv4(jobAIP, bridgeIP, 0)),
		"a MAC with another end":               ether(jobBMAC, net.HardwareAddr{0xfe, 0, 0, 0, 0, 9}, ethIPv4, ipv4(jobAIP, jobBIP, 0)),
		"a MAC with another start":             ether(jobBMAC, net.HardwareAddr{0xfa, 0, 0, 0, 0, 2}, ethIPv4, ipv4(jobAIP, jobBIP, 0)),
		"ARP for the address of the host":      ether(broadcast, jobAMAC, ethARP, arp(2, jobAMAC, bridgeIP, jobBIP)),
		"ARP for the address of the other job": ether(broadcast, jobAMAC, ethARP, arp(1, jobAMAC, jobBIP, jobBIP)),
		"ARP with the MAC of the other job":    ether(broadcast, jobAMAC, ethARP, arp(2, jobBMAC, jobAIP, jobBIP)),
		"ARP in a frame of the other job":      ether(broadcast, jobBMAC, ethARP, arp(2, jobAMAC, jobAIP, jobBIP)),
		"ARP of other hardware":                ether(broadcast, jobAMAC, ethARP, otherHardware),
		"ARP with long addresses":              ether(broadcast, jobAMAC, ethARP, longAddress),
		"IPv6":                                 ether(broadcast, jobAMAC, 0x86dd, append([]byte{0x60, 0, 0, 0, 0, 28 + markLen, 17, 64}, make([]byte, 60)...)),
		"a VLAN tag":                           vlan(own),
		"two VLAN tags":                        vlan(vlan(own)),
		"another protocol":                     ether(jobBMAC, jobAMAC, 0x88b5, make([]byte, 60)),
		"RARP":                                 ether(jobBMAC, jobAMAC, 0x8035, arp(1, jobAMAC, jobAIP, jobBIP)),
	}
	for name, f := range good {
		if !l.arrives(t, f) {
			t.Fatalf("the lab is broken: %s does not arrive without the filters", name)
		}
	}
	for name, f := range bad {
		if !l.arrives(t, f) {
			t.Fatalf("the lab proves nothing: %s does not arrive without the filters", name)
		}
	}
	l.host.do(t, "attach", func() error { return Attach("hosta", jobAMAC, net.ParseIP(jobAIP)) })
	for name, f := range good {
		if !l.arrives(t, f) {
			t.Errorf("%s: dropped", name)
		}
	}
	for name, f := range bad {
		if l.arrives(t, f) {
			t.Errorf("%s: let through", name)
		}
	}
}

// A MAC that the bridge learned from a forged frame would lead the traffic of the other
// job to this one.
func TestAForgedFrameTeachesTheBridgeNothing(t *testing.T) {
	l := newLab(t)
	port := func() (index int) {
		l.host.do(t, "bridge table", func() error {
			fdb, err := netlink.NeighList(0, syscall.AF_BRIDGE)
			for _, n := range fdb {
				if bytes.Equal(n.HardwareAddr, jobBMAC) && n.State&netlink.NUD_PERMANENT == 0 {
					index = n.LinkIndex
				}
			}
			return err
		})
		return
	}
	forged := ether(broadcast, jobBMAC, ethIPv4, ipv4(jobAIP, jobBIP, 0))
	l.arrives(t, forged)
	if port() != l.index {
		t.Fatal("the lab proves nothing: without the filters the bridge did not learn the MAC")
	}
	l = newLab(t)
	l.host.do(t, "attach", func() error { return Attach("hosta", jobAMAC, net.ParseIP(jobAIP)) })
	l.arrives(t, forged)
	if port() == l.index {
		t.Error("the bridge learned the MAC of the other job on the port of this one")
	}
}

func TestConnectionsOfAJobWorkWithTheFilters(t *testing.T) {
	l := newLab(t)
	l.host.do(t, "attach", func() error {
		if err := Attach("hosta", jobAMAC, net.ParseIP(jobAIP)); err != nil {
			return err
		}
		return Attach("hostb", jobBMAC, net.ParseIP(jobBIP))
	})
	for _, s := range []struct {
		name, ip string
		space    space
	}{{"the other job", jobBIP, l.b}, {"the host", bridgeIP, l.host}} {
		var ln net.Listener
		s.space.do(t, "listen", func() (err error) { ln, err = net.Listen("tcp4", s.ip+":0"); return })
		go func() {
			if c, err := ln.Accept(); err == nil {
				c.Write(bytes.Repeat([]byte("x"), 1<<20))
				c.Close()
			}
		}()
		l.a.do(t, "connect to "+s.name, func() error {
			c, err := net.DialTimeout("tcp4", ln.Addr().String(), 5*time.Second)
			if err != nil {
				return err
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(10 * time.Second))
			var b bytes.Buffer
			if _, err := b.ReadFrom(c); err != nil || b.Len() != 1<<20 {
				return fmt.Errorf("%d bytes, %v", b.Len(), err)
			}
			return nil
		})
		ln.Close()
	}
}

func TestAttachAgain(t *testing.T) {
	l := newLab(t)
	count := func() (n int) {
		l.host.do(t, "filters", func() error {
			link, err := netlink.LinkByName("hosta")
			if err != nil {
				return err
			}
			fs, err := netlink.FilterList(link, ingress)
			n = len(fs)
			return err
		})
		return
	}
	attachA := func() error { return Attach("hosta", jobAMAC, net.ParseIP(jobAIP)) }
	l.host.do(t, "attach", attachA)
	first := count()
	l.host.do(t, "attach again", attachA)
	if n := count(); first < 3 || n != first {
		t.Errorf("%d filters, and %d after a second time", first, n)
	}
	// A flynn-host that was killed before it had added the drop.
	l.host.do(t, "remove the drop", func() error {
		link, err := netlink.LinkByName("hosta")
		if err != nil {
			return err
		}
		return netlink.FilterDel(&netlink.GenericFilter{FilterAttrs: netlink.FilterAttrs{LinkIndex: link.Attrs().Index, Parent: ingress, Priority: prioDrop, Protocol: ethAll}})
	})
	forged := ether(jobBMAC, jobAMAC, ethIPv4, ipv4(otherIP, jobBIP, 0))
	if !l.arrives(t, forged) {
		t.Fatal("the lab proves nothing: the drop is still there")
	}
	l.host.do(t, "attach after a stop", attachA)
	if n := count(); n != first {
		t.Errorf("%d filters after a stop, want %d", n, first)
	}
	if l.arrives(t, forged) {
		t.Error("a forged address gets through after a stop")
	}
}

func TestAttachToNoInterface(t *testing.T) {
	l := newLab(t)
	l.host.do(t, "attach", func() error {
		if err := Attach("nosuch", jobAMAC, net.ParseIP(jobAIP)); err == nil {
			return fmt.Errorf("no error for an interface that is not there")
		}
		if err := Attach("hosta", jobAMAC, nil); err == nil {
			return fmt.Errorf("no error without an address")
		}
		return nil
	})
}

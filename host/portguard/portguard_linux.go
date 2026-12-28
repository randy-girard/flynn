package portguard

import (
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
)

// Attach lets only packets from mac and ip out of the job behind the host interface name.
// It does nothing when the interface has the filters already, so a flynn-host that starts
// again can call it for the jobs that run. After an error the interface may be open.
func Attach(name string, mac net.HardwareAddr, ip net.IP) error {
	h, err := netlink.NewHandle()
	if err != nil {
		return err
	}
	defer h.Delete()
	return attach(h, name, mac, ip)
}

func attach(h *netlink.Handle, name string, mac net.HardwareAddr, ip net.IP) error {
	v4, err := check(mac, ip)
	if err != nil {
		return err
	}
	link, err := h.LinkByName(name)
	if err != nil {
		return fmt.Errorf("interface %s: %w", name, err)
	}
	qdisc := &netlink.Ingress{QdiscAttrs: netlink.QdiscAttrs{
		LinkIndex: link.Attrs().Index,
		Handle:    netlink.MakeHandle(0xffff, 0),
		Parent:    netlink.HANDLE_INGRESS,
	}}
	have, err := h.FilterList(link, ingress)
	if err != nil {
		return fmt.Errorf("reading the filters of %s: %w", name, err)
	}
	for _, f := range have {
		if f.Attrs().Priority == prioDrop {
			return nil
		}
	}
	// A flynn-host that ended in between can have left some of them.
	if len(have) > 0 {
		if err := h.QdiscDel(qdisc); err != nil {
			return fmt.Errorf("removing the unfinished filters of %s: %w", name, err)
		}
	}
	if err := h.QdiscReplace(qdisc); err != nil {
		return fmt.Errorf("adding an ingress qdisc to %s (kernel module sch_ingress): %w", name, err)
	}
	for _, f := range filters(link.Attrs().Index, mac, v4) {
		if err := h.FilterAdd(f); err != nil {
			return fmt.Errorf("adding a filter to %s (kernel modules cls_u32 and act_gact): %w", name, err)
		}
	}
	return nil
}

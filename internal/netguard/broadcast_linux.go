//go:build linux

package netguard

import (
	"encoding/binary"
	"net"
	"syscall"
)

// nlaTypeMask selects the attribute type from a netlink route attribute header;
// the upper bits carry flags such as NLA_F_NESTED.
const nlaTypeMask = 0x3fff

// nlmDumpInterrupted is Linux's NLM_F_DUMP_INTR flag. An interrupted address
// dump can omit interfaces.
const nlmDumpInterrupted = 0x10

// platformBroadcastAddrs reads the IPv4 broadcast address each interface
// registered with the kernel. Linux permits IFA_BROADCAST to differ from
// addr | ^mask, so these cannot be derived from the interface prefixes.
func platformBroadcastAddrs() ([]net.IP, error) {
	rib, err := syscall.NetlinkRIB(syscall.RTM_GETADDR, syscall.AF_INET)
	if err != nil {
		return nil, err
	}
	msgs, err := syscall.ParseNetlinkMessage(rib)
	if err != nil {
		return nil, err
	}
	return broadcastIPsFromMessages(msgs)
}

// broadcastIPsFromMessages extracts the IPv4 IFA_BROADCAST values from a
// netlink address dump. A malformed or interrupted dump cannot establish
// which addresses are safe to use as sources.
//
// The attributes are walked here rather than with syscall.ParseNetlinkRouteAttr,
// which slices the payload at an aligned offset without checking that the
// offset fits: a declared length of 5 with no padding panics.
func broadcastIPsFromMessages(msgs []syscall.NetlinkMessage) ([]net.IP, error) {
	var out []net.IP
	for i := range msgs {
		msg := &msgs[i]
		if msg.Header.Flags&nlmDumpInterrupted != 0 {
			return nil, syscall.EINVAL
		}
		switch msg.Header.Type {
		case syscall.NLMSG_ERROR, syscall.NLMSG_OVERRUN:
			return nil, syscall.EINVAL
		case syscall.NLMSG_DONE:
			if len(msg.Data) != 0 && (len(msg.Data) < 4 || binary.NativeEndian.Uint32(msg.Data[:4]) != 0) {
				return nil, syscall.EINVAL
			}
			continue
		case syscall.RTM_NEWADDR:
		default:
			continue
		}
		if len(msg.Data) < syscall.SizeofIfAddrmsg {
			return nil, syscall.EINVAL
		}
		attrs := msg.Data[syscall.SizeofIfAddrmsg:]
		for len(attrs) != 0 {
			if len(attrs) < syscall.SizeofRtAttr {
				return nil, syscall.EINVAL
			}
			length := int(binary.NativeEndian.Uint16(attrs[0:2]))
			aligned := align4(length)
			attrType := binary.NativeEndian.Uint16(attrs[2:4])
			if length < syscall.SizeofRtAttr || aligned > len(attrs) {
				return nil, syscall.EINVAL
			}
			value := attrs[syscall.SizeofRtAttr:length]
			if attrType&nlaTypeMask == syscall.IFA_BROADCAST {
				if len(value) != net.IPv4len {
					return nil, syscall.EINVAL
				}
				out = append(out, net.IPv4(value[0], value[1], value[2], value[3]))
			}
			attrs = attrs[aligned:]
		}
	}
	return out, nil
}

// align4 rounds a netlink attribute length up to the 4-byte boundary the kernel
// pads attributes to.
func align4(n int) int {
	return (n + 3) &^ 3
}

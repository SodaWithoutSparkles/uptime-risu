//go:build linux

package netguard

// Phase 24 review fix: syscall.ParseNetlinkRouteAttr slices the address payload
// at SizeofIfAddrmsg without checking its length, so a truncated RTM_NEWADDR
// message panics. The extraction helper must screen the length and skip
// short or malformed messages.

import (
	"encoding/binary"
	"net"
	"syscall"
	"testing"
)

// ifAddrMessage wraps serialised attributes in a netlink address message. The
// ifaddrmsg header itself is left zeroed: the helper only reads the attributes.
func ifAddrMessage(attrs ...[]byte) syscall.NetlinkMessage {
	data := make([]byte, syscall.SizeofIfAddrmsg)
	for _, attr := range attrs {
		data = append(data, attr...)
	}
	return syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{Type: syscall.RTM_NEWADDR},
		Data:   data,
	}
}

// rtAttr serialises one route attribute with netlink's 4-byte alignment. The
// recorded length excludes the padding, as the kernel and syscall expect.
func rtAttr(attrType uint16, value []byte) []byte {
	length := syscall.SizeofRtAttr + len(value)
	b := make([]byte, length)
	binary.NativeEndian.PutUint16(b[0:2], uint16(length))
	binary.NativeEndian.PutUint16(b[2:4], attrType)
	copy(b[syscall.SizeofRtAttr:], value)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// TestBroadcastIPsFromMessagesExtracts: the IFA_BROADCAST value is returned and
// the other address attributes are ignored.
func TestBroadcastIPsFromMessagesExtracts(t *testing.T) {
	msgs := []syscall.NetlinkMessage{
		ifAddrMessage(
			rtAttr(syscall.IFA_ADDRESS, net.IPv4(192, 168, 7, 10).To4()),
			rtAttr(syscall.IFA_BROADCAST, net.IPv4(192, 168, 7, 200).To4()),
			rtAttr(syscall.IFA_LOCAL, net.IPv4(192, 168, 7, 10).To4()),
		),
	}
	got, err := broadcastIPsFromMessages(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("broadcastIPsFromMessages() = %v, want one address", got)
	}
	if want := net.ParseIP("192.168.7.200"); !got[0].Equal(want) {
		t.Errorf("broadcast = %v, want %v", got[0], want)
	}
}

func TestBroadcastIPsFromMessagesRejectsIncompleteDump(t *testing.T) {
	// An attribute that claims to be longer than the message payload.
	badLength := make([]byte, syscall.SizeofRtAttr+net.IPv4len)
	binary.NativeEndian.PutUint16(badLength[0:2], 100)
	binary.NativeEndian.PutUint16(badLength[2:4], syscall.IFA_BROADCAST)
	copy(badLength[syscall.SizeofRtAttr:], net.IPv4(192, 168, 7, 201).To4())

	// The aligned next offset would be 8, beyond the 5-byte attribute.
	unpadded := make([]byte, syscall.SizeofRtAttr+1)
	binary.NativeEndian.PutUint16(unpadded[0:2], uint16(len(unpadded)))
	binary.NativeEndian.PutUint16(unpadded[2:4], syscall.IFA_LABEL)

	valid := ifAddrMessage(rtAttr(syscall.IFA_BROADCAST, net.IPv4(192, 168, 7, 202).To4()))
	for name, msg := range map[string]syscall.NetlinkMessage{
		"truncated address header":   {Header: syscall.NlMsghdr{Type: syscall.RTM_NEWADDR}, Data: []byte{0, 0}},
		"truncated attribute header": ifAddrMessage([]byte{0, 0}),
		"bad attribute length":       ifAddrMessage(badLength),
		"bad broadcast length":       ifAddrMessage(rtAttr(syscall.IFA_BROADCAST, []byte{192, 168, 7})),
		"missing padding":            ifAddrMessage(unpadded),
		"interrupted dump":           {Header: syscall.NlMsghdr{Type: syscall.NLMSG_DONE, Flags: nlmDumpInterrupted}},
		"failed dump":                {Header: syscall.NlMsghdr{Type: syscall.NLMSG_DONE}, Data: []byte{0xff, 0xff, 0xff, 0xff}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := broadcastIPsFromMessages([]syscall.NetlinkMessage{valid, msg})
			if err == nil || len(got) != 0 {
				t.Errorf("broadcastIPsFromMessages() = %v, %v, want error without partial results", got, err)
			}
		})
	}
}

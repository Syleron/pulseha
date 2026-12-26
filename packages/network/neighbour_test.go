package network

import (
	"net"
	"testing"
)

func TestNeighbourSolicitationNamesTheTargetAndTheSender(t *testing.T) {
	target := net.ParseIP("2001:db8::12:3456")
	if got := solicitedNodeGroup(target).String(); got != "ff02::1:ff12:3456" {
		t.Errorf("sent to %s", got)
	}
	pkt := neighbourSolicitation(net.ParseIP("fe80::9"), target, net.HardwareAddr{2, 0, 0, 0, 0, 9})
	if pkt[5] != 32 || pkt[7] != 255 || !net.IP(pkt[8:24]).Equal(net.ParseIP("fe80::9")) || icmpv6Checksum(pkt) != 0 {
		t.Errorf("packet = %x", pkt)
	}
	msg := pkt[40:]
	if len(msg) != 32 || msg[0] != 135 || !net.IP(msg[8:24]).Equal(target) || msg[24] != 1 || msg[25] != 1 || msg[31] != 9 {
		t.Errorf("message = %x", msg)
	}

	// RFC 4861 4.3: no link-layer option from the unspecified address. A receiver
	// drops the packet if it has one.
	pkt = neighbourSolicitation(nil, target, net.HardwareAddr{2, 0, 0, 0, 0, 9})
	if len(pkt) != 64 || pkt[5] != 24 || !net.IP(pkt[8:24]).Equal(net.IPv6unspecified) || icmpv6Checksum(pkt) != 0 {
		t.Errorf("packet with no source = %x", pkt)
	}
}

func TestOnlyAnAdvertisementForTheTargetIsAnAnswer(t *testing.T) {
	target := net.ParseIP("2001:db8::1")
	advert := func(change func([]byte) []byte) []byte {
		msg := make([]byte, 24)
		msg[0] = 136
		copy(msg[8:], target)
		msg = append(msg, 2, 1, 2, 0x42, 0xac, 0x11, 0, 2)
		if change != nil {
			msg = change(msg)
		}
		return msg
	}
	for _, tc := range []struct {
		name string
		msg  []byte
		mac  string
		ok   bool
	}{
		{"an answer", advert(nil), "02:42:ac:11:00:02", true},
		{"no link-layer option", advert(func(m []byte) []byte { return m[:24] }), "", true},
		{"another option first", advert(func(m []byte) []byte {
			return append(append(append([]byte{}, m[:24]...), 14, 1, 0, 0, 0, 0, 0, 0), m[24:]...)
		}), "02:42:ac:11:00:02", true},
		{"option of no length", advert(func(m []byte) []byte { m[25] = 0; return m }), "", true},
		{"option past the end", advert(func(m []byte) []byte { m[25] = 9; return m }), "", true},
		{"another address", advert(func(m []byte) []byte { m[23] = 7; return m }), "", false},
		{"an unknown code", advert(func(m []byte) []byte { m[1] = 1; return m }), "", false},
		{"a solicitation", advert(func(m []byte) []byte { m[0] = 135; return m }), "", false},
		{"cut short", advert(func(m []byte) []byte { return m[:23] }), "", false},
		{"empty", nil, "", false},
		{"through a router", advert(nil), "", false},
		{"not ICMPv6", advert(nil), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkt := append(make([]byte, 40), tc.msg...)
			pkt[6], pkt[7] = 58, 255
			switch tc.name {
			case "through a router":
				pkt[7] = 254
			case "not ICMPv6":
				pkt[6] = 17
			}
			if mac, ok := advertisedBy(pkt, target); mac != tc.mac || ok != tc.ok {
				t.Errorf("mac=%q ok=%v, want %q %v", mac, ok, tc.mac, tc.ok)
			}
		})
	}
}

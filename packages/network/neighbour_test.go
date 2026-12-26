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
}

// The question is never asked from the unspecified address: see neighbourSolicitation.
func TestTheQuestionAlwaysHasALinkLocalSource(t *testing.T) {
	mac := net.HardwareAddr{0x00, 0x50, 0x56, 0x8c, 0xe5, 0x3a}
	cidr := func(s string) net.Addr {
		ip, ipNet, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		return &net.IPNet{IP: ip, Mask: ipNet.Mask}
	}
	for _, tc := range []struct {
		name  string
		addrs []net.Addr
		want  string
	}{
		{"its own", []net.Addr{cidr("2001:db8::1/64"), cidr("fe80::9/64")}, "fe80::9"},
		{"no address", nil, "fe80::250:56ff:fe8c:e53a"},
		{"no link-local address", []net.Addr{cidr("169.254.1.1/16"), cidr("2001:db8::1/64")}, "fe80::250:56ff:fe8c:e53a"},
	} {
		if got := linkLocalOf(tc.addrs, mac).String(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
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

package network

import (
	"encoding/binary"
	"net"
	"net/netip"
)

const (
	// RFC 4861 7.1: neighbour discovery with any other hop limit came through a
	// router, so it says nothing about this segment.
	ndHopLimit = 255

	ipv6HeaderLen = 40
	protoICMPv6   = 58

	ndSolicitation  = 135
	ndAdvertisement = 136
	ndTargetEnd     = 24 // type, code, checksum, flags, target address

	optSourceLinkLayerAddr = 1
	optTargetLinkLayerAddr = 2
)

// solicitedNodeGroup is ff02::1:ffXX:XXXX, which every holder of target joins
// (RFC 4291 2.7.1).
func solicitedNodeGroup(target net.IP) net.IP {
	group := net.ParseIP("ff02::1:ff00:0")
	copy(group[13:], target.To16()[13:])
	return group
}

// linkLocalOf returns the interface's IPv6 link-local address. If it has none it
// returns the one its MAC would give it (RFC 4291 appendix A), which is as good to
// ask from: nobody else has it, and the answer is sent to the MAC.
func linkLocalOf(addrs []net.Addr, mac net.HardwareAddr) net.IP {
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.To4() == nil && ipNet.IP.IsLinkLocalUnicast() {
			return ipNet.IP
		}
	}
	ip := net.ParseIP("fe80::ff:fe00:0")
	copy(ip[8:], mac[:3])
	copy(ip[13:], mac[3:])
	ip[8] ^= 2
	return ip
}

// neighbourSolicitation builds the IPv6 packet that asks who holds target (RFC
// 4861 4.3), and carries mac so that the answer needs no question back.
//
// source must be a real address. From the unspecified one this packet is duplicate
// address detection: a host still bringing target up takes it to mean that somebody
// else has it, and its kernel then never uses the address.
func neighbourSolicitation(source, target net.IP, mac net.HardwareAddr) []byte {
	pkt := make([]byte, ipv6HeaderLen+ndTargetEnd+8)
	pkt[0] = 6 << 4
	pkt[6], pkt[7] = protoICMPv6, ndHopLimit
	copy(pkt[8:], source.To16())
	copy(pkt[24:], solicitedNodeGroup(target))
	pkt[ipv6HeaderLen] = ndSolicitation
	copy(pkt[ipv6HeaderLen+8:], target.To16())
	option := pkt[ipv6HeaderLen+ndTargetEnd:]
	option[0], option[1] = optSourceLinkLayerAddr, 1 // length, in units of 8 bytes
	copy(option[2:], mac)
	binary.BigEndian.PutUint16(pkt[4:], uint16(len(pkt)-ipv6HeaderLen))
	binary.BigEndian.PutUint16(pkt[ipv6HeaderLen+2:], icmpv6Checksum(pkt))
	return pkt
}

// icmpv6Checksum is the checksum of pkt's ICMPv6 message and pseudo-header (RFC
// 8200 8.1). It is zero over a packet whose checksum field is already right.
func icmpv6Checksum(pkt []byte) uint16 {
	sum := uint32(len(pkt)-ipv6HeaderLen) + protoICMPv6
	for i := 8; i < len(pkt); i += 2 { // both addresses, then the message
		sum += uint32(pkt[i]) << 8
		if i+1 < len(pkt) {
			sum += uint32(pkt[i+1])
		}
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}

// advertisedBy reports whether the IPv6 packet pkt is a neighbour advertisement
// for target, and the link-layer address it gives, if any.
func advertisedBy(pkt []byte, target net.IP) (mac string, ok bool) {
	if len(pkt) < ipv6HeaderLen+ndTargetEnd || pkt[6] != protoICMPv6 || pkt[7] != ndHopLimit {
		return "", false
	}
	msg := pkt[ipv6HeaderLen:]
	if msg[0] != ndAdvertisement || msg[1] != 0 {
		return "", false
	}
	if netip.AddrFrom16([16]byte(msg[8:ndTargetEnd])) != netip.AddrFrom16([16]byte(target.To16())) {
		return "", false
	}
	for opts := msg[ndTargetEnd:]; len(opts) >= 8; {
		size := int(opts[1]) * 8
		if size == 0 || size > len(opts) {
			break
		}
		if opts[0] == optTargetLinkLayerAddr && size == 8 {
			return net.HardwareAddr(opts[2:8]).String(), true
		}
		opts = opts[size:]
	}
	return "", true
}

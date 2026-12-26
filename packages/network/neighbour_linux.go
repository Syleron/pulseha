package network

import (
	"errors"
	"fmt"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// solicitInterval fits two solicitations inside duplicateProbeWait, as for ARP:
// the second is for a packet that is lost.
const solicitInterval = 500 * time.Millisecond

// solicitNeighbour is ProbeAddress for IPv6: it asks for target's link-layer
// address, and any host that holds target answers.
//
// It uses a packet socket because an interface that carries only floating IPs may
// have no IPv6 address to ask from, link-local included, or IPv6 turned off. See
// linkLocalOf for what it asks from then.
//
// A host that is still bringing target up does not answer, so target is reported
// free. That host is not disturbed by the question (see neighbourSolicitation).
func solicitNeighbour(iface string, target net.IP) (holder string, held bool, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("neighbour solicitation on %s: %w", iface, err)
		}
	}()
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return "", false, err
	}
	if ifi.Flags&net.FlagUp == 0 {
		return "", false, errors.New("the interface is down")
	}
	if len(ifi.HardwareAddr) != 6 {
		return "", false, errors.New("the interface has no Ethernet address")
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return "", false, err
	}

	// Protocol 0 receives nothing until bind, by when the filter is in place.
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return "", false, err
	}
	defer unix.Close(fd)
	if err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, advertisementsOnly()); err != nil {
		return "", false, err
	}
	const etherTypeIPv6 = unix.ETH_P_IPV6>>8 | unix.ETH_P_IPV6&0xff<<8 // network order
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: etherTypeIPv6, Ifindex: ifi.Index}); err != nil {
		return "", false, err
	}

	to := &unix.SockaddrLinklayer{Protocol: etherTypeIPv6, Ifindex: ifi.Index, Halen: 6}
	group := solicitedNodeGroup(target)
	copy(to.Addr[:], []byte{0x33, 0x33, group[12], group[13], group[14], group[15]})
	request := neighbourSolicitation(linkLocalOf(addrs, ifi.HardwareAddr), target, ifi.HardwareAddr)

	buf := make([]byte, 1500)
	start := time.Now()
	for until := solicitInterval; until <= duplicateProbeWait*time.Second; until += solicitInterval {
		if err := unix.Sendto(fd, request, 0, to); err != nil {
			return "", false, err
		}
		for {
			left := until - time.Since(start)
			if left < time.Millisecond {
				break
			}
			timeout := unix.NsecToTimeval(left.Nanoseconds())
			if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &timeout); err != nil {
				return "", false, err
			}
			n, from, err := unix.Recvfrom(fd, buf, 0)
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil {
				return "", false, err
			}
			link, ok := from.(*unix.SockaddrLinklayer)
			if !ok || link.Pkttype == unix.PACKET_OUTGOING {
				continue
			}
			if mac, ok := advertisedBy(buf[:n], target); ok {
				if mac == "" && link.Halen == 6 {
					mac = net.HardwareAddr(link.Addr[:6]).String()
				}
				return mac, true, nil
			}
		}
	}
	return "", false, nil
}

// advertisementsOnly keeps a busy interface's other IPv6 traffic from filling the
// socket's buffer and pushing out the answer.
func advertisementsOnly() *unix.SockFprog {
	filter := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_B | unix.BPF_ABS, K: 6},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: protoICMPv6, Jf: 3},
		{Code: unix.BPF_LD | unix.BPF_B | unix.BPF_ABS, K: ipv6HeaderLen},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: ndAdvertisement, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: 0xffff},
		{Code: unix.BPF_RET | unix.BPF_K, K: 0},
	}
	return &unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
}

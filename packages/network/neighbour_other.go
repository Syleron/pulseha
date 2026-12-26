//go:build !linux

package network

import (
	"errors"
	"net"
)

func solicitNeighbour(string, net.IP) (holder string, held bool, err error) {
	return "", false, errors.New("asking who holds an IPv6 address is only supported on Linux")
}

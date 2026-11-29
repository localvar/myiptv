//go:build linux

package main

import (
	"net"
	"syscall"
)

// ipMulticastAll is the Linux IP_MULTICAST_ALL socket option. The value is
// the same on all Linux architectures (0x31), but it is not exported by the
// syscall package for every GOARCH, so define it here.
const ipMulticastAll = 0x31

// setMulticastAll sets the IP_MULTICAST_ALL option of a multicast socket.
//
// net.ListenMulticastUDP does not bind the socket to the group address. It
// binds it to the wildcard address (0.0.0.0) with SO_REUSEADDR and then joins
// the group, so that several sockets may listen on the same port. On Linux a
// wildcard-bound socket defaults to IP_MULTICAST_ALL=1, which means it receives
// the packets of *every* multicast group the host has joined on that
// interface, not only the group joined by this socket.
//
// When multiple groups share the same port, every relay would then receive
// and forward the mixed streams to its client. Disabling the option restores
// per-socket filtering, so each relay only sees the group it actually joined.
func setMulticastAll(conn *net.UDPConn, enabled bool) error {
	value := 0
	if enabled {
		value = 1
	}

	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}

	var sockErr error
	err = raw.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(
			int(fd),
			syscall.IPPROTO_IP,
			ipMulticastAll,
			value,
		)
	})
	if err != nil {
		return err
	}
	return sockErr
}

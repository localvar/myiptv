//go:build !linux

package main

import "net"

// setMulticastAll is a no-op on non-Linux platforms. IP_MULTICAST_ALL is a
// Linux specific option; other systems only deliver the groups joined by the
// socket itself.
func setMulticastAll(_ *net.UDPConn, _ bool) error {
	return nil
}

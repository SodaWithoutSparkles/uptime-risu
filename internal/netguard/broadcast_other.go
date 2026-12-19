//go:build !linux

package netguard

import "net"

// platformBroadcastAddrs returns no addresses: only Linux lets an interface
// register a broadcast address that differs from its prefix, so elsewhere the
// computed prefix broadcasts are the whole set.
func platformBroadcastAddrs() ([]net.IP, error) { return nil, nil }

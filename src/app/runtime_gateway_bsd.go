//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package app

import (
	"net"
	"syscall"

	"golang.org/x/net/route"
)

func defaultGatewayIPv4() string {
	data, err := route.FetchRIB(syscall.AF_INET, route.RIBTypeRoute, 0)
	if err != nil {
		return ""
	}
	messages, err := route.ParseRIB(route.RIBTypeRoute, data)
	if err != nil {
		return ""
	}
	for _, message := range messages {
		entry, ok := message.(*route.RouteMessage)
		if !ok || entry.Flags&syscall.RTF_UP == 0 || entry.Flags&syscall.RTF_GATEWAY == 0 || len(entry.Addrs) <= syscall.RTAX_GATEWAY {
			continue
		}
		if len(entry.Addrs) > syscall.RTAX_DST {
			if destination, ok := entry.Addrs[syscall.RTAX_DST].(*route.Inet4Addr); ok && destination.IP != [4]byte{} {
				continue
			}
		}
		gateway, ok := entry.Addrs[syscall.RTAX_GATEWAY].(*route.Inet4Addr)
		if ok && gateway.IP != [4]byte{} {
			return net.IPv4(gateway.IP[0], gateway.IP[1], gateway.IP[2], gateway.IP[3]).String()
		}
	}
	return ""
}

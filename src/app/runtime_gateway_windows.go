//go:build windows

package app

import (
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

type mibIPForwardRow struct {
	destination, mask, policy, nextHop, interfaceIndex uint32
	routeType, protocol, age, nextHopAS                uint32
	metrics                                            [5]uint32
}

func defaultGatewayIPv4() string {
	var row mibIPForwardRow
	proc := windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetBestRoute")
	result, _, _ := proc.Call(0, 0, uintptr(unsafe.Pointer(&row)))
	if result != 0 || row.nextHop == 0 {
		return ""
	}
	return net.IPv4(byte(row.nextHop), byte(row.nextHop>>8), byte(row.nextHop>>16), byte(row.nextHop>>24)).String()
}

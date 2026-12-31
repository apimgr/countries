//go:build linux

package app

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func defaultGatewayIPv4() string {
	data, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	return parseLinuxDefaultGateway(string(data))
}

func parseLinuxDefaultGateway(routes string) string {
	for index, line := range strings.Split(routes, "\n") {
		if index == 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || flags&1 == 0 || flags&2 == 0 {
			continue
		}
		gateway, err := strconv.ParseUint(fields[2], 16, 32)
		if err == nil && gateway != 0 {
			return fmt.Sprintf("%d.%d.%d.%d", gateway&255, (gateway>>8)&255, (gateway>>16)&255, (gateway>>24)&255)
		}
	}
	return ""
}

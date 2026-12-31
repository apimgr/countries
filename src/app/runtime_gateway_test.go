package app

import "testing"

func TestParseLinuxDefaultGateway(t *testing.T) {
	routes := "Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n" +
		"eth0 00000000 0101A8C0 0003 0 0 100 00000000 0 0 0\n" +
		"eth0 0002A8C0 00000000 0001 0 0 100 00FFFFFF 0 0 0\n"
	if got := parseLinuxDefaultGateway(routes); got != "192.168.1.1" {
		t.Fatalf("parseLinuxDefaultGateway() = %q, want 192.168.1.1", got)
	}
}

func TestParseLinuxDefaultGatewaySkipsInvalidAndDownRoutes(t *testing.T) {
	for _, routes := range []string{
		"Iface Destination Gateway Flags\neth0 00000000 0101A8C0 0001\n",
		"Iface Destination Gateway Flags\neth0 00000000 0101A8C0 0002\n",
		"Iface Destination Gateway Flags\neth0 00000000 00000000 0003\n",
		"Iface Destination Gateway Flags\neth0 00000000 invalid 0003\n",
		"Iface Destination Gateway Flags\neth0 0101A8C0 00000000 0003\n",
	} {
		if got := parseLinuxDefaultGateway(routes); got != "" {
			t.Errorf("parseLinuxDefaultGateway(%q) = %q, want empty", routes, got)
		}
	}
}

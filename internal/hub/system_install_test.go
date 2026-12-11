package hub

import (
	"strings"
	"testing"
)

func TestRenderWorkerUnitRestrictsAddressFamiliesWithoutBreakingNetwork(t *testing.T) {
	unit := renderWorkerUnit("gemini-harness-hub")
	if !strings.Contains(unit, "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK") {
		t.Fatalf("worker unit missing RestrictAddressFamilies:\n%s", unit)
	}
	if strings.Contains(unit, "PrivateNetwork=yes") {
		t.Fatalf("worker unit must not set PrivateNetwork=yes (breaks outbound worker network):\n%s", unit)
	}
}

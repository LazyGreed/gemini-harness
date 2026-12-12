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

func TestRenderWorkerUnitHardensSocketIsolationAndLoopbackCDP(t *testing.T) {
	unit := renderWorkerUnit("gemini-harness-hub")
	if strings.Contains(unit, "SupplementaryGroups=") {
		t.Fatalf("worker unit must not assign shared SupplementaryGroups:\n%s", unit)
	}
	for _, want := range []string{
		"User=%i",
		"Group=%i",
		"UMask=0077",
		"RuntimeDirectory=gemini-harness/%i",
		"RuntimeDirectoryMode=0700",
		"--no-desktop",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("worker unit missing %q:\n%s", want, unit)
		}
	}
}

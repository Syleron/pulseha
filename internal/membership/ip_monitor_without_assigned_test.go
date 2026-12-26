package membership

import (
	"slices"
	"testing"
)

// An address assigned while a pass is under way is not in the expectations that pass
// started with.
func TestAnAddressAssignedDuringThePassIsNotReleased(t *testing.T) {
	surplus := map[string][]string{"eth0": {"10.0.0.1/24", "10.0.0.2/24"}, "eth1": {"10.0.0.3/24"}}
	got := withoutAssigned(surplus, []string{"10.0.0.2/24", "10.0.0.3/24"})
	if len(got) != 1 || !slices.Equal(got["eth0"], []string{"10.0.0.1/24"}) {
		t.Errorf("released %v", got)
	}
}

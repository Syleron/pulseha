package membership

import (
	"slices"
	"testing"
)

// Found on the lab nodes: "c" failed and the coordinator gave its address to b, whose own
// record of c still listed it. Removing c then had b place it again, on a.
func TestRemovingAMemberDoesNotPlaceWhatAnotherAlreadyServes(t *testing.T) {
	const one, two, three = "10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24"
	for _, by := range []string{"c", "host-c"} {
		t.Run("by "+by, func(t *testing.T) {
			cfg := newAATestConfig(map[string][]string{"group": {one, two, three}})
			a := newAATestMember("a", "host-a", StatusActive, nil)
			b := newAATestMember("b", "host-b", StatusActive, []string{one, two})
			ml := newAATestMemberList(cfg, a, b, newAATestMember("c", "host-c", StatusUnknown, []string{two, three}))

			if err := ml.RemoveMember(by); err != nil {
				t.Fatal(err)
			}

			if got := a.GetActiveIPs(); !slices.Equal(got, []string{three}) {
				t.Errorf("a was given %v, want only %s", got, three)
			}
			if got := b.GetActiveIPs(); !slices.Equal(got, []string{one, two}) {
				t.Errorf("b holds %v", got)
			}
			if ml.Members["c"] != nil {
				t.Error("c is still a member")
			}
		})
	}
}

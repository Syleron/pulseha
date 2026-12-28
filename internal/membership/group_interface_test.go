package membership

import (
	"testing"

	"github.com/syleron/pulseha/packages/config"
)

// The config keeps an address as the operator wrote it, and a node reports it in its
// canonical form. An address that is not recognised cannot be released.
func TestAnAddressFindsItsInterfaceHoweverItIsWritten(t *testing.T) {
	const written, canonical = "2001:DB8::1/64", "2001:db8::1/64"
	m := &Member{ID: "a"}
	m.config.Store(&config.Config{
		Groups: map[string][]string{"web": {written, "10.0.0.1/24"}},
		Nodes:  map[string]*config.Node{"a": {IPGroups: map[string][]string{"eth7": {"web"}}}},
	})
	for _, ip := range []string{written, canonical, "10.0.0.1/24"} {
		if got, err := m.groupIPsByInterface([]string{ip}); err != nil || len(got["eth7"]) != 1 {
			t.Errorf("%s: %v, %v; want it on eth7", ip, got, err)
		}
	}
	for _, ip := range []string{"2001:db8::2/64", "10.0.0.1/16"} {
		if got, err := m.groupIPsByInterface([]string{ip}); err == nil {
			t.Errorf("%s is not in the config, but found on %v", ip, got)
		}
	}
}

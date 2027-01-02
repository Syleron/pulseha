package membership

import (
	"fmt"
	"sync"
	"testing"
)

// The redistribution path read len(node.ActiveIPs), node.Capacity and
// member.Status without the member lock, while claimActiveIPs and the health check
// loop write all three under it. Run the two against each other so -race has
// something to catch; without the fix this reports a data race on every run.
func TestRedistributeIPsSnapshotsMemberStateUnderLock(t *testing.T) {
	cfg := newAATestConfig(map[string][]string{
		"group1": {"10.0.0.1/24", "10.0.0.2/24", "10.0.0.3/24", "10.0.0.4/24"},
	})
	a := newAATestMember("node-a", "host-a", StatusActive, nil)
	b := newAATestMember("node-b", "host-b", StatusPassive, nil)
	ml := newAATestMemberList(cfg, a, b)

	stop := make(chan struct{})
	var writers sync.WaitGroup

	// Mutate exactly the fields the read path touches, exactly the way the rest
	// of the package does: under the member's own lock, never the list lock.
	for i, member := range []*Member{a, b} {
		writers.Add(1)
		go func(seed int, m *Member) {
			defer writers.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				m.mu.Lock()
				// Capped: the reader's cost is linear in this list, so letting it
				// grow unbounded made the test quadratic without exercising
				// anything new — the contended field accesses are what matter.
				if len(m.ActiveIPs) >= 32 {
					m.ActiveIPs = m.ActiveIPs[:0]
				}
				m.ActiveIPs = append(m.ActiveIPs, fmt.Sprintf("10.9.%d.%d/24", seed, n%256))
				if m.Status == StatusActive {
					m.Status = StatusPassive
				} else {
					m.Status = StatusActive
				}
				m.Capacity = n % 5
				m.mu.Unlock()
			}
		}(i, member)
	}

	for n := 0; n < 300; n++ {
		// Errors are irrelevant here — these members have no node config, so
		// the bring-up fails past the point being exercised.
		_ = ml.Place(ml.PlanPlacement([]string{"10.0.0.1/24", "10.0.0.2/24"}), func() {})
	}

	close(stop)
	writers.Wait()
}

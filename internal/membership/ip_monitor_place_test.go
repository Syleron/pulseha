package membership

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// placeOn is placeMissingFloatingIPs for a single interface.
func placeOn(iface string, missing []string, bringUp func(iface, ip string) error,
	announce func(iface string, ips []string) ([]string, error),
) ([]placeAttempt, []string, error) {
	var work []interfaceIPs
	if len(missing) > 0 {
		work = []interfaceIPs{{iface, missing}}
	}
	attempts, announced, _ := placeMissingFloatingIPs(work, func() bool { return true }, bringUp, announce)
	if len(announced) == 0 {
		return attempts, nil, nil
	}
	return attempts, announced[0].Skipped, announced[0].Err
}

// On a takeover the second interface's addresses came up only once the first one's had been
// announced, about four seconds later.
func TestEveryInterfaceHasItsAddressesBeforeAnyIsAnnounced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var did []string
		note := func(what string) {
			mu.Lock()
			defer mu.Unlock()
			did = append(did, what)
		}
		start := time.Now()
		_, announced, finished := placeMissingFloatingIPs(
			[]interfaceIPs{{"gone", []string{"10.0.0.1/24"}}, {"eth1", []string{"10.0.1.1/24"}}, {"eth2", []string{"10.0.2.1/24"}}},
			func() bool { return true },
			func(iface, ip string) error {
				note("up " + iface)
				if iface == "gone" {
					return errors.New("no such interface")
				}
				return nil
			},
			func(iface string, _ []string) ([]string, error) {
				note("announce " + iface)
				time.Sleep(4 * time.Second)
				return []string{iface}, nil
			})
		if !finished || len(did) != 6 || !slices.Equal(did[:3], []string{"up gone", "up eth1", "up eth2"}) {
			t.Errorf("finished %v, did %v; want every address up first", finished, did)
		}
		if took := time.Since(start); took != 4*time.Second {
			t.Errorf("took %s, want the announcements to run at once", took)
		}
		for i, iface := range []string{"gone", "eth1", "eth2"} {
			if announced[i].Iface != iface || !slices.Equal(announced[i].Skipped, []string{iface}) {
				t.Errorf("result %d is %+v, want the one of %s", i, announced[i], iface)
			}
		}
	})
}

// GitHub #281: a node that is no longer Active starts nothing more, so that its release can run.
func TestPlacingStopsOnceTheNodeIsNoLongerActive(t *testing.T) {
	var up []string
	attempts, announced, finished := placeMissingFloatingIPs(
		[]interfaceIPs{{"eth0", []string{"10.0.0.1/24"}}, {"eth1", []string{"10.0.1.1/24"}}},
		func() bool { return len(up) == 0 },
		func(iface, _ string) error { up = append(up, iface); return nil },
		func(iface string, _ []string) ([]string, error) {
			t.Errorf("announced on %s", iface)
			return nil, nil
		})
	if finished || len(announced) > 0 || len(attempts) != 1 || !slices.Equal(up, []string{"eth0"}) {
		t.Errorf("finished %v, brought up %v, want it to stop after eth0", finished, up)
	}
}

func TestOnEachInterfaceRunsThemAtOnceAndReportsEveryFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var mu sync.Mutex
		var done []string
		err := OnEachInterface(map[string][]string{"gone": {"a"}, "eth1": {"b"}, "bad": {"c"}},
			func(iface string, _ []string) error {
				if iface == "gone" {
					return errors.New("no such interface")
				}
				time.Sleep(4 * time.Second)
				mu.Lock()
				defer mu.Unlock()
				done = append(done, iface)
				if iface == "bad" {
					return errors.New("refused")
				}
				return nil
			})
		if took := time.Since(start); took != 4*time.Second || len(done) != 2 {
			t.Errorf("finished %v in %s, want both that could, at once", done, took)
		}
		if err == nil || !strings.Contains(err.Error(), "interface gone: no such") || !strings.Contains(err.Error(), "interface bad: refused") {
			t.Errorf("reported %v, want both failures", err)
		}
	})
}

// Regression for docs/TEST-PLAN.md defect #33, the residual half. The
// over-announcing half was fixed in 541111c by re-reading each address against
// the kernel inside the batch; this is the opposite failure, and the one that
// costs traffic rather than log lines.
//
// Run 30's evidence: 12 BringUpIP RPCs requested 559 bring-ups for a
// 288-address group, and node-1's *final* 72 were placed by the ENFORCE pass,
// which announced nothing at all. An address can therefore end up live under a
// holder that never announced it, and nothing re-announces on its own, so
// neighbours keep the previous owner's MAC until their ARP entries age out.
// That is #11/#15's risk realised: a silent partial outage that survives
// convergence.
func TestPlacingMissingAddressesAnnouncesThem(t *testing.T) {
	missing := []string{"10.0.0.1/23", "10.0.0.2/23", "10.0.0.3/23"}

	var broughtUp []string
	bringUp := func(iface, ip string) error {
		broughtUp = append(broughtUp, ip)
		return nil
	}

	var announcedOn string
	var announced [][]string
	announce := func(iface string, ips []string) ([]string, error) {
		announcedOn = iface
		announced = append(announced, ips)
		return nil, nil
	}

	attempts, skipped, err := placeOn("enX0", missing, bringUp, announce)

	if len(broughtUp) != 3 {
		t.Errorf("brought up %v, want all three missing addresses", broughtUp)
	}
	// One batch, not one announcement per address: per-IP GARP inside a
	// placement loop took four seconds an address and is what defects #4/#8
	// were.
	if len(announced) != 1 {
		t.Fatalf("announced in %d batches, want exactly 1", len(announced))
	}
	if announcedOn != "enX0" {
		t.Errorf("announced on %q, want enX0", announcedOn)
	}
	if len(announced[0]) != 3 {
		t.Errorf("announced %v, want all three addresses placed", announced[0])
	}
	if len(attempts) != 3 {
		t.Errorf("got %d attempts, want one per address", len(attempts))
	}
	for _, attempt := range attempts {
		if attempt.Err != nil {
			t.Errorf("%s: Err = %v, want nil", attempt.IP, attempt.Err)
		}
		if attempt.Iface != "enX0" {
			t.Errorf("%s: Iface = %q, want enX0", attempt.IP, attempt.Iface)
		}
	}
	if len(skipped) != 0 {
		t.Errorf("skipped = %v, want none", skipped)
	}
	if err != nil {
		t.Errorf("unexpected announce error %v", err)
	}
}

// The announce set is what this pass *attempted*, not what it believed it
// achieved. A bring-up that reports failure for an address the kernel does in
// fact hold is documented behaviour, not a hypothetical: #45 is that race, and
// BringUpIP already carries two rechecks for it. Deciding the announce set from
// the success list is what leaves such an address live and unannounced.
//
// Handing the attempted set to the announcement is safe because the batch
// re-reads each address against the kernel immediately before its own arping
// (541111c) — it announces the ones the interface holds and reports the rest as
// skipped. So the kernel decides, at announce time, which is the whole point:
// a list built during the placement loop is stale by the time the batch reaches
// its last wave.
func TestAnAddressThatCameUpDespiteAFailedBringUpIsStillAnnounced(t *testing.T) {
	missing := []string{"10.0.0.1/23", "10.0.0.2/23"}

	wantErr := errors.New("file exists")
	bringUp := func(iface, ip string) error {
		if ip == "10.0.0.2/23" {
			return wantErr
		}
		return nil
	}

	var announced []string
	announce := func(iface string, ips []string) ([]string, error) {
		announced = ips
		return nil, nil
	}

	attempts, _, _ := placeOn("enX0", missing, bringUp, announce)

	// The address whose bring-up failed must still be offered to the
	// announcement, which is the only thing that reads kernel state late enough
	// to know whether it came up.
	found := false
	for _, ip := range announced {
		if ip == "10.0.0.2/23" {
			found = true
		}
	}
	if !found {
		t.Errorf("announced %v, want 10.0.0.2/23 offered too — its bring-up "+
			"reported failure but the kernel may hold it (#45)", announced)
	}
	// The failure is still reported: announcing it is not the same as claiming
	// the placement worked.
	if len(attempts) != 2 {
		t.Fatalf("got %d attempts, want 2", len(attempts))
	}
	if !errors.Is(attempts[1].Err, wantErr) {
		t.Errorf("10.0.0.2/23: Err = %v, want %v", attempts[1].Err, wantErr)
	}
}

// The addresses the announcement skipped are handed back so the caller can log
// them on the daemon's logger. Nothing calls SetLevel on packages/network's
// package-level logger, so a line reported there cannot reach the journal at any
// logging_level and the skip would be unverifiable live (#61's lesson). That
// line is #33's positive control: zero GARP failures alone cannot distinguish a
// working fix from a race that never occurred.
func TestPlacingReportsWhatTheAnnouncementSkipped(t *testing.T) {
	announce := func(iface string, ips []string) ([]string, error) {
		return []string{"10.0.0.2/23"}, nil
	}

	_, skipped, err := placeOn("enX0",
		[]string{"10.0.0.1/23", "10.0.0.2/23"},
		func(iface, ip string) error { return nil }, announce)

	if len(skipped) != 1 || skipped[0] != "10.0.0.2/23" {
		t.Errorf("skipped = %v, want [10.0.0.2/23]", skipped)
	}
	if err != nil {
		t.Errorf("unexpected error %v", err)
	}
}

// A failed announcement must not be reported as a failed placement: the
// addresses are up and serving either way, and a switch relearns them on the
// next ARP exchange regardless. The errors have to stay distinguishable because
// the enforce pass logs a placement failure at error level.
func TestAFailedAnnouncementIsNotAFailedPlacement(t *testing.T) {
	wantErr := errors.New("network interface does not exist")
	announce := func(iface string, ips []string) ([]string, error) {
		return nil, wantErr
	}

	attempts, _, err := placeOn("enX0", []string{"10.0.0.1/23"},
		func(iface, ip string) error { return nil }, announce)

	if !errors.Is(err, wantErr) {
		t.Errorf("announce error = %v, want %v", err, wantErr)
	}
	if len(attempts) != 1 || attempts[0].Err != nil {
		t.Errorf("attempts = %+v, want one successful placement", attempts)
	}
}

// The enforce pass reaches this with an empty set on almost every tick — the
// steady state is that nothing is missing. Announcing then would be a netlink
// read and a log line per interface per 30s for no reason, and an empty batch
// must not touch the interface at all.
func TestNothingIsAnnouncedWhenThereIsNothingToPlace(t *testing.T) {
	bringUp := func(iface, ip string) error {
		t.Error("brought up an address for an empty missing set")
		return nil
	}
	announce := func(iface string, ips []string) ([]string, error) {
		t.Error("announced for an empty missing set")
		return nil, nil
	}

	attempts, skipped, err := placeOn("enX0", nil, bringUp, announce)

	if len(attempts) != 0 || len(skipped) != 0 || err != nil {
		t.Errorf("attempts=%v skipped=%v err=%v, want all empty", attempts, skipped, err)
	}
}

// `file exists` is the specific failure worth pinning, because it means the
// address is up — another writer placed it between this pass listing it as
// missing and reaching it, which on a converging cluster is the common case, not
// the rare one (#45). A pass that announced only its own successes would stay
// silent for precisely the addresses that just changed hands, which is the
// situation an announcement exists for.
func TestAnAddressAnotherWriterPlacedFirstIsStillAnnounced(t *testing.T) {
	alreadyBack := errors.New("file exists")

	var announced []string
	announce := func(iface string, ips []string) ([]string, error) {
		announced = ips
		return nil, nil
	}

	placeOn("enX0", []string{"10.0.0.1/23"},
		func(iface, ip string) error { return alreadyBack }, announce)

	if len(announced) != 1 || announced[0] != "10.0.0.1/23" {
		t.Errorf("announced %v, want the address announced — `file exists` means "+
			"it is up, and it just changed hands", announced)
	}
}

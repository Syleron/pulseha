// PulseHA - HA Cluster Daemon
// Copyright (C) 2017-2021  Andrew Zak <andrew@linux.com>
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published
// by the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.
package cpu

import (
	"strings"
	"testing"
)

func TestUsedBetween(t *testing.T) {
	tests := []struct {
		name          string
		before, after Stats
		want          float64
	}{
		{"idle", Stats{Total: 100, Idle: 50}, Stats{Total: 200, Idle: 150}, 0},
		{"busy", Stats{Total: 100, Idle: 50}, Stats{Total: 200, Idle: 50}, 100},
		{"a quarter", Stats{Total: 100, Idle: 50}, Stats{Total: 200, Idle: 125}, 25},
		{"waiting for a disk is idle", Stats{Total: 100}, Stats{Total: 200, Idle: 40, Iowait: 40}, 20},
		{"iowait went down", Stats{Total: 100, Iowait: 30}, Stats{Total: 200, Iowait: 10}, 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := usedBetween(&tt.before, &tt.after)
			if err != nil || got != tt.want {
				t.Errorf("got %v, %v; want %v", got, err, tt.want)
			}
		})
	}
	if got, err := usedBetween(&Stats{Total: 100}, &Stats{Total: 100}); err == nil {
		t.Errorf("got %v from two equal reads, want an error", got)
	}
}

// This runs in the daemon, where a panic would take the node down.
func TestCollectSurvivesAnUnexpectedStat(t *testing.T) {
	got, err := collectCPUStats(strings.NewReader("cpu 1 2 3 4 5 6 7 8 0 0 99\ncpu0 1\ncpu1 1\nintr 5\n"))
	if err != nil {
		t.Fatalf("a kernel with one more column: %v", err)
	}
	if got.Total != 36 || got.CPUCount != 2 {
		t.Errorf("total %d of %d CPUs, want 36 of 2", got.Total, got.CPUCount)
	}
	got, err = collectCPUStats(strings.NewReader("cpu 1 2 3 4\ncpu0 1\nintr " + strings.Repeat("0 ", 1<<16) + "\n"))
	if err != nil || got.CPUCount != 1 {
		t.Errorf("with a very long intr line: %v, %v", got, err)
	}
	if got, err = collectCPUStats(strings.NewReader("cpu 1 2 3 4\ncpu\n")); err != nil || got.CPUCount != 0 {
		t.Errorf("with a CPU line without a number: %v, %v", got, err)
	}
	for _, stat := range []string{"", "\n", "cpu\n"} {
		if _, err := collectCPUStats(strings.NewReader(stat)); err == nil {
			t.Errorf("no error for %q", stat)
		}
	}
}

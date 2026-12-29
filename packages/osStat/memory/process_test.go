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
package memory

import (
	"strings"
	"testing"
)

func TestResidentMemory(t *testing.T) {
	got, err := residentMemory(strings.NewReader("Name:\tpulseha\nVmHWM:\t  9000 kB\nVmRSS:\t  1024 kB\nThreads:\t9\n"))
	if err != nil || got != 1<<20 {
		t.Errorf("got %d, %v; want 1 MiB", got, err)
	}
	for _, bad := range []string{"", "Name:\tpulseha\n", "VmRSS:\tlots kB\n"} {
		if _, err := residentMemory(strings.NewReader(bad)); err == nil {
			t.Errorf("no error for %q", bad)
		}
	}
}

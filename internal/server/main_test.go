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

package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/syleron/pulseha/packages/config"
)

// TestMain keeps the tests away from the config of whoever runs them. A test that does not
// name a file, or a goroutine that saves after its test has ended, writes to this one.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pulseha-server-test")
	if err != nil {
		panic(err)
	}
	config.CONFIG_LOCATION = filepath.Join(dir, "config.json")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

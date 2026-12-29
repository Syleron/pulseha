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

package load

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Average is the system load over the last one, five and fifteen minutes.
type Average struct {
	One, Five, Fifteen float64
}

func Get() (*Average, error) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil, err
	}
	return parse(string(data))
}

func parse(loadavg string) (*Average, error) {
	fields := strings.Fields(loadavg)
	if len(fields) < 3 {
		return nil, fmt.Errorf("unexpected /proc/loadavg: %q", loadavg)
	}
	var avg Average
	for i, value := range []*float64{&avg.One, &avg.Five, &avg.Fifteen} {
		var err error
		if *value, err = strconv.ParseFloat(fields[i], 64); err != nil {
			return nil, fmt.Errorf("unexpected /proc/loadavg: %w", err)
		}
	}
	return &avg, nil
}

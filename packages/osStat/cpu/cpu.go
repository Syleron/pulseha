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
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type Stats struct {
	User                uint64
	Nice                uint64
	System              uint64
	Idle                uint64
	Iowait              uint64
	Irq                 uint64
	Softirq             uint64
	Steal               uint64
	Guest               uint64
	GuestNice           uint64
	Total               uint64
	CPUCount, StatCount int
}

type cpuStat struct {
	name string
	ptr  *uint64
}

func Get() (*Stats, error) {
	file, err := os.Open("/proc/stat")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return collectCPUStats(file)
}

// Usage watches the CPUs for d and returns how much of their time was used, in
// percent of all of them together, and how many there are.
func Usage(ctx context.Context, d time.Duration) (percent float64, count int, err error) {
	before, err := Get()
	if err != nil {
		return 0, 0, err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	case <-timer.C:
	}
	after, err := Get()
	if err != nil {
		return 0, 0, err
	}
	percent, err = usedBetween(before, after)
	return percent, after.CPUCount, err
}

// usedBetween counts waiting for a disk as idle. The counters are
// compared as floats because the kernel's iowait can go down.
func usedBetween(before, after *Stats) (float64, error) {
	total := float64(after.Total) - float64(before.Total)
	if total <= 0 {
		return 0, fmt.Errorf("no CPU time passed between two reads of /proc/stat")
	}
	idle := float64(after.Idle) + float64(after.Iowait) - float64(before.Idle) - float64(before.Iowait)
	return min(max(100*(total-idle)/total, 0), 100), nil
}

func collectCPUStats(out io.Reader) (*Stats, error) {
	scanner := bufio.NewScanner(out)
	// The line after the CPUs, "intr", outgrows the default on a machine with many interrupts.
	scanner.Buffer(nil, 4<<20)
	var cpu Stats
	cpuStats := []cpuStat{
		{"user", &cpu.User},
		{"nice", &cpu.Nice},
		{"system", &cpu.System},
		{"idle", &cpu.Idle},
		{"iowait", &cpu.Iowait},
		{"irq", &cpu.Irq},
		{"softirq", &cpu.Softirq},
		{"steal", &cpu.Steal},
		{"guest", &cpu.Guest},
		{"guest_nice", &cpu.GuestNice},
	}
	if !scanner.Scan() {
		return nil, fmt.Errorf("failed to scan /proc/stat")
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) < 2 {
		return nil, fmt.Errorf("unexpected first line in /proc/stat")
	}
	// A kernel that adds a column is no reason to fail, or to run off cpuStats.
	valStrs := fields[1:min(len(fields), len(cpuStats)+1)]
	cpu.StatCount = len(valStrs)
	for i, valStr := range valStrs {
		val, err := strconv.ParseUint(valStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to scan %s from /proc/stat", cpuStats[i].name)
		}
		*cpuStats[i].ptr = val
		cpu.Total += val
	}
	cpu.Total -= cpu.Guest
	cpu.Total -= cpu.GuestNice
	// One line for each CPU follows, and what comes after them is of no interest.
	for scanner.Scan() {
		number, isCPU := strings.CutPrefix(scanner.Text(), "cpu")
		if !isCPU || number == "" || !unicode.IsDigit(rune(number[0])) {
			break
		}
		cpu.CPUCount++
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan error for /proc/stat: %s", err)
	}
	return &cpu, nil
}

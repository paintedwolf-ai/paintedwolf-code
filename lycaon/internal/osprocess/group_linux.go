//go:build linux

package osprocess

import (
	"fmt"
	"os"
	"strconv"
)

// GroupCommands names the running programs of a process group.
func GroupCommands(pgid int) ([]string, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("read process group: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue // the process ended
		}
		record, err := ParseLinuxStat(raw)
		if err == nil && record.GroupID == pgid && !record.Zombie {
			names = append(names, record.Command)
		}
	}
	return names, nil
}

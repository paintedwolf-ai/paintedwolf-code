package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func processGroupEntries(group int) ([]groupProcessMemory, error) {
	dirEntries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	pageSize := int64(os.Getpagesize())
	var entries []groupProcessMemory
	for _, entry := range dirEntries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		path := filepath.Join("/proc", entry.Name(), "stat")
		raw, err := os.ReadFile(path) // #nosec G304 -- /proc/<pid>/stat for a numeric directory name
		if vanishedProcess(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pgid, pages, err := linuxProcessMemory(string(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		entries = append(entries, groupProcessMemory{
			PID:      pid,
			PGID:     pgid,
			RSSBytes: pages * pageSize,
		})
	}
	return entries, nil
}

func linuxProcessMemory(stat string) (int, int64, error) {
	closing := strings.LastIndexByte(stat, ')')
	if closing < 0 {
		return 0, 0, fmt.Errorf("process stat has no command boundary")
	}
	fields := strings.Fields(stat[closing+1:])
	if len(fields) < 22 {
		return 0, 0, fmt.Errorf("incomplete process stat")
	}
	group, err := strconv.Atoi(fields[2])
	if err != nil {
		return 0, 0, err
	}
	rss, err := strconv.ParseInt(fields[21], 10, 64)
	if err != nil || rss < 0 {
		return 0, 0, fmt.Errorf("invalid resident page count %q", fields[21])
	}
	return group, rss, nil
}

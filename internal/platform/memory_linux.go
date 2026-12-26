package platform

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// GroupMemory is the resident memory of the process group led by pid.
func GroupMemory(pid int) uint64 {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	var total uint64
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// After the name in parentheses: state, ppid, pgrp (3rd), … rss (22nd).
		f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
		if len(f) < 22 || f[2] != strconv.Itoa(pid) {
			continue
		}
		pages, _ := strconv.ParseUint(f[21], 10, 64)
		total += pages * uint64(os.Getpagesize())
	}
	return total
}

// totalMemory is the machine's memory, or the container's limit if lower.
func totalMemory() uint64 {
	var total uint64
	b, _ := os.ReadFile("/proc/meminfo")
	if f := strings.Fields(string(b)); len(f) > 1 && f[0] == "MemTotal:" {
		kb, _ := strconv.ParseUint(f[1], 10, 64)
		total = kb << 10
	}
	for _, path := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64); err == nil && n > 0 && (total == 0 || n < total) {
			total = n
		}
	}
	return total
}

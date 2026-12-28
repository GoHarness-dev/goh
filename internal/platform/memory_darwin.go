package platform

import (
	"encoding/binary"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// proc_info(2) as libproc calls it: list a process group's members, and read
// one process's rusage, whose ri_phys_footprint counts compressed memory too
// (resident size does not, so a runaway process would seem to stop growing).
const (
	sysProcInfo       = 336
	callListPIDs      = 1
	callPIDRusage     = 9
	listByGroup       = 2 // PROC_PGRP_ONLY
	rusageSize        = 96
	physFootprintByte = 72
)

// GroupMemory is the memory in use by the process group led by pid.
func GroupMemory(pid int) uint64 {
	var pids [1024]int32
	n, _, e := syscall.Syscall6(sysProcInfo, callListPIDs, listByGroup, uintptr(pid), 0, uintptr(unsafe.Pointer(&pids[0])), unsafe.Sizeof(pids))
	if e != 0 {
		return 0
	}
	var total uint64
	for _, p := range pids[:min(int(n)/4, len(pids))] {
		var usage [rusageSize]byte
		if p <= 0 {
			continue
		}
		if _, _, e := syscall.Syscall6(sysProcInfo, callPIDRusage, uintptr(p), 0, 0, uintptr(unsafe.Pointer(&usage[0])), 0); e == 0 {
			total += binary.LittleEndian.Uint64(usage[physFootprintByte:])
		}
	}
	return total
}

func totalMemory() uint64 {
	n, _ := unix.SysctlUint64("hw.memsize")
	return n
}

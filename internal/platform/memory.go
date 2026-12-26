package platform

import (
	"sync"
	"time"
)

// memoryLimit is what one command may use: three quarters of the memory, so
// a runaway script is stopped before the machine or container stops answering.
var memoryLimit = sync.OnceValue(func() uint64 { return totalMemory() / 4 * 3 })

const memoryPoll = 500 * time.Millisecond

// GuardMemory kills the process group led by pid once it uses more than the
// memory limit, and then calls exceeded with that limit. It ends with done.
func GuardMemory(pid int, done <-chan struct{}, exceeded func(limit uint64)) {
	guardMemory(pid, memoryLimit(), done, exceeded)
}

func guardMemory(pid int, limit uint64, done <-chan struct{}, exceeded func(limit uint64)) {
	if limit == 0 {
		return
	}
	tick := time.NewTicker(memoryPoll)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			if GroupMemory(pid) > limit {
				exceeded(limit)
				KillGroup(pid)
				return
			}
		}
	}
}

//go:build !darwin && !linux

package platform

// GroupMemory is not measured here, so no memory limit applies.
// shortcut: Windows commands have no memory limit, add a job object when needed.
func GroupMemory(int) uint64 { return 0 }

func totalMemory() uint64 { return 0 }

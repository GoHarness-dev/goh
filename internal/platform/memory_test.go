//go:build darwin || linux

package platform

import (
	"os/exec"
	"testing"
	"time"
)

// A command that keeps taking memory is killed at the limit, wherever in its
// process group the memory is used; one below the limit runs on.
func TestGuardMemory(t *testing.T) {
	if totalMemory() < 1<<28 {
		t.Fatalf("total memory %d", totalMemory())
	}
	for _, c := range []struct {
		limit uint64
		want  bool
	}{{40 << 20, true}, {4 << 30, false}} {
		// A child of the shell holds about 100 MB while it sleeps. The true after
		// sleep stops dash from replacing that child with sleep, which frees it.
		cmd := exec.Command("/bin/sh", "-c", `(x=$(head -c 100000000 /dev/zero | tr '\0' 'a'); sleep 1.5; true); true`)
		NewGroup(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done, ended := make(chan struct{}), make(chan bool, 1)
		go func() {
			hit := false
			guardMemory(cmd.Process.Pid, c.limit, done, func(uint64) { hit = true })
			ended <- hit
		}()
		start := time.Now()
		err := cmd.Wait()
		close(done)
		if hit := <-ended; hit != c.want || (err != nil) != c.want {
			t.Fatalf("limit %d: exceeded %v, exit %v after %v", c.limit, hit, err, time.Since(start))
		}
	}
}

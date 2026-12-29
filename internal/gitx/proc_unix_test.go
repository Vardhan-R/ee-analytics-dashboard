//go:build unix

package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A git that hangs is killed when the timeout expires, together with the
// processes it started.
//
// Not parallel: with a timeout this short the test must not compete with the
// other tests for process creation, which is slow under the race detector.
func TestTimeoutKillsProcessGroup(t *testing.T) {
	f := newFixture(t)
	f.write("f.txt", "1\n")
	f.commit("c1")

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// `git fetch` starts a child, as the real one does, and waits for it.
	rec := newRecorder(t, fmt.Sprintf(`case "$1" in fetch)
	sleep 300 &
	echo $! > '%s'
	wait
	exit 0;;
esac`, pidFile))
	g := newGit(t, func(o *Options) {
		o.GitPath = rec.path
		o.Timeout = 8 * time.Second // generous: the version check in New shares this timeout and is slow on a loaded machine
	})
	r := openRepo(t, g)
	if err := r.EnsureCloned(t.Context(), f.dir); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err := r.Fetch(t.Context())
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Fetch: err = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "git fetch") || !strings.Contains(err.Error(), "timed out after 8s") {
		t.Errorf("error does not say what timed out: %v", err)
	}
	if elapsed > 30*time.Second {
		t.Errorf("Fetch returned after %s", elapsed)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the stand-in never started its child: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d of the timed-out git is still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The caller's own deadline is reported as such.
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := r.Fetch(ctx); !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timed out after") {
		t.Errorf("Fetch with an expiring context: err = %v", err)
	}
}

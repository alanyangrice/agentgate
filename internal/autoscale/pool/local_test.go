package pool_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/alanyangrice/agentgate/internal/autoscale/pool"
	"github.com/alanyangrice/agentgate/internal/core"
)

// sleeper stands in for a model server: a process that runs until stopped.
func sleeper(core.ServerID) *exec.Cmd { return exec.Command("sleep", "300") }

// stubborn is a server that ignores being asked to stop.
func stubborn(core.ServerID) *exec.Cmd {
	return exec.Command("sh", "-c", `trap "" TERM; while true; do sleep 1; done`)
}

func newPool(t *testing.T, dir string, command func(core.ServerID) *exec.Cmd) *pool.Local {
	t.Helper()
	p, err := pool.NewLocal(dir, []core.ServerID{"gpu-2", "gpu-1"}, command, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, id := range []core.ServerID{"gpu-1", "gpu-2"} {
			_ = p.Stop(id)
		}
	})
	return p
}

func list(t *testing.T, p *pool.Local) map[core.ServerID]pool.Machine {
	t.Helper()
	machines, err := p.List()
	if err != nil {
		t.Fatal(err)
	}
	out := map[core.ServerID]pool.Machine{}
	for _, m := range machines {
		out[m.ID] = m
	}
	return out
}

func exists(pid int) bool { return syscall.Kill(pid, 0) == nil }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func TestEveryServerIsListedWhetherItRunsOrNot(t *testing.T) {
	p := newPool(t, t.TempDir(), sleeper)
	machines, err := p.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(machines) != 2 || machines[0].ID != "gpu-1" || machines[1].ID != "gpu-2" || machines[0].Running || machines[1].Running {
		t.Fatalf("list = %+v, want gpu-1 and gpu-2 in that order, neither running", machines)
	}
	if err := p.Start("gpu-2"); err != nil {
		t.Fatal(err)
	}
	got := list(t, p)
	if got["gpu-1"].Running || !got["gpu-2"].Running || !exists(got["gpu-2"].PID) {
		t.Fatalf("after starting gpu-2: %+v, want only gpu-2 running, with a process", got)
	}
}

func TestStartingARunningServerDoesNotStartASecondProcess(t *testing.T) {
	p := newPool(t, t.TempDir(), sleeper)
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	first := list(t, p)["gpu-1"].PID
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	if second := list(t, p)["gpu-1"].PID; second != first {
		t.Errorf("the second start gave process %d, want the first one (%d) left alone", second, first)
	}
}

func TestStopEndsTheProcessAndCanBeAskedTwice(t *testing.T) {
	p := newPool(t, t.TempDir(), sleeper)
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	pid := list(t, p)["gpu-1"].PID
	for range 2 {
		if err := p.Stop("gpu-1"); err != nil {
			t.Fatal(err)
		}
	}
	if list(t, p)["gpu-1"].Running {
		t.Error("gpu-1 is still listed as running after a stop")
	}
	eventually(t, "the process is gone", func() bool { return !exists(pid) })
}

func TestAServerThatIgnoresAStopIsKilled(t *testing.T) {
	p := newPool(t, t.TempDir(), stubborn)
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	pid := list(t, p)["gpu-1"].PID
	time.Sleep(100 * time.Millisecond) // let the shell set its trap
	begun := time.Now()
	if err := p.Stop("gpu-1"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begun); took < 300*time.Millisecond {
		t.Errorf("stopped after %v, want it given the 300ms to stop by itself first", took)
	}
	eventually(t, "the process is gone", func() bool { return !exists(pid) })
	if list(t, p)["gpu-1"].Running {
		t.Error("gpu-1 is still listed as running")
	}
}

func TestAServerThatDiedIsListedAsNotRunningAndCanBeStartedAgain(t *testing.T) {
	p := newPool(t, t.TempDir(), sleeper)
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	pid := list(t, p)["gpu-1"].PID
	if pid <= 0 {
		// Process 0 means "everything in my group", this test included.
		t.Fatalf("gpu-1 was started and is listed with process %d", pid)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the dead server is listed as not running", func() bool { return !list(t, p)["gpu-1"].Running })
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	if got := list(t, p)["gpu-1"]; !got.Running || got.PID == pid {
		t.Errorf("after starting it again: %+v, want a new process", got)
	}
}

// An autoscaler that starts again has no memory of what the last one
// started. The servers are still found, because the record is the pool's.
func TestAnotherPoolOnTheSameDirectoryFindsAndStopsTheServers(t *testing.T) {
	dir := t.TempDir()
	old := newPool(t, dir, sleeper)
	if err := old.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	pid := list(t, old)["gpu-1"].PID

	fresh := newPool(t, dir, sleeper)
	if got := list(t, fresh)["gpu-1"]; !got.Running || got.PID != pid {
		t.Fatalf("the new pool lists gpu-1 as %+v, want it running as process %d", got, pid)
	}
	if err := fresh.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	if got := list(t, fresh)["gpu-1"].PID; got != pid {
		t.Errorf("the new pool started a second process (%d) for a server that was running (%d)", got, pid)
	}
	if err := fresh.Stop("gpu-1"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the process is gone", func() bool { return !exists(pid) })
	if list(t, old)["gpu-1"].Running {
		t.Error("the old pool still lists gpu-1 as running")
	}
}

func TestARecordThatIsNotAProcessIsThrownAway(t *testing.T) {
	dir := t.TempDir()
	p := newPool(t, dir, sleeper)
	if err := os.WriteFile(filepath.Join(dir, "gpu-1.pid"), []byte("not a number"), 0o644); err != nil {
		t.Fatal(err)
	}
	if list(t, p)["gpu-1"].Running {
		t.Error("gpu-1 is listed as running from a record that names no process")
	}
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	if !list(t, p)["gpu-1"].Running {
		t.Error("gpu-1 could not be started after the bad record")
	}
}

// A record can outlive its server, and by then the number in it may belong
// to a program that has nothing to do with the pool.
func TestARecordThatPointsAtAnotherProgramIsNotTakenForTheServerOrStopped(t *testing.T) {
	stranger := exec.Command("sleep", "301")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- stranger.Wait() }()
	t.Cleanup(func() { _ = stranger.Process.Kill() })

	dir := t.TempDir()
	p := newPool(t, dir, sleeper)
	if err := os.WriteFile(filepath.Join(dir, "gpu-1.pid"), []byte(strconv.Itoa(stranger.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	if list(t, p)["gpu-1"].Running {
		t.Error("gpu-1 is listed as running, and the process in its record is another program")
	}
	if err := p.Stop("gpu-1"); err != nil {
		t.Fatal(err)
	}
	if err := p.Start("gpu-1"); err != nil {
		t.Fatal(err)
	}
	if got := list(t, p)["gpu-1"]; !got.Running || got.PID == stranger.Process.Pid {
		t.Errorf("after a start gpu-1 is %+v, want a process of its own", got)
	}
	select {
	case err := <-ended:
		t.Fatalf("the other program was stopped (%v), and the pool had no business with it", err)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestAServerThePoolDoesNotHaveIsRefused(t *testing.T) {
	p := newPool(t, t.TempDir(), sleeper)
	if err := p.Start("gpu-9"); err == nil {
		t.Error("starting gpu-9 worked, want an error")
	}
	if err := p.Stop("gpu-9"); err == nil {
		t.Error("stopping gpu-9 worked, want an error")
	}
}

func TestIDsThatCannotBeFileNamesAreRefused(t *testing.T) {
	for _, ids := range [][]core.ServerID{nil, {""}, {"a/b"}, {`a\b`}, {"../x"}, {"gpu-1", "gpu-1"}} {
		if _, err := pool.NewLocal(t.TempDir(), ids, sleeper, time.Second); err == nil {
			t.Errorf("NewLocal accepted %q", ids)
		}
	}
}

// Package pool starts and stops model servers.
//
// The autoscaler decides how many servers should run. A pool is what makes
// that true, and it is also the record of which servers are running. The
// record is kept outside the autoscaler on purpose. An autoscaler that
// crashes and starts again, or a second one that takes over, asks the pool
// what exists. It does not rely on remembering what it started, so a
// server it has forgotten is still found and still stopped.
//
// Local is the pool for this machine: each server is a process. On AWS the
// pool will be the EC2 API, which keeps its own record in the same way.
package pool

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alanyangrice/agentgate/internal/core"
)

// Machine is one server the pool knows.
type Machine struct {
	ID core.ServerID
	// Cloud is where the server runs. It is empty when the pool has only
	// one place.
	Cloud core.CloudName
	// Running means its process exists. It says nothing about whether
	// the server is ready for requests: the gateway knows that from the
	// server's heartbeats.
	Running bool
	// PID is the process, when it is running.
	PID int
}

// Local runs a fixed set of servers as processes on this machine.
//
// The record of what is running is one file per server in a directory,
// holding the process ID and the command line the server was started with.
// A file whose process has gone is removed the next time anyone looks.
//
// The servers may stand for machines in more than one cloud (InClouds). A
// real cloud sometimes has no machine to give. To stand for that, a file
// named after the cloud and ending in ".full", such as "aws.full", in the
// pool's directory makes every start in that cloud fail until the file is
// removed. Servers already running there are not touched.
type Local struct {
	dir     string
	ids     []core.ServerID
	clouds  map[core.ServerID]core.CloudName
	command func(core.ServerID) *exec.Cmd
	grace   time.Duration
}

// NewLocal returns a pool of the servers named in ids. command builds the
// process for one of them. grace is how long a server is given to stop by
// itself before it is killed. Two pools given the same directory are the
// same pool.
func NewLocal(dir string, ids []core.ServerID, command func(core.ServerID) *exec.Cmd, grace time.Duration) (*Local, error) {
	if len(ids) == 0 {
		return nil, errors.New("pool: no servers to manage")
	}
	seen := map[core.ServerID]bool{}
	for _, id := range ids {
		// The ID becomes a file name.
		if id == "" || strings.ContainsAny(string(id), `/\`) || seen[id] {
			return nil, fmt.Errorf("pool: server id %q is empty, repeated, or has a slash in it", id)
		}
		seen[id] = true
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("pool: %w", err)
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return &Local{dir: dir, ids: ids, command: command, grace: grace}, nil
}

// InClouds says which cloud each server stands in. A server it does not
// name is in no cloud. Call it before the pool is used.
//
// The cloud comes from what the pool is told now and not from the record of
// a running server, so a server started before its cloud was named is still
// found, counted and stopped.
func (p *Local) InClouds(of map[core.ServerID]core.CloudName) { p.clouds = of }

// List reports every server of the pool, running or not, sorted by ID.
func (p *Local) List() ([]Machine, error) {
	out := make([]Machine, 0, len(p.ids))
	for _, id := range p.ids {
		pid, err := p.running(id)
		if err != nil {
			return nil, err
		}
		out = append(out, Machine{ID: id, Cloud: p.clouds[id], Running: pid != 0, PID: pid})
	}
	return out, nil
}

// Start starts the server if it is not running. Starting a server that is
// running does nothing, so a start that was asked for twice gives one
// process.
func (p *Local) Start(id core.ServerID) error {
	if !slices.Contains(p.ids, id) {
		return fmt.Errorf("pool: no server %q", id)
	}
	if pid, err := p.running(id); err != nil || pid != 0 {
		return err
	}
	if cloud := p.clouds[id]; cloud != "" {
		full := filepath.Join(p.dir, string(cloud)+".full")
		if _, err := os.Stat(full); err == nil {
			return fmt.Errorf("pool: start %s: %s has no machine to give (%s exists)", id, cloud, full)
		}
	}
	cmd := p.command(id)
	// A group of its own, so that Ctrl-C in the autoscaler's terminal
	// does not also stop the servers. They outlive the autoscaler, as a
	// cloud machine would.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("pool: start %s: %w", id, err)
	}
	// Collect the process when it ends. Until it is collected the system
	// still shows it, and List would report a dead server as running.
	go func() { _ = cmd.Wait() }()
	// The record is written whole under another name and then renamed,
	// so that nobody reads half of it and takes the server for a stranger.
	record := strconv.Itoa(cmd.Process.Pid) + "\n" + strings.Join(cmd.Args, " ") + "\n"
	err := os.WriteFile(p.file(id)+".new", []byte(record), 0o644)
	if err == nil {
		err = os.Rename(p.file(id)+".new", p.file(id))
	}
	if err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("pool: record %s: %w", id, err)
	}
	return nil
}

// Stop stops the server and returns once its process has gone. It asks
// first, and kills the process if it has not stopped within the grace
// time. Stopping a server that is not running does nothing.
func (p *Local) Stop(id core.ServerID) error {
	if !slices.Contains(p.ids, id) {
		return fmt.Errorf("pool: no server %q", id)
	}
	pid, err := p.running(id)
	if err != nil || pid == 0 {
		return err
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for deadline := time.Now().Add(p.grace); alive(pid) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if alive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		for deadline := time.Now().Add(5 * time.Second); alive(pid) && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if alive(pid) {
		return fmt.Errorf("pool: %s (process %d) would not stop", id, pid)
	}
	return p.forget(id)
}

// running returns the server's process ID, or 0 when it is not running.
//
// The number in the record is not enough to go by. Once a server has ended,
// the system hands its number to some other program, and a record left
// behind would then point at a stranger, which Stop would kill. So the
// process must also show the command line the server was started with.
//
// That command line is read from the record, and not built from this
// pool's settings. An autoscaler is often stopped and started again to
// change a setting of the servers, and the servers it started before still
// run with the old one. They are still its servers, to be counted and
// stopped.
func (p *Local) running(id core.ServerID) (int, error) {
	text, err := os.ReadFile(p.file(id))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("pool: %w", err)
	}
	number, started, _ := strings.Cut(string(text), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(number))
	if err != nil || pid <= 0 {
		return 0, p.forget(id)
	}
	shown, err := commandLine(pid)
	if err != nil {
		return 0, err
	}
	if shown == "" || shown != strings.TrimSpace(started) {
		// The server ended by itself, or its number now belongs to
		// another program.
		return 0, p.forget(id)
	}
	return pid, nil
}

// commandLine returns the command line of the process with that number, or
// "" when there is no such process. "ps" is asked because it answers the
// same way on Linux and macOS. A process that has ended and not been
// collected yet shows something else than its command line, so it is not
// taken for a running server.
//
// When "ps" itself cannot be run, that is an error and says nothing about
// the process. Reading it as "gone" would forget a server that runs.
func commandLine(pid int) (string, error) {
	out, err := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0 {
		// How ps says that no process has this number.
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("pool: cannot ask ps about process %d: %w", pid, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (p *Local) forget(id core.ServerID) error {
	if err := os.Remove(p.file(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("pool: %w", err)
	}
	return nil
}

func (p *Local) file(id core.ServerID) string {
	return filepath.Join(p.dir, string(id)+".pid")
}

// alive reports whether a process with this ID exists. Signal 0 sends
// nothing and only checks. "Not permitted" also means it exists.
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

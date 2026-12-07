//go:build freebsd

package bhyve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// Process is a running bhyve process, found by the name of the VM it
// runs rather than through the VM that started it.
//
// Pid and Started together identify the process: a pid alone can be
// reused once the process has exited, and a later process with the same
// pid is a different process with a different start time.
type Process struct {
	// Pid is the bhyve process id.
	Pid int

	// Name is the VM the process runs.
	Name string

	// Started is when the kernel started the process.
	Started time.Time
}

// stopPoll is how often StopByName looks for bhyve to have exited.
const stopPoll = 50 * time.Millisecond

// killWait bounds how long StopByName waits for bhyve to go after
// SIGKILL. A process that is still there by then is stuck in the
// kernel, and saying so beats waiting for ever.
const killWait = 10 * time.Second

// FindByName returns the live bhyve process running the VM called name.
//
// It is for a process other than the one that started the VM: a
// command-line tool, or a supervisor after a restart, which has a name
// but no VM. The process table is read from the kernel; nothing is run.
//
// A process is the VM's when all of these hold:
//
//   - it runs as root, real and effective user both, since bhyve needs
//     root to create a VM; a process any user could start is ignored;
//   - its executable is DefaultBhyvePath, as the kernel reports it;
//   - its command is bhyve;
//   - either its argument vector is the title bhyve gives itself once
//     running, the single string "bhyve: <name>" (ps(1) adds the
//     " (bhyve)" it shows after it), or the last element of its argument
//     vector is exactly name, as in the "bhyve -k <file> <name>" that
//     Start runs before bhyve retitles itself.
//
// So a VM of another name that merely starts with this one does not
// match, nor does a process of another command or another user whose
// arguments end in the name. A zombie does not count: it runs nothing.
// A bhyve run from another path, through a Tool, is not found.
//
// The caller must be root; otherwise the error wraps os.ErrPermission.
// An unprivileged caller could not signal bhyve, and under
// security.bsd.see_other_uids=0 could not even see it, so "not running"
// would be a guess. Only 64-bit FreeBSD is supported; elsewhere the
// error wraps ErrUnsupported.
//
// A matching process whose executable cannot be read is an error for
// that VM, never a miss: the kernel cannot name the executable of a
// bhyve whose binary was removed while it ran, as an upgrade of the base
// system does, and such a process may well be the VM's. Lookups of other
// VMs are not affected.
//
// name must be a valid VM name, as for Config; otherwise the error wraps
// ErrInvalidConfig. When no process runs the VM, the error wraps
// ErrNotRunning. When more than one does, FindByName returns an error
// rather than pick one.
func FindByName(name string) (Process, error) {
	if err := requireRoot("find", name); err != nil {
		return Process{}, err
	}
	return findByName(kernelProcs{}, name)
}

// requireRoot refuses a caller that is not root. Only root's processes
// can be the VM's, so an unprivileged caller could neither signal one nor,
// where see_other_uids is off, even see one: not found would be a guess.
func requireRoot(op, name string) error {
	if euid := os.Geteuid(); euid != 0 {
		return newError(op, name, fmt.Errorf("needs root to see and signal bhyve, running as uid %d: %w",
			euid, os.ErrPermission))
	}
	return nil
}

// StopByName stops the bhyve process running the VM called name, without
// a VM to go through: see FindByName for how the process is found.
//
// It sends SIGTERM, which is what Stop sends and means the same thing to
// the guest, and waits until that process has exited. If ctx is done
// first, the process is killed with SIGKILL, and with it its process
// group when bhyve leads one, as it does when Start ran it. A VM that is
// not running is not an error.
//
// Before each signal the process is looked up again by pid and checked
// to have the same start time and still to be this VM's bhyve, so a pid
// that was reused after bhyve exited is never signalled. A process
// already gone by then counts as stopped. The window between that check
// and the signal is the kernel's own: there is no way to hold on to
// another process's identity across a kill(2).
//
// A ctx that is already done kills at once, with no grace for the guest.
//
// StopByName returns nil once the process has gone, whether SIGTERM or
// SIGKILL ended it, and no bhyve is running the VM any more. If one is,
// because the VM was started again or the process no longer looked like
// itself (a reused pid, a clock step moving its start time), it is not
// signalled and StopByName returns an error. Like Stop, it does not remove the VM from the
// kernel, because bhyve leaves it behind on exit; DestroyByName does
// that.
func StopByName(ctx context.Context, name string) error {
	if err := requireRoot("stop", name); err != nil {
		return err
	}
	return stopByName(ctx, kernelProcs{}, name, stopPoll, killWait)
}

// procEntry is what the kernel reports about one process.
type procEntry struct {
	pid     int
	pgid    int
	uid     int // effective
	ruid    int // real
	comm    string
	started time.Time
	zombie  bool
}

// procTable is where FindByName and StopByName read processes from and
// send signals to: the kernel, or a stand-in in tests.
type procTable interface {
	// list returns every process.
	list() ([]procEntry, error)
	// lookup returns one process, or errNoProcess.
	lookup(pid int) (procEntry, error)
	// args returns a process's argument vector, or errNoProcess.
	args(pid int) ([]string, error)
	// path returns a process's executable, or errNoProcess.
	path(pid int) (string, error)
	// kill sends sig to pid, or to the process group -pid.
	kill(pid int, sig syscall.Signal) error
}

// errNoProcess is a procTable's answer for a pid with no process.
var errNoProcess = errors.New("no such process")

// bhyveComm is bhyve's command name in the process table.
const bhyveComm = "bhyve"

// argsRunVM reports whether args, a bhyve process's argument vector, is
// that of the VM called name. See FindByName.
func argsRunVM(args []string, name string) bool {
	// setproctitle("%s", name) in bhyve: the kernel reports the title
	// as one string. The " (bhyve)" ps shows after it is ps's own
	// decoration, never in the kernel's copy, so it is not accepted.
	if len(args) == 1 && args[0] == bhyveComm+": "+name {
		return true
	}
	return len(args) >= 2 && args[len(args)-1] == name
}

// runsVM reports whether process e is the bhyve of VM name.
func runsVM(t procTable, e procEntry, name string) (bool, error) {
	if e.zombie || e.comm != bhyveComm || e.uid != 0 || e.ruid != 0 {
		return false, nil
	}
	args, err := t.args(e.pid)
	if errors.Is(err, errNoProcess) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the arguments of pid %d: %w", e.pid, err)
	}
	if !argsRunVM(args, name) {
		return false, nil
	}
	// Only now the executable: a root bhyve whose path cannot be read
	// is a problem for its own VM's lookup, not for everyone else's.
	path, err := t.path(e.pid)
	if errors.Is(err, errNoProcess) {
		return false, nil
	}
	if err != nil {
		// ENOENT is what the kernel says once the executable has
		// been unlinked, as an upgrade of the base system does to
		// a running bhyve. Unproven is not ours, nor safe to skip.
		return false, fmt.Errorf("pid %d looks like this VM's bhyve but its executable cannot be read "+
			"(replaced while it runs?): %w", e.pid, err)
	}
	return path == DefaultBhyvePath, nil
}

func findByName(t procTable, name string) (Process, error) {
	const op = "find"

	if err := validateName(name); err != nil {
		return Process{}, newError(op, name, err)
	}

	procs, err := t.list()
	if err != nil {
		return Process{}, newError(op, name, err)
	}

	var found []Process
	for _, e := range procs {
		ok, err := runsVM(t, e, name)
		if err != nil {
			return Process{}, newError(op, name, err)
		}
		if ok {
			found = append(found, Process{Pid: e.pid, Name: name, Started: e.started})
		}
	}

	switch len(found) {
	case 0:
		return Process{}, newError(op, name, ErrNotRunning)
	case 1:
		return found[0], nil
	}
	pids := make([]int, len(found))
	for i, p := range found {
		pids[i] = p.Pid
	}
	return Process{}, newError(op, name,
		fmt.Errorf("%d bhyve processes run this VM (pids %v); refusing to pick one",
			len(found), pids))
}

// current looks p up again and reports whether the process with its pid
// is still p: started at the same moment and still running its VM.
func current(t procTable, p Process) (procEntry, bool, error) {
	e, err := t.lookup(p.Pid)
	if errors.Is(err, errNoProcess) {
		return procEntry{}, false, nil
	}
	if err != nil {
		return procEntry{}, false, err
	}
	if !e.started.Equal(p.Started) {
		return procEntry{}, false, nil
	}
	ok, err := runsVM(t, e, p.Name)
	return e, ok, err
}

// signalIfCurrent sends sig to p if it is still p, and reports whether it
// was. With group set, the signal goes to p's process group instead when
// p leads one.
func signalIfCurrent(t procTable, p Process, sig syscall.Signal, group bool) (bool, error) {
	e, ok, err := current(t, p)
	if err != nil || !ok {
		return false, err
	}
	target := p.Pid
	if group && e.pgid == p.Pid {
		// Negative pid reaches the group, as in Kill.
		target = -p.Pid
	}
	if err := t.kill(target, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func stopByName(ctx context.Context, t procTable, name string, poll, killWait time.Duration) error {
	const op = "stop"

	p, err := findByName(t, name)
	if errors.Is(err, ErrNotRunning) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := stopProcess(ctx, t, p, poll, killWait); err != nil {
		return err
	}

	// The process that was found is gone, or no longer looks like
	// itself: its pid went to another process, or its start time moved
	// with a step of the clock. Either way the VM has to be checked
	// again, by name, before success is reported: a bhyve still running
	// it is what a caller about to destroy the VM must not miss.
	again, err := findByName(t, name)
	if errors.Is(err, ErrNotRunning) {
		return nil
	}
	if err != nil {
		return newError(op, name, fmt.Errorf("checking that it stopped: %w", err))
	}
	return newError(op, name, fmt.Errorf("bhyve is still running this VM (pid %d) after pid %d went", again.Pid, p.Pid))
}

// stopProcess sends p SIGTERM, then SIGKILL once ctx is done, and
// returns when p is no longer current.
func stopProcess(ctx context.Context, t procTable, p Process, poll, killWait time.Duration) error {
	const op = "stop"
	name := p.Name

	if _, err := signalIfCurrent(t, p, syscall.SIGTERM, false); err != nil {
		return newError(op, name, fmt.Errorf("SIGTERM to pid %d: %w", p.Pid, err))
	}

	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		_, ok, err := current(t, p)
		if err != nil {
			return newError(op, name, err)
		}
		if !ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return killByName(t, p, poll, killWait)
		case <-ticker.C:
		}
	}
}

// killByName kills p and waits, up to killWait, for it to go.
func killByName(t procTable, p Process, poll, killWait time.Duration) error {
	const op = "stop"

	if _, err := signalIfCurrent(t, p, syscall.SIGKILL, true); err != nil {
		return newError(op, p.Name, fmt.Errorf("SIGKILL to pid %d: %w", p.Pid, err))
	}

	deadline := time.Now().Add(killWait)
	for {
		_, ok, err := current(t, p)
		if err != nil {
			return newError(op, p.Name, err)
		}
		if !ok {
			return nil
		}
		if time.Now().After(deadline) {
			return newError(op, p.Name,
				fmt.Errorf("bhyve (pid %d) still running %v after SIGKILL", p.Pid, killWait))
		}
		time.Sleep(poll)
	}
}

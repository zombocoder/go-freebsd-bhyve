//go:build freebsd

package bhyve

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// FindByName and StopByName decide whether a process is a VM's bhyve and
// whether it is still the same process before every signal. Those
// decisions are tested here against a process table the test controls;
// the kernel's table is read at the end, unprivileged, to check the
// decoding of what sysctl returns.

// fakeProc is one process in a fakeTable.
type fakeProc struct {
	procEntry
	args []string
}

// sent is a signal a fakeTable was asked to deliver.
type sent struct {
	pid int
	sig syscall.Signal
}

// fakeTable is a procTable over a map. onLookup runs before every
// lookup, onKill after every signal; either can change the table to play
// a process exiting or a pid being reused.
type fakeTable struct {
	mu       sync.Mutex
	procs    map[int]fakeProc
	signals  []sent
	lookups  int
	onLookup func(f *fakeTable, n int)
	onKill   func(f *fakeTable, s sent)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)

func newFake(procs ...fakeProc) *fakeTable {
	f := &fakeTable{procs: map[int]fakeProc{}}
	for _, p := range procs {
		f.procs[p.pid] = p
	}
	return f
}

// bhyveProc is a bhyve process as Start runs it, leading its own group.
func bhyveProc(pid int, args ...string) fakeProc {
	return fakeProc{
		procEntry: procEntry{pid: pid, pgid: pid, comm: "bhyve", started: t0.Add(time.Duration(pid) * time.Second)},
		args:      args,
	}
}

func startArgs(name string) []string {
	return []string{"/usr/sbin/bhyve", "-k", "/var/run/x/gobhyve-" + name + "-123.conf", name}
}

func (f *fakeTable) list() ([]procEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []procEntry
	for _, p := range f.procs {
		out = append(out, p.procEntry)
	}
	slices.SortFunc(out, func(a, b procEntry) int { return a.pid - b.pid })
	return out, nil
}

func (f *fakeTable) lookup(pid int) (procEntry, error) {
	f.mu.Lock()
	f.lookups++
	n, hook := f.lookups, f.onLookup
	f.mu.Unlock()
	if hook != nil {
		hook(f, n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.procs[pid]
	if !ok {
		return procEntry{}, errNoProcess
	}
	return p.procEntry, nil
}

func (f *fakeTable) args(pid int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.procs[pid]
	if !ok {
		return nil, errNoProcess
	}
	return p.args, nil
}

func (f *fakeTable) kill(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	s := sent{pid, sig}
	f.signals = append(f.signals, s)
	hook := f.onKill
	f.mu.Unlock()
	if hook != nil {
		hook(f, s)
	}
	return nil
}

func (f *fakeTable) remove(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.procs, pid)
}

func (f *fakeTable) put(p fakeProc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.procs[p.pid] = p
}

func (f *fakeTable) sent() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.signals)
}

func TestFindByNameMatches(t *testing.T) {
	tests := []struct {
		name  string
		procs []fakeProc
		find  string
		want  int // pid, or 0 for not running
	}{
		{
			name:  "argument vector as Start runs it",
			procs: []fakeProc{bhyveProc(100, startArgs("lab1")...)},
			find:  "lab1", want: 100,
		},
		{
			name:  "argument vector of another bhyve invocation",
			procs: []fakeProc{bhyveProc(100, "bhyve", "-c", "2", "-m", "1G", "-s", "0,hostbridge", "lab1")},
			find:  "lab1", want: 100,
		},
		{
			name:  "title as the kernel reports it",
			procs: []fakeProc{bhyveProc(100, "bhyve: lab1")},
			find:  "lab1", want: 100,
		},
		{
			name:  "title as ps shows it",
			procs: []fakeProc{bhyveProc(100, "bhyve: lab1 (bhyve)")},
			find:  "lab1", want: 100,
		},
		{
			name:  "a longer name is another VM",
			procs: []fakeProc{bhyveProc(100, startArgs("lab10")...), bhyveProc(101, "bhyve: lab10")},
			find:  "lab1", want: 0,
		},
		{
			name:  "a shorter name is another VM",
			procs: []fakeProc{bhyveProc(100, startArgs("lab1")...), bhyveProc(101, "bhyve: lab1")},
			find:  "lab", want: 0,
		},
		{
			name:  "a name ending the same is another VM",
			procs: []fakeProc{bhyveProc(100, startArgs("xlab1")...), bhyveProc(101, "bhyve: xlab1")},
			find:  "lab1", want: 0,
		},
		{
			name:  "picks this VM among its neighbours",
			procs: []fakeProc{bhyveProc(100, startArgs("lab10")...), bhyveProc(101, "bhyve: lab1"), bhyveProc(102, "bhyve: lab11")},
			find:  "lab1", want: 101,
		},
		{
			name: "another command whose arguments end in the name",
			procs: []fakeProc{
				{procEntry: procEntry{pid: 100, pgid: 100, comm: "vi", started: t0}, args: []string{"vi", "lab1"}},
				{procEntry: procEntry{pid: 101, pgid: 101, comm: "sh", started: t0}, args: []string{"sh", "-c", "bhyve: lab1"}},
				{procEntry: procEntry{pid: 102, pgid: 102, comm: "bhyvectl", started: t0}, args: []string{"bhyvectl", "--destroy", "--vm=lab1", "lab1"}},
			},
			find: "lab1", want: 0,
		},
		{
			name: "another command with the title as its only argument",
			procs: []fakeProc{
				{procEntry: procEntry{pid: 100, pgid: 100, comm: "sleep", started: t0}, args: []string{"bhyve: lab1"}},
			},
			find: "lab1", want: 0,
		},
		{
			name:  "the name alone is not an invocation",
			procs: []fakeProc{bhyveProc(100, "lab1")},
			find:  "lab1", want: 0,
		},
		{
			name: "a zombie runs nothing",
			procs: []fakeProc{func() fakeProc {
				p := bhyveProc(100, startArgs("lab1")...)
				p.zombie = true
				return p
			}()},
			find: "lab1", want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := findByName(newFake(tt.procs...), tt.find)
			if tt.want == 0 {
				if !errors.Is(err, ErrNotRunning) {
					t.Fatalf("findByName(%q) = %+v, %v; want ErrNotRunning", tt.find, p, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("findByName(%q): %v", tt.find, err)
			}
			want := Process{Pid: tt.want, Name: tt.find, Started: t0.Add(time.Duration(tt.want) * time.Second)}
			if p != want {
				t.Errorf("findByName(%q) = %+v, want %+v", tt.find, p, want)
			}
		})
	}
}

func TestFindByNameRefusesTwoMatches(t *testing.T) {
	f := newFake(bhyveProc(100, startArgs("lab1")...), bhyveProc(101, "bhyve: lab1"))

	p, err := findByName(f, "lab1")
	if err == nil {
		t.Fatalf("findByName = %+v, want an error for two matches", p)
	}
	if errors.Is(err, ErrNotRunning) {
		t.Fatalf("findByName error %v wraps ErrNotRunning; two matches is not none", err)
	}
	if !strings.Contains(err.Error(), "100") || !strings.Contains(err.Error(), "101") {
		t.Errorf("error %q does not name both pids", err)
	}
}

func TestFindByNameRefusesAnEmptyName(t *testing.T) {
	if _, err := findByName(newFake(bhyveProc(100, "bhyve", "-k", "x", "")), ""); err == nil || errors.Is(err, ErrNotRunning) {
		t.Fatalf("findByName(\"\") = %v, want an error other than not running", err)
	}
}

// argsErrTable fails to read one process's arguments.
type argsErrTable struct {
	*fakeTable
	pid int
	err error
}

func (a argsErrTable) args(pid int) ([]string, error) {
	if pid == a.pid {
		return nil, a.err
	}
	return a.fakeTable.args(pid)
}

func TestFindByNameArgumentsUnreadable(t *testing.T) {
	f := newFake(bhyveProc(100, startArgs("lab2")...), bhyveProc(101, startArgs("lab1")...))

	// Exited between the listing and reading its arguments: skipped.
	p, err := findByName(argsErrTable{f, 100, errNoProcess}, "lab1")
	if err != nil || p.Pid != 101 {
		t.Fatalf("findByName with pid 100 gone = %+v, %v; want pid 101", p, err)
	}

	// Anything else could hide a match, so it is an error, not a miss.
	_, err = findByName(argsErrTable{f, 100, syscall.EPERM}, "lab1")
	if err == nil || errors.Is(err, ErrNotRunning) {
		t.Fatalf("findByName with unreadable arguments = %v, want an error", err)
	}
}

const (
	testPoll     = time.Millisecond
	testKillWait = 200 * time.Millisecond
)

func TestStopByNameNotRunning(t *testing.T) {
	f := newFake(bhyveProc(100, startArgs("lab10")...))

	if err := stopByName(context.Background(), f, "lab1", testPoll, testKillWait); err != nil {
		t.Fatalf("stopByName of a VM that is not running = %v, want nil", err)
	}
	if s := f.sent(); len(s) != 0 {
		t.Errorf("signals sent = %v, want none", s)
	}
}

func TestStopByNameTerminates(t *testing.T) {
	f := newFake(bhyveProc(100, startArgs("lab10")...), bhyveProc(101, "bhyve: lab1"))
	f.onKill = func(f *fakeTable, s sent) {
		if s.sig == syscall.SIGTERM {
			f.remove(s.pid)
		}
	}

	if err := stopByName(context.Background(), f, "lab1", testPoll, testKillWait); err != nil {
		t.Fatalf("stopByName: %v", err)
	}
	if got, want := f.sent(), []sent{{101, syscall.SIGTERM}}; !slices.Equal(got, want) {
		t.Errorf("signals sent = %v, want %v", got, want)
	}
}

// A guest that is listening turns SIGTERM into a shutdown, which takes a
// while; bhyve leaves a zombie until its parent reaps it.
func TestStopByNameWaitsForExit(t *testing.T) {
	f := newFake(bhyveProc(101, startArgs("lab1")...))
	f.onLookup = func(f *fakeTable, n int) {
		if n == 20 {
			p := bhyveProc(101, startArgs("lab1")...)
			p.zombie = true
			f.put(p)
		}
	}

	if err := stopByName(context.Background(), f, "lab1", testPoll, testKillWait); err != nil {
		t.Fatalf("stopByName: %v", err)
	}
	if got, want := f.sent(), []sent{{101, syscall.SIGTERM}}; !slices.Equal(got, want) {
		t.Errorf("signals sent = %v, want %v", got, want)
	}
}

func TestStopByNameKillsTheGroupOnTimeout(t *testing.T) {
	f := newFake(bhyveProc(101, startArgs("lab1")...))
	f.onKill = func(f *fakeTable, s sent) {
		if s.sig == syscall.SIGKILL {
			f.remove(101)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := stopByName(ctx, f, "lab1", testPoll, testKillWait); err != nil {
		t.Fatalf("stopByName: %v", err)
	}
	want := []sent{{101, syscall.SIGTERM}, {-101, syscall.SIGKILL}}
	if got := f.sent(); !slices.Equal(got, want) {
		t.Errorf("signals sent = %v, want %v", got, want)
	}
}

// A bhyve that does not lead its process group, because something other
// than Start ran it, is killed alone: the group is someone else's.
func TestStopByNameKillsOnlyThePidOutsideItsOwnGroup(t *testing.T) {
	p := bhyveProc(101, startArgs("lab1")...)
	p.pgid = 50
	f := newFake(p)
	f.onKill = func(f *fakeTable, s sent) {
		if s.sig == syscall.SIGKILL {
			f.remove(101)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := stopByName(ctx, f, "lab1", testPoll, testKillWait); err != nil {
		t.Fatalf("stopByName: %v", err)
	}
	want := []sent{{101, syscall.SIGTERM}, {101, syscall.SIGKILL}}
	if got := f.sent(); !slices.Equal(got, want) {
		t.Errorf("signals sent = %v, want %v", got, want)
	}
}

// bhyve exits after FindByName and its pid goes to a new process before
// the signal. Neither the new process nor its group may be signalled.
func TestStopByNameDoesNotSignalAReusedPid(t *testing.T) {
	for _, reused := range []struct {
		name string
		proc fakeProc
	}{
		{"by another bhyve of the same VM", bhyveProc(101, startArgs("lab1")...)},
		{"by an unrelated process", fakeProc{procEntry: procEntry{pid: 101, pgid: 101, comm: "sh"}, args: []string{"sh"}}},
	} {
		t.Run(reused.name, func(t *testing.T) {
			f := newFake(bhyveProc(101, startArgs("lab1")...))
			f.onLookup = func(f *fakeTable, n int) {
				if n == 1 {
					p := reused.proc
					p.started = t0.Add(time.Hour)
					f.put(p)
				}
			}

			// Bounded, so that a StopByName that took the new
			// process for bhyve fails by killing it instead of
			// waiting for ever.
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if err := stopByName(ctx, f, "lab1", testPoll, testKillWait); err != nil {
				t.Fatalf("stopByName: %v", err)
			}
			if s := f.sent(); len(s) != 0 {
				t.Errorf("signals sent = %v, want none to a reused pid", s)
			}
		})
	}
}

// The same, with the reuse happening while StopByName waits after
// SIGTERM and ctx then running out: SIGKILL must not follow.
func TestStopByNameDoesNotKillAPidReusedWhileWaiting(t *testing.T) {
	f := newFake(bhyveProc(101, startArgs("lab1")...))
	// Lookup 1 is the check before SIGTERM, 2 the first look after it;
	// the pid changes hands before the check that precedes SIGKILL.
	f.onLookup = func(f *fakeTable, n int) {
		if n == 3 {
			p := bhyveProc(101, startArgs("lab1")...)
			p.started = t0.Add(time.Hour)
			f.put(p)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := stopByName(ctx, f, "lab1", testPoll, testKillWait); err != nil {
		t.Fatalf("stopByName: %v", err)
	}
	if got, want := f.sent(), []sent{{101, syscall.SIGTERM}}; !slices.Equal(got, want) {
		t.Errorf("signals sent = %v, want %v", got, want)
	}
}

func TestStopByNameReportsAProcessThatSurvivesSIGKILL(t *testing.T) {
	f := newFake(bhyveProc(101, startArgs("lab1")...))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	err := stopByName(ctx, f, "lab1", testPoll, testKillWait)
	if err == nil || !strings.Contains(err.Error(), "after SIGKILL") {
		t.Fatalf("stopByName = %v, want an error saying bhyve survived SIGKILL", err)
	}
}

func TestStopByNameRefusesTwoMatches(t *testing.T) {
	f := newFake(bhyveProc(100, startArgs("lab1")...), bhyveProc(101, "bhyve: lab1"))

	if err := stopByName(context.Background(), f, "lab1", testPoll, testKillWait); err == nil {
		t.Fatal("stopByName with two matching processes succeeded, want an error")
	}
	if s := f.sent(); len(s) != 0 {
		t.Errorf("signals sent = %v, want none", s)
	}
}

func TestParseArgs(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"bhyve: lab1\x00", []string{"bhyve: lab1"}},
		{"bhyve\x00-k\x00/tmp/a.conf\x00lab1\x00", []string{"bhyve", "-k", "/tmp/a.conf", "lab1"}},
		{"a\x00\x00b\x00", []string{"a", "", "b"}},
	}
	for _, tt := range tests {
		if got := parseArgs([]byte(tt.in)); !slices.Equal(got, tt.want) {
			t.Errorf("parseArgs(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// The kernel's own table, read without privilege: this process must be
// in it, with its own arguments, group and a start time in the past.
func TestKernelProcsSeesThisProcess(t *testing.T) {
	var k kernelProcs
	pid := os.Getpid()

	procs, err := k.list()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var self *procEntry
	for i := range procs {
		if procs[i].pid == pid {
			self = &procs[i]
		}
	}
	if self == nil {
		t.Fatalf("list of %d processes does not include this one (pid %d)", len(procs), pid)
	}

	e, err := k.lookup(pid)
	if err != nil {
		t.Fatalf("lookup(%d): %v", pid, err)
	}
	if e != *self {
		t.Errorf("lookup = %+v, list has %+v", e, *self)
	}
	if e.zombie {
		t.Error("this process is reported as a zombie")
	}
	if pgid, _ := syscall.Getpgid(pid); e.pgid != pgid {
		t.Errorf("pgid = %d, want %d", e.pgid, pgid)
	}
	if want := os.Args[0][strings.LastIndex(os.Args[0], "/")+1:]; !strings.HasPrefix(want, e.comm) || e.comm == "" {
		t.Errorf("comm = %q, want a prefix of %q", e.comm, want)
	}
	if age := time.Since(e.started); age < 0 || age > time.Hour {
		t.Errorf("started = %v, %v ago", e.started, age)
	}

	args, err := k.args(pid)
	if err != nil {
		t.Fatalf("args(%d): %v", pid, err)
	}
	if !slices.Equal(args, os.Args) {
		t.Errorf("args = %q, want %q", args, os.Args)
	}
}

func TestKernelProcsNoSuchProcess(t *testing.T) {
	var k kernelProcs

	// Above any pid FreeBSD hands out (kern.pid_max is at most 99999).
	const pid = 1 << 30
	if _, err := k.lookup(pid); !errors.Is(err, errNoProcess) {
		t.Errorf("lookup(%d) = %v, want errNoProcess", pid, err)
	}
	if _, err := k.args(pid); !errors.Is(err, errNoProcess) {
		t.Errorf("args(%d) = %v, want errNoProcess", pid, err)
	}
}

func TestFindByNameNothingRunning(t *testing.T) {
	_, err := FindByName("gobhyve-no-such-vm-" + strings.Repeat("x", 8))
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("FindByName of a VM nobody runs = %v, want ErrNotRunning", err)
	}
	if err := StopByName(context.Background(), "gobhyve-no-such-vm-xxxxxxxx"); err != nil {
		t.Fatalf("StopByName of a VM nobody runs = %v, want nil", err)
	}
}

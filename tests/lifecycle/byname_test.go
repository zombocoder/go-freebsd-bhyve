//go:build freebsd

package lifecycle_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	bhyve "github.com/zombocoder/go-freebsd-bhyve"
	"github.com/zombocoder/go-freebsd-bhyve/tests/harness"
)

// TestFindAndStopByName finds a running VM's bhyve by name alone, with
// nothing from the *VM that started it, and stops it the same way.
func TestFindAndStopByName(t *testing.T) {
	harness.RequireHost(t)

	vm := harness.RequireRunningVM(t, 15907)
	name := vm.Name()
	pid := vm.Pid()

	if out, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pid)).Output(); err == nil {
		t.Logf("ps shows bhyve (pid %d) as %q", pid, strings.TrimSpace(string(out)))
	}

	p, err := bhyve.FindByName(name)
	if err != nil {
		t.Fatalf("FindByName(%q): %v", name, err)
	}
	if p.Pid != pid || p.Name != name {
		t.Errorf("FindByName = %+v, want pid %d name %q", p, pid, name)
	}
	if age := time.Since(p.Started); age < 0 || age > harness.Timeout {
		t.Errorf("Started = %v, %v ago; the VM was started just now", p.Started, age)
	}

	// Programs called bhyve that claim the VM's name without being
	// the base system's bhyve running as root are ignored: FindByName
	// neither returns one nor finds the name ambiguous, and
	// StopByName leaves them alone.
	impostors := startImpostors(t, name)
	if p, err := bhyve.FindByName(name); err != nil || p.Pid != pid {
		t.Fatalf("FindByName with impostors running = %+v, %v; want pid %d", p, err, pid)
	}

	// A name this one starts with, or one that starts with it, is
	// another VM.
	for _, other := range []string{name + "0", name[:len(name)-1]} {
		if _, err := bhyve.FindByName(other); !errors.Is(err, bhyve.ErrNotRunning) {
			t.Errorf("FindByName(%q) = %v, want ErrNotRunning", other, err)
		}
	}

	if err := bhyve.StopByName(ctx(t), name); err != nil {
		t.Fatalf("StopByName(%q): %v", name, err)
	}
	if _, err := bhyve.FindByName(name); !errors.Is(err, bhyve.ErrNotRunning) {
		t.Errorf("FindByName after StopByName = %v, want ErrNotRunning", err)
	}

	// No guest ran, so nothing enabled ACPI, and SIGTERM killed bhyve,
	// as with Stop.
	reason, err := vm.Wait(ctx(t))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if reason.Kind != bhyve.ExitSignalled {
		t.Errorf("Kind = %v, want signalled", reason.Kind)
	}
	if alive(pid) {
		t.Errorf("bhyve (pid %d) still exists after StopByName and Wait", pid)
	}

	for _, imp := range impostors {
		if !alive(imp) {
			t.Errorf("impostor (pid %d) was signalled by StopByName", imp)
		}
	}

	// Stopping is not destroying: the VM stays in the kernel.
	if !vm.Exists() {
		t.Error("the VM was removed from the kernel; StopByName must leave that to DestroyByName")
	}

	// A second stop has nothing to do.
	if err := bhyve.StopByName(ctx(t), name); err != nil {
		t.Errorf("StopByName of a stopped VM = %v, want nil", err)
	}
}

// TestStopByNameFromAnotherProcess is the case the API exists for: the
// process that started the VM has exited, bhyve has been reparented to
// init, and a different process stops it knowing only its name.
func TestStopByNameFromAnotherProcess(t *testing.T) {
	harness.RequireHost(t)
	rom := harness.FirmwarePath(t)

	name := harness.Name(t)
	starter := exec.Command(os.Args[0], "-test.run=^$")
	starter.Env = append(os.Environ(),
		starterEnv+"=1",
		starterNameEnv+"="+name,
		starterROMEnv+"="+rom,
		starterErrEnv+"="+t.TempDir()+"/bhyve.err",
		starterDirEnv+"="+t.TempDir())
	var starterErr bytes.Buffer
	starter.Stderr = &starterErr

	var pid int
	t.Cleanup(func() { reapOrphan(t, name, pid) })

	out, err := starter.Output()
	if err != nil {
		t.Fatalf("starter: %v\n%s", err, starterErr.String())
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		t.Fatalf("starter printed %q, want a pid", out)
	}
	if !alive(pid) {
		t.Fatalf("bhyve (pid %d) exited with its starter", pid)
	}

	p, err := bhyve.FindByName(name)
	if err != nil {
		t.Fatalf("FindByName(%q): %v", name, err)
	}
	if p.Pid != pid {
		t.Fatalf("FindByName = pid %d, the starter ran pid %d", p.Pid, pid)
	}

	if err := bhyve.StopByName(ctx(t), name); err != nil {
		t.Fatalf("StopByName(%q): %v", name, err)
	}

	// init reaps it; StopByName already counts a zombie as gone.
	deadline := time.Now().Add(harness.Timeout)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatalf("bhyve (pid %d) still exists after StopByName", pid)
	}
	if _, err := bhyve.FindByName(name); !errors.Is(err, bhyve.ErrNotRunning) {
		t.Errorf("FindByName after StopByName = %v, want ErrNotRunning", err)
	}
	if _, err := os.Stat("/dev/vmm/" + name); err != nil {
		t.Errorf("the VM is gone from the kernel after StopByName: %v", err)
	}
	if err := bhyve.DestroyByName(name); err != nil {
		t.Errorf("DestroyByName: %v", err)
	}
	pid = 0
}

// impostorEnv turns the test binary into a process that only sleeps.
const impostorEnv = "GOBHYVE_TEST_IMPOSTOR"

// nobody is the unprivileged user an impostor runs as.
const nobody = 65534

// startImpostors runs copies of the test binary named bhyve, whose
// command is therefore bhyve and whose last argument is name: one as an
// unprivileged user, one as root from outside the base system. Neither
// is a bhyve running the VM. They are killed when the test ends.
func startImpostors(t *testing.T, name string) []int {
	t.Helper()

	// Not t.TempDir: the unprivileged impostor has to reach its
	// binary, and the test's temporary directories are root's alone.
	dir, err := os.MkdirTemp("", "gobhyve-impostor-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	fake := dir + "/bhyve"
	if err := os.WriteFile(fake, self, 0o755); err != nil {
		t.Fatal(err)
	}

	var pids []int
	for _, cred := range []*syscall.Credential{{Uid: nobody, Gid: nobody}, nil} {
		cmd := exec.Command(fake, "-test.run=^$", name)
		cmd.Args[0] = "bhyve"
		cmd.Env = append(os.Environ(), impostorEnv+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		if err := cmd.Start(); err != nil {
			t.Fatalf("starting an impostor: %v", err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Wait()
		})
		pids = append(pids, cmd.Process.Pid)
	}

	// Let both exec before anyone looks at their command.
	time.Sleep(200 * time.Millisecond)
	return pids
}

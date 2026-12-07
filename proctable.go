//go:build freebsd

package bhyve

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// kernelProcs reads the process table through sysctl(3), the source
// ps(1) and procstat(1) use, and signals with kill(2).
type kernelProcs struct{}

// The sysctl names, from <sys/sysctl.h>.
const (
	ctlKern       = 1  // CTL_KERN
	kernProc      = 14 // KERN_PROC
	kernProcPid   = 1  // KERN_PROC_PID
	kernProcArgs  = 7  // KERN_PROC_ARGS
	kernProcProcs = 8  // KERN_PROC_PROC: every process, no threads
	kernProcPath  = 12 // KERN_PROC_PATHNAME
)

// struct kinfo_proc from <sys/user.h>, as far as it is read here.
//
// The layout is the same on every 64-bit FreeBSD platform, amd64 and
// arm64 among them, and is kept stable by the kernel: new fields take
// spare space, and ki_structsize says which layout a record has. A record
// of any other size is refused rather than misread. Offsets were taken
// with offsetof() on FreeBSD 15.1 amd64 and agree with 14.
const (
	kinfoProcSize  = 1088 // KINFO_PROC_SIZE
	kiStructsize   = 0    // int
	kiPid          = 72   // pid_t
	kiPgid         = 80   // pid_t
	kiUID          = 168  // uid_t, effective
	kiRUID         = 172  // uid_t, real
	kiStart        = 336  // struct timeval: int64 seconds, int64 microseconds
	kiStat         = 388  // char
	kiComm         = 447  // char[COMMLEN + 1]
	kiCommLen      = 20
	stateZombie    = 5 // SZOMB
	sysctlAttempts = 5
)

func (kernelProcs) list() ([]procEntry, error) {
	buf, err := sysctlBytes([]int32{ctlKern, kernProc, kernProcProcs})
	if err != nil {
		return nil, fmt.Errorf("sysctl kern.proc.proc: %w", err)
	}
	return parseKinfoProcs(buf)
}

func (kernelProcs) lookup(pid int) (procEntry, error) {
	buf, err := sysctlBytes([]int32{ctlKern, kernProc, kernProcPid, int32(pid)})
	if errors.Is(err, syscall.ESRCH) {
		return procEntry{}, errNoProcess
	}
	if err != nil {
		return procEntry{}, fmt.Errorf("sysctl kern.proc.pid.%d: %w", pid, err)
	}
	procs, err := parseKinfoProcs(buf)
	if err != nil {
		return procEntry{}, err
	}
	if len(procs) == 0 {
		return procEntry{}, errNoProcess
	}
	return procs[0], nil
}

func (kernelProcs) args(pid int) ([]string, error) {
	buf, err := sysctlBytes([]int32{ctlKern, kernProc, kernProcArgs, int32(pid)})
	if errors.Is(err, syscall.ESRCH) {
		return nil, errNoProcess
	}
	if err != nil {
		return nil, fmt.Errorf("sysctl kern.proc.args.%d: %w", pid, err)
	}
	return parseArgs(buf), nil
}

func (kernelProcs) path(pid int) (string, error) {
	buf, err := sysctlBytes([]int32{ctlKern, kernProc, kernProcPath, int32(pid)})
	if errors.Is(err, syscall.ESRCH) {
		return "", errNoProcess
	}
	if err != nil {
		return "", fmt.Errorf("sysctl kern.proc.pathname.%d: %w", pid, err)
	}
	return string(bytes.TrimRight(buf, "\x00")), nil
}

func (kernelProcs) kill(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

// parseArgs splits kern.proc.args, a NUL-terminated string per argument.
func parseArgs(buf []byte) []string {
	buf = bytes.TrimSuffix(buf, []byte{0})
	if len(buf) == 0 {
		return nil
	}
	return strings.Split(string(buf), "\x00")
}

// parseKinfoProcs decodes an array of struct kinfo_proc.
func parseKinfoProcs(buf []byte) ([]procEntry, error) {
	var procs []procEntry
	for off := 0; off < len(buf); off += kinfoProcSize {
		rec := buf[off:]
		if len(rec) < kinfoProcSize {
			return nil, fmt.Errorf("kinfo_proc: %d trailing bytes, want %d: %w", len(rec), kinfoProcSize, ErrUnsupported)
		}
		rec = rec[:kinfoProcSize]
		size := int32(binary.NativeEndian.Uint32(rec[kiStructsize:]))
		if size != kinfoProcSize {
			return nil, fmt.Errorf("kinfo_proc is %d bytes on this system, not %d: %w",
				size, kinfoProcSize, ErrUnsupported)
		}
		comm := rec[kiComm : kiComm+kiCommLen]
		if i := bytes.IndexByte(comm, 0); i >= 0 {
			comm = comm[:i]
		}
		sec := int64(binary.NativeEndian.Uint64(rec[kiStart:]))
		usec := int64(binary.NativeEndian.Uint64(rec[kiStart+8:]))
		procs = append(procs, procEntry{
			pid:     int(int32(binary.NativeEndian.Uint32(rec[kiPid:]))),
			pgid:    int(int32(binary.NativeEndian.Uint32(rec[kiPgid:]))),
			uid:     int(binary.NativeEndian.Uint32(rec[kiUID:])),
			ruid:    int(binary.NativeEndian.Uint32(rec[kiRUID:])),
			comm:    string(comm),
			started: time.Unix(sec, usec*1000),
			zombie:  rec[kiStat] == stateZombie,
		})
	}
	return procs, nil
}

// sysctlBytes reads a sysctl by MIB, growing the buffer if what it
// returns grows between asking for the size and reading.
func sysctlBytes(mib []int32) ([]byte, error) {
	for attempt := 0; attempt < sysctlAttempts; attempt++ {
		size, err := sysctl(mib, nil)
		if err != nil {
			return nil, err
		}
		if size == 0 {
			return nil, nil
		}
		// Room for processes started since the size was taken.
		buf := make([]byte, size+size/8+kinfoProcSize)
		n, err := sysctl(mib, buf)
		if errors.Is(err, syscall.ENOMEM) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
	return nil, syscall.ENOMEM
}

// sysctl is sysctl(3) on a MIB: with old nil it returns the size of the
// value, otherwise it reads the value into old and returns its length.
func sysctl(mib []int32, old []byte) (int, error) {
	n := uintptr(len(old))
	var p unsafe.Pointer
	if len(old) > 0 {
		p = unsafe.Pointer(&old[0])
	}
	_, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(p), uintptr(unsafe.Pointer(&n)), 0, 0)
	if errno != 0 {
		return int(n), errno
	}
	return int(n), nil
}

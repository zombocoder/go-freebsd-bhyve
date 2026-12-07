# Changelog

All notable changes to this project are documented here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and the project follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
The API may change until v1.0.0.

## [Unreleased]

## [1.2.0] - 2026-12-07

A VM can be found and stopped by name from a process that did not start
it: a command-line tool, or a supervisor after a restart. Existing callers
are unaffected.

### Added

- `FindByName(name)` returns the `Process` (pid, VM name, start time)
  running the VM called name. The process table is read from the kernel
  through sysctl (`kern.proc.proc`, `kern.proc.args`,
  `kern.proc.pathname`); nothing is run. A process counts only when it
  runs as root (real and effective user), its command is bhyve, its
  executable is `DefaultBhyvePath`, and either its arguments are the
  title bhyve sets once running, the single string `bhyve: <name>` (the
  ` (bhyve)` ps prints after it is not in the kernel's copy), or its last
  argument is exactly the name. So `lab1` never matches the bhyve of
  `lab10`, and a program called bhyve that another user runs is ignored
  rather than returned or counted. A matching bhyve whose executable
  cannot be read, as after the base system was upgraded under it, is an
  error for that VM only. The name is checked as `Config` checks it
  (`ErrInvalidConfig`). No match wraps `ErrNotRunning`; more than one is
  an error rather than a guess.
- `StopByName(ctx, name)` sends that process SIGTERM, as `Stop` does, and
  waits for it to exit; when ctx is done it sends SIGKILL, to the process
  group when bhyve leads one, as `Start` arranges. Before each signal the
  pid is looked up again and must have the same start time and still run
  the VM, so a pid reused after bhyve exited is never signalled. Success
  means no bhyve runs the VM any more: if one does, because the VM was
  started again or its process changed under the pid, the error says so.
  A VM that is not running is not an error. Like `Stop`, it leaves the VM
  in the kernel for `DestroyByName`.
- Both need root and return an error wrapping `os.ErrPermission`
  otherwise: an unprivileged caller can signal no bhyve, and with
  `security.bsd.see_other_uids=0` sees none, so "not running" would be a
  guess. Both are for 64-bit FreeBSD, which is where bhyve runs.
- Covered by unit tests against a stand-in process table, including a pid
  reused between finding and signalling, a VM restarted under another
  pid and an unreadable executable, and by `TestFindAndStopByName`, which
  runs impostors called bhyve beside a real VM, and
  `TestStopByNameFromAnotherProcess`, which stops a bhyve whose starter
  has exited.

## [1.1.1] - 2026-11-22

SATA disks and CD-ROMs start on FreeBSD 15. The public API is unchanged.

### Fixed

- SATA disks (`DiskAHCIHD`, `DiskAHCICD`) no longer stop the VM from
  starting on FreeBSD 15. They were rendered as `device=ahci-hd` or
  `device=ahci-cd` with the disk's `path` and options on the device node,
  and bhyve 15 refused the configuration file with `legacy device
  "ahci-cd", use "ahci" instead` followed by `Device emulation
  initialization error`, exiting 4. Those names are legacy aliases that
  only bhyve's command-line parser rewrites (`-s 4,ahci-cd,/path`); from a
  configuration file the ahci emulation reads its drives from per-port
  nodes. Disks are now rendered as `device=ahci` with `port.0.type` (`hd`
  or `cd`), `port.0.path` and the block options (`ro`, `nocache`,
  `direct`, `sectorsize`) under `port.0`, which FreeBSD 14 reads too.
  `DiskModel.String()` still returns the command-line names. Covered by
  `TestAHCIDisksStart`, which boots UEFI firmware with each model.

## [1.1.0] - 2026-11-22

A supervisor can now restart without taking its guests down: bhyve's
standard error can go to a file instead of a pipe. Existing callers are
unaffected.

### Added

- `WithStderrFile(path)` sends bhyve's standard error to a file, opened for
  appending with mode 0600, instead of to a pipe read by the calling
  process. bhyve runs in its own process group and can outlive its caller,
  but with the pipe its next write to standard error after the caller exits
  gets SIGPIPE or EPIPE and can kill the guest; a supervisor that restarts
  without taking its guests down needs the file. Error messages are
  unchanged: what bhyve appended during the run (the last 8 KiB) still
  becomes `ExitReason.Message`, read through a descriptor on the inode bhyve
  writes to, so rotation by rename (newsyslog's default) or by copy and
  truncate is safe. The directory must exist, the path must be a regular
  file, and rotating it is the caller's job. Covered by
  `TestStderrFileOutlivesTheStarter`, which makes bhyve write to its
  standard error after the process that started it has exited.

## [1.0.3] - 2026-11-09

FreeBSD 15 support, a `Start` that no longer reports success for a VM that
fails during startup, CI, examples, and the community files for outside
contributors. The public API is unchanged.

### Added

- CI on GitHub Actions: formatting and `go mod tidy` on Linux; build, vet
  and level 1 on FreeBSD 14.5 and 15.1 VMs, with level 1 run unprivileged;
  level 2 with UEFI firmware where the runner can execute a guest (nested
  AMD-V). Each run fails if a VM or a bhyve process is left behind.
- `make check`, and `-timeout $(TEST_TIMEOUT)` (5m) on every `go test`.
- Examples: `render`, `run`, `supervise`, `inspect` (with go-freebsd-vmm)
  and `cleanup`, each run against FreeBSD 15.1 before being added.
- Community files: Code of Conduct, security policy, issue and pull request
  templates, Dependabot for the workflow actions and go-freebsd-vmm, and an
  expanded CONTRIBUTING with where help is wanted.

### Fixed

- **`Start` reported success for a VM that then failed to start.** It
  returned as soon as the VM appeared under `/dev/vmm`, but bhyve creates
  the VM before it loads the boot ROM and opens device backends, any of
  which can still fail; FreeBSD 14 even creates it before noticing there is
  nothing to boot. Whether `Start` succeeded then depended on scheduling.
  It now waits for bhyve to resume the boot processor, which bhyve 14 and
  15 both do as the last step of startup, read through go-freebsd-vmm.
  `StateRunning` means the same. Covered by
  `TestStartFailsWhenADeviceCannotOpen`, which wires guest memory to make
  the window certain and failed on every run before the fix.
- **The race detector never ran.** FreeBSD enables ASLR by default, and a
  `-race` test binary then prints "This sanitizer is not compatible with
  enabled ASLR" and exits 0, so `go test -race` reported ok without running
  a test. `make race` and CI now run it under `proccontrol -m aslr -s
  disable`. Run that way, it finds no races.
- **Builds on FreeBSD 15.** Requires go-freebsd-vmm v1.1.0; v1.0.0 did not
  compile against FreeBSD 15's headers.
- **Boot ROM on FreeBSD 15.** bhyve 15 reads the firmware from `bootrom`
  and `bootvars` and only falls back to `lpc.bootrom` / `lpc.bootvars`
  with a deprecation warning; bhyve 14 reads only the `lpc.` names. Both
  pairs are now rendered, so one configuration file works on either
  release without the warning. `Config.Extra` cannot override either.
- **Lifecycle tests on FreeBSD 15.** Without a boot ROM, bhyve 15 exits
  with "no bootrom was configured" before creating the VM, where bhyve 14
  created it and left it behind. `TestUnbootableVM` now accepts both and
  checks that `ExitReason.Started` agrees with the kernel.
  `TestDestroyReleasesTheName` gets its leftover VM by killing a running
  one, which works on both releases, instead of skipping on 15.

### Verified

- Levels 1 and 2 on FreeBSD 15.1-RELEASE amd64 (AMD Ryzen 7 5700G) with
  `edk2-bhyve` installed, so the tests that need a live VM ran rather than
  skipped.
- Levels 1 and 2 in CI on FreeBSD 14.5, nested on AMD EPYC, including the
  `Start` fix; level 1 on FreeBSD 15.1.

## [1.0.2] - 2026-10-16

### Added

- A non-FreeBSD stub so pkg.go.dev can render the package documentation.

## [1.0.0] - 2026-10-10

### Added

- **Configuration model.** `Config` with `CPU`, `Memory`, `Firmware`, `Disk`,
  `Network`, `Serial`, `Framebuffer` and passthrough devices, rendering to a
  `bhyve_config(5)` file. Variable names are compile-time constants.
- **PCI slot assignment.** Stable layout with the host bridge at 0:0:0 and the
  LPC bridge at 0:31:0, the rest allocated in configuration order so that a
  guest's device names do not shift between runs. `Config.PCIAddress` reports
  where a device ended up.
- **Validation.** `Config.Check` locally, and `Config.Validate` through
  `bhyve -o config.dump=true`, which parses with bhyve's own parser and needs
  no privilege.
- **Lifecycle.** `New`, `Start`, `Wait`, `Stop`, `Kill`, `Destroy`,
  `DestroyByName`, with `State` and `ExitReason`. All the waits take a
  `context.Context` and honour it.
- **Tests.** Level 1 covering exit decoding, configuration validation and the
  renderer against bhyve's own parser. Level 2 under `tests/` driving real
  bhyve processes, skipping with a reason when the host cannot run one.

### Notes on the bhyve side

Each of these was established by reading `usr.sbin/bhyve` and then checking
against the installed bhyve, and each one shaped the API:

- bhyve leaves the virtual machine in the kernel when it exits. `Destroy` is
  therefore a required step, and `Start` refuses to run over a leftover rather
  than handing the previous guest's state to the new one.
- Exit status 1 is used by `VM_SUSPEND_POWEROFF` and by nine other call sites,
  among them a bad vCPU count and a successful `config.dump`. `ExitReason`
  carries `Started`, taken from the device node rather than the status, because
  the status cannot answer it. Status 4 is not ambiguous and does not need it.
- SIGTERM becomes an ACPI power button press only after the guest has enabled
  ACPI; before that it kills bhyve outright. `Stop` reports which happened.
- `config.dump` resolves and prints the whole configuration without privilege
  and without creating a VM, which is what makes the configuration layer
  testable in a unit test.
- `config.dump` does **not** validate semantics: a CPU topology contradicting
  the vCPU count passes it and fails at startup. The local checks in
  `Config.Check` exist for that reason.
- bhyve stores every configuration variable it is handed, understood or not, so
  that values can reference each other. A misspelled name therefore appears in
  the dump looking healthy and cannot be detected. `Config.Extra` is documented
  as sharp for this reason, and every name this package manages is a constant.
- `destroy_on_poweroff` lets bhyve destroy the VM itself. It is pinned off and
  `Config.Extra` is refused if it tries to set it, since that would pull the VM
  out from under anything holding it open.
- Without a boot ROM, bhyve creates the VM, reports "virtual machine cannot be
  booted" and exits 4 — leaving the VM behind.

[Unreleased]: https://github.com/zombocoder/go-freebsd-bhyve/compare/v1.2.0...HEAD
[1.2.0]: https://github.com/zombocoder/go-freebsd-bhyve/compare/v1.1.1...v1.2.0
[1.1.1]: https://github.com/zombocoder/go-freebsd-bhyve/compare/v1.1.0...v1.1.1
[1.1.0]: https://github.com/zombocoder/go-freebsd-bhyve/compare/v1.0.3...v1.1.0
[1.0.3]: https://github.com/zombocoder/go-freebsd-bhyve/compare/v1.0.2...v1.0.3
[1.0.2]: https://github.com/zombocoder/go-freebsd-bhyve/compare/v1.0.0...v1.0.2
[1.0.0]: https://github.com/zombocoder/go-freebsd-bhyve/releases/tag/v1.0.0

### Changed

- Depend on the published `github.com/zombocoder/go-freebsd-vmm v1.0.0` instead
  of a local `replace` directive. The module is now `go get`-able.

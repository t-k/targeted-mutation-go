//go:build windows

package campaign

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

func newShellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: `cmd.exe /d /s /c "` + command + `"`,
	}
	return cmd
}

const defaultKillGrace = 5 * time.Second

var (
	modkernel32                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = modkernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = modkernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = modkernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = modkernel32.NewProc("TerminateJobObject")
	modntdll                     = syscall.NewLazyDLL("ntdll.dll")
	procNtResumeProcess          = modntdll.NewProc("NtResumeProcess")
)

const (
	windowsCreateSuspended                 = 0x00000004
	windowsProcessSuspendResume            = 0x0800
	windowsProcessSetQuota                 = 0x0100
	windowsJobObjectExtendedLimitInfoClass = 9
	windowsJobObjectLimitKillOnJobClose    = 0x00002000
)

// Mirrors JOBOBJECT_EXTENDED_LIMIT_INFORMATION (and its members): 112 bytes
// on 386, 144 bytes on amd64 and arm64.
type windowsJobBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type windowsIOCounters struct {
	ReadOperationCount, WriteOperationCount, OtherOperationCount uint64
	ReadTransferCount, WriteTransferCount, OtherTransferCount    uint64
}

type windowsJobExtendedLimitInformation struct {
	BasicLimitInformation windowsJobBasicLimitInformation
	// JOBOBJECT_BASIC_LIMIT_INFORMATION is 8-byte aligned in C (LARGE_INTEGER)
	// but Go aligns int64 to 4 bytes on 386, where the C struct has 4 bytes of
	// tail padding that Go omits. Pad here (4 bytes on 386, none on 64-bit);
	// a trailing zero-size field would instead make Go add padding.
	_                     [8 - unsafe.Sizeof(uintptr(0))]byte
	IoInfo                windowsIOCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// Compile-time check that the layout matches the Windows ABI: 112 bytes on
// 386 and 144 bytes on amd64/arm64 (both array lengths must be non-negative).
const windowsJobExtendedLimitInformationSize = 80 + 8*unsafe.Sizeof(uintptr(0))

var (
	_ [unsafe.Sizeof(windowsJobExtendedLimitInformation{}) - windowsJobExtendedLimitInformationSize]struct{}
	_ [windowsJobExtendedLimitInformationSize - unsafe.Sizeof(windowsJobExtendedLimitInformation{})]struct{}
)

// windowsJob tracks a started process and every descendant it creates. The
// job is created with KILL_ON_JOB_CLOSE, so even if this process dies the
// kernel terminates the whole tree when the last job handle closes.
type windowsJob struct {
	job     syscall.Handle
	process syscall.Handle
}

func newWindowsJob(process syscall.Handle) (*windowsJob, error) {
	r, _, err := procCreateJobObjectW.Call(0, 0)
	if r == 0 {
		return nil, err
	}
	job := syscall.Handle(r)
	var info windowsJobExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = windowsJobObjectLimitKillOnJobClose
	if r, _, err := procSetInformationJobObject.Call(uintptr(job), windowsJobObjectExtendedLimitInfoClass, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)); r == 0 {
		_ = syscall.CloseHandle(job)
		return nil, err
	}
	if r, _, err := procAssignProcessToJobObject.Call(uintptr(job), uintptr(process)); r == 0 {
		_ = syscall.CloseHandle(job)
		return nil, err
	}
	return &windowsJob{job: job, process: process}, nil
}

// resumeWindowsProcess resumes a process created with CREATE_SUSPENDED.
// exec.Cmd does not expose the primary thread handle, so the whole process is
// resumed through ntdll's NtResumeProcess.
func resumeWindowsProcess(process syscall.Handle) error {
	if status, _, _ := procNtResumeProcess.Call(uintptr(process)); status != 0 {
		return fmt.Errorf("NtResumeProcess failed: NTSTATUS 0x%08x", uint32(status))
	}
	return nil
}

func (j *windowsJob) terminate() error {
	if r, _, err := procTerminateJobObject.Call(uintptr(j.job), 1); r == 0 {
		return err
	}
	return nil
}

func (j *windowsJob) waitLeader() error {
	event, err := syscall.WaitForSingleObject(j.process, syscall.INFINITE)
	if err != nil {
		return err
	}
	if event != syscall.WAIT_OBJECT_0 {
		return errors.New("unexpected wait result for leader process")
	}
	return nil
}

func (j *windowsJob) close() {
	_ = syscall.CloseHandle(j.process)
	_ = syscall.CloseHandle(j.job)
}

func killWindowsProcessTree(proc *os.Process) error {
	if proc == nil {
		return os.ErrProcessDone
	}
	if proc.Pid > 0 {
		if exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(proc.Pid)).Run() == nil {
			return nil
		}
	}
	return proc.Kill()
}

func configureProcess(cmd *exec.Cmd) *killGraceOutcome {
	return configureProcessGrace(cmd, defaultKillGrace)
}

func configureProcessGrace(cmd *exec.Cmd, grace time.Duration) *killGraceOutcome {
	outcome := &killGraceOutcome{}
	configureProcessGraceWithOutcome(cmd, grace, outcome)
	return outcome
}

func configureProcessGraceWithOutcome(cmd *exec.Cmd, _ time.Duration, outcome *killGraceOutcome) {
	if outcome == nil {
		outcome = &killGraceOutcome{}
	}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		outcome.mu.Lock()
		defer outcome.mu.Unlock()
		if outcome.cleanupDone {
			return os.ErrProcessDone
		}
		outcome.cancelRan = true
		if job, ok := outcome.platform.(*windowsJob); ok && job != nil {
			if job.terminate() == nil {
				return nil
			}
		}
		return killWindowsProcessTree(cmd.Process)
	}
}

// runCmdWithCleanup starts cmd inside a Job Object, waits for the leader to
// exit, terminates any descendants still in the job (before cmd.Wait, so a
// grandchild holding the output pipe cannot stall Wait until WaitDelay), and
// then reaps the leader. If the job cannot be set up (e.g. nested-job limits
// on old Windows), it falls back to the previous behaviour.
func runCmdWithCleanup(ctx, parentCtx context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) error {
	if outcome == nil {
		outcome = &killGraceOutcome{}
	}
	// Start suspended so the process cannot create descendants before it is
	// in the job (a process created before assignment would escape it).
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windowsCreateSuspended
	var (
		process syscall.Handle
		job     *windowsJob
		jobErr  error
	)
	if err := activeProcesses.start(outcome, func() (func(), error) {
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		// The child has not been waited on yet, so its PID cannot have been reused.
		var err error
		process, err = syscall.OpenProcess(windowsProcessSetQuota|windowsProcessSuspendResume|syscall.PROCESS_TERMINATE|syscall.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, fmt.Errorf("open started process: %w", err)
		}
		job, jobErr = newWindowsJob(process)
		if jobErr != nil {
			// No job to terminate: a forced shutdown kills the tree by PID.
			// The PID stays valid until cmd.Wait below reaps the child.
			pid := cmd.Process.Pid
			return func() { _ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run() }, nil
		}
		return func() { _ = job.terminate() }, nil
	}); err != nil {
		return err
	}
	// Publish the job before the process can run: a cancellation arriving
	// from here on must terminate the job, not fall back to taskkill.
	if job != nil {
		outcome.mu.Lock()
		outcome.platform = job
		outcome.mu.Unlock()
	}
	// A forced shutdown may terminate the job while the process is still
	// suspended; resuming a terminated process then simply fails.
	if resumeErr := resumeWindowsProcess(process); resumeErr != nil {
		if job != nil {
			_ = job.terminate()
		} else {
			_ = syscall.TerminateProcess(process, 1)
		}
		outcome.mu.Lock()
		outcome.cleanupDone = true
		activeProcesses.remove(outcome)
		outcome.mu.Unlock()
		if job != nil {
			job.close()
		} else {
			_ = syscall.CloseHandle(process)
		}
		_ = cmd.Wait()
		return resumeErr
	}
	if jobErr != nil {
		// Job Objects unavailable: fall back to taskkill-based cleanup.
		_ = syscall.CloseHandle(process)
		err := cmd.Wait()
		activeProcesses.remove(outcome)
		cleanupProcessGraceWithOutcome(cmd, grace, outcome)
		return err
	}
	defer job.close()
	outcome.mu.Lock()
	outcome.platform = job
	outcome.mu.Unlock()
	waitErr := job.waitLeader()
	exitTime := time.Now()
	var ctxErr, parentErr error
	if ctx != nil {
		ctxErr = ctx.Err()
	}
	if parentCtx != nil {
		parentErr = parentCtx.Err()
	}
	outcome.mu.Lock()
	outcome.leaderExitTime = exitTime
	outcome.leaderCtxErr = ctxErr
	outcome.leaderParentErr = parentErr
	if waitErr == nil {
		_ = job.terminate()
	}
	outcome.cleanupDone = true
	activeProcesses.remove(outcome)
	outcome.mu.Unlock()
	return cmd.Wait()
}

func outputWithCleanup(ctx context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) ([]byte, error) {
	var stdout bytes.Buffer
	stderr := &boundedStderr{limit: 32 << 10}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	err := runCmdWithCleanup(ctx, ctx, cmd, grace, outcome)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitErr.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}

func combinedOutputWithCleanup(ctx context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) ([]byte, error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := runCmdWithCleanup(ctx, ctx, cmd, grace, outcome)
	return out.Bytes(), err
}

func cleanupProcess(cmd *exec.Cmd) {
	cleanupProcessGrace(cmd, 0)
}

func cleanupProcessGrace(cmd *exec.Cmd, grace time.Duration) {
	cleanupProcessGraceWithOutcome(cmd, grace, nil)
}

func cleanupProcessGraceWithOutcome(cmd *exec.Cmd, _ time.Duration, _ *killGraceOutcome) {
	if cmd == nil || cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	_ = killWindowsProcessTree(cmd.Process)
}

// checkProcessEnumeration is a no-op on Windows: descendants are tracked with
// a Job Object instead of process-group enumeration.
func checkProcessEnumeration() error { return nil }

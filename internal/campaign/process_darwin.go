//go:build darwin

package campaign

import (
	"errors"
	"syscall"
	"time"
	"unsafe"
)

const (
	darwinPPID         = 1
	darwinWNOHANG      = 0x00000001
	darwinWEXITED      = 0x00000004
	darwinWNOWAIT      = 0x00000020
	darwinCTLKern      = 1
	darwinKernProc     = 14
	darwinKernProcPID  = 1
	darwinKernProcPGRP = 2
	darwinCLDExited    = 1
	darwinCLDKilled    = 2
	darwinCLDDumped    = 3
)

// darwinSiginfo mirrors the leading fields of the macOS siginfo_t; the
// buffer handed to waitid is larger than the full struct (104 bytes).
type darwinSiginfo struct {
	signo int32
	errno int32
	code  int32
	pid   int32
	_     [28]uint32
}

// darwinChildTerminated reports whether a waitid result describes a
// terminated child. macOS waitid(WEXITED) also returns stopped and continued
// children (CLD_STOPPED/CLD_CONTINUED), which must not be treated as exits.
func darwinChildTerminated(info *darwinSiginfo, pid int) bool {
	if info.pid != int32(pid) {
		return false
	}
	switch info.code {
	case darwinCLDExited, darwinCLDKilled, darwinCLDDumped:
		return true
	}
	return false
}

func darwinWaitidNoReap(pid int, options uintptr, info *darwinSiginfo) syscall.Errno {
	for {
		*info = darwinSiginfo{}
		_, _, errno := syscall.Syscall6(
			syscall.SYS_WAITID,
			darwinPPID,
			uintptr(pid),
			uintptr(unsafe.Pointer(info)),
			options,
			0,
			0,
		)
		if errno != syscall.EINTR {
			return errno
		}
	}
}

// waitForLeaderNoReap blocks until child pid exits, leaving it as an unreaped
// zombie (WNOWAIT) so the kernel cannot recycle its PID or PGID before cleanup.
func waitForLeaderNoReap(pid int) error {
	if pid <= 1 {
		return nil
	}
	var info darwinSiginfo
	for {
		if errno := darwinWaitidNoReap(pid, darwinWEXITED|darwinWNOWAIT, &info); errno != 0 {
			return errno
		}
		if darwinChildTerminated(&info, pid) {
			return nil
		}
		// A stopped/continued state stays pending under WNOWAIT, so the
		// blocking waitid would return immediately again; poll instead.
		time.Sleep(10 * time.Millisecond)
	}
}

func isLeaderExitedNoReap(pid int) bool {
	if pid <= 1 {
		return true
	}
	var info darwinSiginfo
	if errno := darwinWaitidNoReap(pid, darwinWEXITED|darwinWNOWAIT|darwinWNOHANG, &info); errno != 0 {
		return errors.Is(errno, syscall.ECHILD)
	}
	return darwinChildTerminated(&info, pid)
}

func sysctlKernProcSize(kind, arg int32) (uintptr, bool) {
	mib := [4]int32{darwinCTLKern, darwinKernProc, kind, arg}
	var size uintptr
	_, _, errno := syscall.Syscall6(
		syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])),
		4,
		0,
		uintptr(unsafe.Pointer(&size)),
		0,
		0,
	)
	if errno != 0 {
		return 0, false
	}
	return size, true
}

// processGroupHasNonLeader reports whether PGID == pid contains any process
// besides the leader itself (which may still be an unreaped zombie), and
// whether the query succeeded.
func processGroupHasNonLeader(pid int) (hasNonLeader bool, known bool) {
	if pid <= 1 {
		return false, true
	}
	pgrpSize, ok := sysctlKernProcSize(darwinKernProcPGRP, int32(pid))
	if !ok {
		return false, false
	}
	if pgrpSize == 0 {
		return false, true
	}
	singleSize, ok := sysctlKernProcSize(darwinKernProcPID, int32(pid))
	if !ok {
		return false, false
	}
	if singleSize == 0 {
		// Leader entry not found while PGID still has entries -> non-leader members exist.
		return true, true
	}
	return pgrpSize > singleSize, true
}

// checkProcessEnumeration reports whether process-group membership can be
// enumerated via sysctl(KERN_PROC_PGRP).
func checkProcessEnumeration() error {
	if _, known := processGroupHasNonLeader(syscall.Getpid()); !known {
		return errors.New("sysctl(KERN_PROC_PGRP) failed; kill-grace falls back to immediate SIGKILL after the leader exits")
	}
	return nil
}

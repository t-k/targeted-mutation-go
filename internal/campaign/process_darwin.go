//go:build darwin

package campaign

import (
	"errors"
	"syscall"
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
)

// waitForLeaderNoReap blocks until child pid exits, leaving it as an unreaped
// zombie (WNOWAIT) so the kernel cannot recycle its PID or PGID before cleanup.
func waitForLeaderNoReap(pid int) error {
	if pid <= 1 {
		return nil
	}
	var siginfo [16]uint64
	for {
		_, _, errno := syscall.Syscall6(
			syscall.SYS_WAITID,
			darwinPPID,
			uintptr(pid),
			uintptr(unsafe.Pointer(&siginfo[0])),
			darwinWEXITED|darwinWNOWAIT,
			0,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func isLeaderExitedNoReap(pid int) bool {
	if pid <= 1 {
		return true
	}
	var siginfo [16]uint64
	for {
		_, _, errno := syscall.Syscall6(
			syscall.SYS_WAITID,
			darwinPPID,
			uintptr(pid),
			uintptr(unsafe.Pointer(&siginfo[0])),
			darwinWEXITED|darwinWNOWAIT|darwinWNOHANG,
			0,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errors.Is(errno, syscall.ECHILD)
		}
		for _, word := range siginfo {
			if word != 0 {
				return true
			}
		}
		return false
	}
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

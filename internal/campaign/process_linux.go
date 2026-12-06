//go:build linux

package campaign

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"syscall"
	"unsafe"
)

const (
	linuxPPID    = 1
	linuxWNOHANG = 0x00000001
	linuxWEXITED = 0x00000004
	linuxWNOWAIT = 0x01000000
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
			linuxPPID,
			uintptr(pid),
			uintptr(unsafe.Pointer(&siginfo[0])),
			linuxWEXITED|linuxWNOWAIT,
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
			linuxPPID,
			uintptr(pid),
			uintptr(unsafe.Pointer(&siginfo[0])),
			linuxWEXITED|linuxWNOWAIT|linuxWNOHANG,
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

// processGroupHasNonLeader reports whether PGID == pid contains any living
// (non-zombie) process besides the leader itself, and whether /proc could be
// enumerated.
func processGroupHasNonLeader(pid int) (hasNonLeader bool, known bool) {
	if pid <= 1 {
		return false, true
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	hadUnknown := false
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		otherPID, err := strconv.Atoi(entry.Name())
		if err != nil || otherPID <= 1 || otherPID == pid {
			continue
		}
		data, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				hadUnknown = true
			}
			continue
		}
		closeIdx := bytes.LastIndexByte(data, ')')
		if closeIdx < 0 || closeIdx+2 >= len(data) {
			continue
		}
		fields := bytes.Fields(data[closeIdx+2:])
		// fields[0]=state, fields[1]=ppid, fields[2]=pgrp
		if len(fields) < 3 {
			continue
		}
		if len(fields[0]) > 0 && fields[0][0] == 'Z' {
			continue
		}
		pgrp, err := strconv.Atoi(string(fields[2]))
		if err == nil && pgrp == pid {
			return true, true
		}
	}
	return false, !hadUnknown
}

// checkProcessEnumeration reports whether process-group membership can be
// enumerated through /proc. With hidepid=1/2 (or a restricted container /proc)
// it cannot, and kill-grace cleanup falls back to an immediate SIGKILL.
func checkProcessEnumeration() error {
	if _, known := processGroupHasNonLeader(os.Getpid()); !known {
		return errors.New("/proc does not expose other processes (hidepid or restricted /proc); kill-grace falls back to immediate SIGKILL after the leader exits")
	}
	return nil
}

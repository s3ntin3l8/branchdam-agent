//go:build windows

package uiproc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsWaitTimeoutMs = 5000

// List returns running processes on Windows with their executable paths via
// QueryFullProcessImageName.
func List() ([]Process, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("create process snapshot: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return nil, fmt.Errorf("enumerate processes: %w", err)
	}

	selfPID := uint32(os.Getpid())
	var procs []Process
	for {
		pid := entry.ProcessID
		if pid != 0 && pid != selfPID {
			if execPath, ok := queryProcessPath(pid); ok {
				procs = append(procs, Process{PID: int(pid), ExecPath: execPath})
			}
		}
		if err := windows.Process32Next(snap, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return nil, fmt.Errorf("iterate processes: %w", err)
		}
	}
	return procs, nil
}

func queryProcessPath(pid uint32) (string, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "", false
	}
	return windows.UTF16ToString(buf[:size]), true
}

// StopAndWait terminates pid and waits for its process handle to be signaled
// (ensuring the OS has closed its SingleInstanceLock before returning).
func StopAndWait(ctx context.Context, pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		return fmt.Errorf("open pid %d: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	if err := windows.TerminateProcess(h, 0); err != nil {
		// If the process already exited, WaitForSingleObject below will
		// confirm it immediately.
		if event, werr := windows.WaitForSingleObject(h, 0); werr == nil && event == windows.WAIT_OBJECT_0 {
			return nil
		}
		return fmt.Errorf("terminate pid %d: %w", pid, err)
	}

	deadline := time.Now().Add(windowsWaitTimeoutMs * time.Millisecond)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return fmt.Errorf("pid %d did not exit within %dms", pid, windowsWaitTimeoutMs)
		}
		stepMs := uint32(min(rem.Milliseconds(), 100))
		if stepMs == 0 {
			stepMs = 1
		}
		event, err := windows.WaitForSingleObject(h, stepMs)
		if err != nil {
			return fmt.Errorf("wait pid %d: %w", pid, err)
		}
		if event == windows.WAIT_OBJECT_0 {
			return nil
		}
		if event != uint32(windows.WAIT_TIMEOUT) {
			return fmt.Errorf("wait pid %d returned unexpected status %d", pid, event)
		}
	}
}

//go:build darwin

package uiproc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	darwinTermTimeout    = 5 * time.Second
	darwinKillTimeout    = 2 * time.Second
	darwinPollStep       = 50 * time.Millisecond
	darwinProcStatZombie = int8(5) // SZOMB in macOS <sys/proc.h>
)

// List returns running processes on macOS with their launch-time executable
// paths from kern.procargs2 (which remains intact even if the binary was
// renamed or unlinked by a subsequent self-update).
func List() ([]Process, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("sysctl kern.proc.all: %w", err)
	}
	selfPID := os.Getpid()
	procs := make([]Process, 0, len(kps))
	for _, kp := range kps {
		pid := int(kp.Proc.P_pid)
		if pid <= 0 || pid == selfPID || kp.Proc.P_stat == darwinProcStatZombie {
			continue
		}
		raw, err := unix.SysctlRaw("kern.procargs2", pid)
		if err != nil {
			// EPERM/EINVAL/ESRCH are normal for other users' or exiting processes.
			continue
		}
		execPath, ok := parseProcArgs2ExecPath(raw)
		if !ok {
			continue
		}
		procs = append(procs, Process{PID: pid, ExecPath: execPath})
	}
	return procs, nil
}

// StopAndWait sends SIGTERM to pid and waits for it to exit, escalating to
// SIGKILL if it does not exit within darwinTermTimeout.
func StopAndWait(ctx context.Context, pid int) error {
	if err := unix.Kill(pid, unix.SIGTERM); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		return fmt.Errorf("signal SIGTERM pid %d: %w", pid, err)
	}
	if waitExitedDarwin(ctx, pid, darwinTermTimeout) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := unix.Kill(pid, unix.SIGKILL); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		return fmt.Errorf("signal SIGKILL pid %d: %w", pid, err)
	}
	if waitExitedDarwin(ctx, pid, darwinKillTimeout) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("pid %d did not exit after SIGTERM and SIGKILL", pid)
}

func waitExitedDarwin(ctx context.Context, pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if isDarwinProcessGone(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(darwinPollStep):
		}
	}
}

// isDarwinProcessGone reports whether pid has exited, including zombies whose
// parent tray (e.g. a second config instance) has not Wait()ed on them.
func isDarwinProcessGone(pid int) bool {
	if err := unix.Kill(pid, 0); errors.Is(err, unix.ESRCH) {
		return true
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return errors.Is(err, unix.ESRCH)
	}
	return kp.Proc.P_stat == darwinProcStatZombie
}

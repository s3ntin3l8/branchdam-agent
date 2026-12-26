package tray

// updatePhaseOwnsBinary reports phases during which an apply has acquired
// the idle gate and may be mutating the installed files. A read-only check is
// intentionally excluded: rollback remains safe and accurately labelled
// while GitHub metadata is being queried.
func updatePhaseOwnsBinary(phase string) bool {
	switch phase {
	case UpdatePhaseDownloading, UpdatePhaseVerifying, UpdatePhaseRestarting, UpdatePhaseRollingBack:
		return true
	default:
		return false
	}
}

func trayQuitBlocked(status UpdateStatus, trayApplying, rollingBack, gateHeld bool) bool {
	return trayApplying || rollingBack || gateHeld || updatePhaseOwnsBinary(status.Phase)
}

// quitWaitTitle is the Quit item's title while Quit is deferred. A prune, a
// self-update or a rollback can hold it up with no import running.
func quitWaitTitle(ingesting bool) string {
	if ingesting {
		return "Quitting after this import..."
	}
	return "Quitting after this operation..."
}

// windowApplyRestartOutcome converts a completed native-window apply or
// rollback into the same restart request the tray menu's apply and
// rollback handlers return. Kept pure so
// the platform-tagged systray loop can use it without making the decision
// depend on detector callback goroutines or desktop APIs.
func windowApplyRestartOutcome(status UpdateStatus, trayApplying, rollingBack bool) (Outcome, bool) {
	if status.Phase != UpdatePhaseRestarting || trayApplying || rollingBack {
		return Outcome{}, false
	}
	return Outcome{RestartRequested: true, AppliedVersion: status.Applied, RolledBack: status.RolledBack}, true
}

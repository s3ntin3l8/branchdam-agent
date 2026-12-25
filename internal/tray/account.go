package tray

import "log/slog"

// AccountDisabledMessage is what the tray shows while branchDAM refuses this
// device because the person who paired it is disabled. Re-pairing does not
// help; the device works again as soon as they are re-enabled.
const AccountDisabledMessage = "Your branchDAM account is disabled. Ask an admin to re-enable it."

// accountDisabledError is a ProbeResult's Err for a disabled account: the
// window shows it as it reads, not as an HTTP status.
type accountDisabledError struct{}

func (accountDisabledError) Error() string { return AccountDisabledMessage }

// noteAccountState records what a drain pass or a server probe learned about
// the device owner's account. accepted means the server took the API key; an
// answer that is neither (unreachable, some other error) leaves the state as
// it was. Only a change is logged, so a long suspension does not fill the log.
func (r *Runner) noteAccountState(disabled, accepted bool) {
	switch {
	case disabled:
		if !r.accountDisabled.Swap(true) {
			slog.Warn("tray: the device owner's branchDAM account is disabled; queued work is held until an admin re-enables it")
		}
	case accepted:
		if r.accountDisabled.Swap(false) {
			slog.Info("tray: the server accepts this device again")
		}
	}
}

// accountNotice is Status().AccountNotice.
func (r *Runner) accountNotice() string {
	if r.accountDisabled.Load() {
		return AccountDisabledMessage
	}
	return ""
}

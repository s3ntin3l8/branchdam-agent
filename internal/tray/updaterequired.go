package tray

import (
	"log/slog"

	"github.com/Masterminds/semver/v3"
)

// versionCheck is what SetVersionCheck wires: this build's version and the
// minimum the server's last handshake asked for.
type versionCheck struct {
	clientVersion string
	minimum       func() string
}

// SetVersionCheck wires (or, with a nil minimum, clears) the comparison
// behind Status().UpdateRequired. minimum returns the minClientVersion of the
// server's last handshake; it must be cheap, as every Status call reads it.
func (r *Runner) SetVersionCheck(clientVersion string, minimum func() string) {
	if minimum == nil {
		r.versionCheck.Store(nil)
		return
	}
	r.versionCheck.Store(&versionCheck{clientVersion: clientVersion, minimum: minimum})
}

// updateRequiredNotice is Status().UpdateRequired: set while this build is
// older than the server's minimum, and logged the first time in a run. A
// version that is not semver on either side (a "dev" build, no minimum) says
// nothing. Nothing else is held back: the server does not refuse the client.
func (r *Runner) updateRequiredNotice() string {
	c := r.versionCheck.Load()
	if c == nil {
		return ""
	}
	minimum, err := semver.NewVersion(c.minimum())
	if err != nil {
		return ""
	}
	current, err := semver.NewVersion(c.clientVersion)
	if err != nil || !current.LessThan(minimum) {
		return ""
	}
	notice := "Update required: server needs v" + minimum.String()
	if !r.updateRequiredLogged.Swap(true) {
		slog.Warn("tray: "+notice, "version", c.clientVersion)
	}
	return notice
}

//go:build !darwin && !windows

package uiproc

import "context"

// List is a no-op on platforms without a supported tray UI.
func List() ([]Process, error) {
	return nil, nil
}

// StopAndWait is a no-op on platforms without a supported tray UI.
func StopAndWait(context.Context, int) error {
	return nil
}

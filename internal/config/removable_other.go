//go:build !windows

package config

// removableDrive is Windows-only: elsewhere cards mount under
// ingest.cardRoots folders.
func removableDrive(string) bool { return false }

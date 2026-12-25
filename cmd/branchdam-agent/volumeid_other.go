//go:build !windows

package main

import "context"

// windowsVolumeInfo is only implemented on Windows.
func windowsVolumeInfo(context.Context, string) (label, id string) { return "", "" }

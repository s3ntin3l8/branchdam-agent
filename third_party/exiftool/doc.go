// Package exiftoolpin holds the checks that keep the pinned ExifTool
// (VERSION, SHA256SUMS), the notices that name it and the fetch script
// consistent. Its only code is in tests; this file exists so the package
// can be named explicitly by `go build` (make build-darwin lists packages).
package exiftoolpin

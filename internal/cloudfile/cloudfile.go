// Package cloudfile tells whether a file in a cloud folder is online-only, so
// that a caller can leave it closed: reading it would download it.
//
// OnlineOnly looks only at what a stat returned and never opens the file. A
// provider that does not set these flags is not detected.
package cloudfile

// macOS: the SF_DATALESS flag of stat(2).
const sfDataless = 0x40000000

// Windows file attributes.
const (
	attrOffline            = 0x1000
	attrRecallOnOpen       = 0x40000
	attrRecallOnDataAccess = 0x400000
)

func datalessFlags(flags uint32) bool { return flags&sfDataless != 0 }

func recallAttributes(attrs uint32) bool {
	return attrs&(attrOffline|attrRecallOnOpen|attrRecallOnDataAccess) != 0
}

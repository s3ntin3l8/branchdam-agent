package resolve

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"unicode/utf16"
)

// A render job's FieldsBlob is a Qt QDataStream map, big-endian: a uint32
// version, a uint32 entry count, then per entry a string key, a uint32 type, a
// one-byte null flag and the value.
const (
	fieldsBlobVersion = 1

	qtBool      = 1
	qtInt       = 2
	qtUInt      = 3
	qtLongLong  = 4
	qtULongLong = 5
	qtDouble    = 6
	qtString    = 10
	qtByteArray = 12

	qtNullLength = 0xffffffff
)

var errBlobTruncated = errors.New("resolve: render job fields are truncated")

// renderFields are the entries of a FieldsBlob this package needs.
type renderFields struct {
	path        string // RenderFilePath, the full output path
	startedUnix int64  // StartRecordingTime
}

type blobReader struct{ b []byte }

func (r *blobReader) take(n uint64) ([]byte, error) {
	if n > uint64(len(r.b)) {
		return nil, errBlobTruncated
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out, nil
}

func (r *blobReader) uint32() (uint32, error) {
	b, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

// bytes reads a length-prefixed byte array; a null one is empty.
func (r *blobReader) bytes() ([]byte, error) {
	n, err := r.uint32()
	if err != nil || n == qtNullLength {
		return nil, err
	}
	return r.take(uint64(n))
}

// string reads a length-prefixed UTF-16BE string.
func (r *blobReader) string() (string, error) {
	b, err := r.bytes()
	if err != nil {
		return "", err
	}
	if len(b)%2 != 0 {
		return "", errors.New("resolve: render job string has an odd length")
	}
	units := make([]uint16, len(b)/2)
	for i := range units {
		units[i] = binary.BigEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(units)), nil
}

// parseFieldsBlob reads RenderFilePath and StartRecordingTime out of b. It
// stops at a type it does not know, whose length it cannot tell, and fails
// unless both were read by then.
func parseFieldsBlob(b []byte) (renderFields, error) {
	var out renderFields
	r := &blobReader{b: b}
	version, err := r.uint32()
	if err != nil {
		return renderFields{}, err
	}
	if version != fieldsBlobVersion {
		return renderFields{}, fmt.Errorf("resolve: unknown render job fields version %d", version)
	}
	count, err := r.uint32()
	if err != nil {
		return renderFields{}, err
	}
entries:
	for range count {
		key, err := r.string()
		if err != nil {
			return renderFields{}, err
		}
		typ, err := r.uint32()
		if err != nil {
			return renderFields{}, err
		}
		if _, err := r.take(1); err != nil { // null flag; a value follows either way
			return renderFields{}, err
		}
		var size uint64
		switch typ {
		case qtBool:
			size = 1
		case qtInt, qtUInt:
			size = 4
		case qtLongLong, qtULongLong, qtDouble:
			size = 8
		case qtString:
			s, err := r.string()
			if err != nil {
				return renderFields{}, err
			}
			if key == "RenderFilePath" {
				out.path = s
			}
			continue
		case qtByteArray:
			if _, err := r.bytes(); err != nil {
				return renderFields{}, err
			}
			continue
		default:
			break entries
		}
		v, err := r.take(size)
		if err != nil {
			return renderFields{}, err
		}
		if key == "StartRecordingTime" {
			out.startedUnix = unixSeconds(typ, v)
		}
	}
	if out.path == "" || out.startedUnix <= 0 {
		return renderFields{}, errors.New("resolve: render job fields lack RenderFilePath or StartRecordingTime")
	}
	return out, nil
}

// unixSeconds reads a numeric value of type typ; 0 when it is not a time.
func unixSeconds(typ uint32, v []byte) int64 {
	switch typ {
	case qtInt:
		return int64(int32(binary.BigEndian.Uint32(v)))
	case qtUInt:
		return int64(binary.BigEndian.Uint32(v))
	case qtLongLong, qtULongLong:
		return int64(binary.BigEndian.Uint64(v)) // an overflow is negative, so refused
	case qtDouble:
		f := math.Float64frombits(binary.BigEndian.Uint64(v))
		if f > 0 && f < math.MaxInt64 {
			return int64(f)
		}
	}
	return 0
}

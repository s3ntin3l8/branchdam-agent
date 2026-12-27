package resolve

import (
	"encoding/binary"
	"math"
	"testing"
	"unicode/utf16"
)

func qtStringBytes(s string) []byte {
	units := utf16.Encode([]rune(s))
	b := binary.BigEndian.AppendUint32(nil, uint32(2*len(units)))
	for _, u := range units {
		b = binary.BigEndian.AppendUint16(b, u)
	}
	return b
}

type qtEntry struct {
	key   string
	typ   uint32
	value []byte
}

func qtMap(entries ...qtEntry) []byte {
	b := binary.BigEndian.AppendUint32(nil, fieldsBlobVersion)
	b = binary.BigEndian.AppendUint32(b, uint32(len(entries)))
	for _, e := range entries {
		b = append(b, qtStringBytes(e.key)...)
		b = binary.BigEndian.AppendUint32(b, e.typ)
		b = append(b, 0)
		b = append(b, e.value...)
	}
	return b
}

func renderBlob(path string, started int64) []byte {
	return qtMap(
		qtEntry{"RenderFilePath", qtString, qtStringBytes(path)},
		qtEntry{"StartRecordingTime", qtLongLong, binary.BigEndian.AppendUint64(nil, uint64(started))},
	)
}

func TestParseFieldsBlob(t *testing.T) {
	path := qtEntry{"RenderFilePath", qtString, qtStringBytes(`D:\Renders\Ünï 🎬.mp4`)}
	start := func(typ uint32, v []byte) qtEntry { return qtEntry{"StartRecordingTime", typ, v} }
	u32 := binary.BigEndian.AppendUint32(nil, 1760616000)
	others := []qtEntry{
		{"a", qtBool, []byte{1}},
		{"b", qtInt, u32},
		{"c", qtULongLong, make([]byte, 8)},
		{"d", qtByteArray, append(binary.BigEndian.AppendUint32(nil, 3), 1, 2, 3)},
		{"e", qtByteArray, binary.BigEndian.AppendUint32(nil, qtNullLength)},
		{"f", qtString, binary.BigEndian.AppendUint32(nil, qtNullLength)},
	}
	unknown := qtEntry{"z", 99, []byte("anything")}
	for name, blob := range map[string][]byte{
		"int":                qtMap(append(others, path, start(qtInt, u32))...),
		"uint":               qtMap(path, start(qtUInt, u32)),
		"longlong":           qtMap(path, start(qtLongLong, binary.BigEndian.AppendUint64(nil, 1760616000))),
		"double":             qtMap(path, start(qtDouble, binary.BigEndian.AppendUint64(nil, math.Float64bits(1760616000.7)))),
		"unknown type after": qtMap(path, start(qtInt, u32), unknown),
	} {
		got, err := parseFieldsBlob(blob)
		if err != nil || got != (renderFields{path: `D:\Renders\Ünï 🎬.mp4`, startedUnix: 1760616000}) {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}

	good := renderBlob("/r/film.mp4", 5)
	for i := range good {
		if _, err := parseFieldsBlob(good[:i]); err == nil {
			t.Errorf("truncated to %d bytes: no error", i)
		}
	}
	badVersion := qtMap(path, start(qtInt, u32))
	badVersion[3] = 2
	for name, blob := range map[string][]byte{
		"version":             badVersion,
		"unknown type before": qtMap(unknown, path, start(qtInt, u32)),
		"no path":             qtMap(start(qtInt, u32)),
		"no start":            qtMap(path),
		"start is a bool":     qtMap(path, start(qtBool, []byte{1})),
		"odd string":          qtMap(qtEntry{"RenderFilePath", qtString, append(binary.BigEndian.AppendUint32(nil, 1), 'a')}),
		"huge length":         qtMap(qtEntry{"RenderFilePath", qtString, binary.BigEndian.AppendUint32(nil, qtNullLength-1)}),
	} {
		if got, err := parseFieldsBlob(blob); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
}

func FuzzParseFieldsBlob(f *testing.F) {
	f.Add(renderBlob("/r/film.mp4", 1760616000))
	f.Add(qtMap(qtEntry{"a", qtByteArray, binary.BigEndian.AppendUint32(nil, qtNullLength)}))
	f.Add([]byte{0, 0, 0, 1, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte(nil))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := parseFieldsBlob(b)
		if err == nil && (got.path == "" || got.startedUnix <= 0) {
			t.Errorf("accepted incomplete fields %+v", got)
		}
	})
}

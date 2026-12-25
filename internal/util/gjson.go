package util

import (
	"unsafe"

	gjson "github.com/MoeForge/moego/ojson"
)

// GetGJSONBytesNoCopy returns a GJSON result that may reference data directly.
// Callers must not retain the result or mutate data while using it.
func GetGJSONBytesNoCopy(data []byte, path string) gjson.Result {
	if len(data) == 0 {
		return gjson.Result{}
	}
	return gjson.GetBytesNoCopy(data, path)
}

// ParseGJSONBytesNoCopy parses data into a GJSON result that references data
// directly. gjson.ParseBytes copies the whole document, which is prohibitive
// for multi-megabyte payloads. Callers must not retain the result or mutate
// data while using it.
func ParseGJSONBytesNoCopy(data []byte) gjson.Result {
	if len(data) == 0 {
		return gjson.Result{}
	}
	return gjson.Parse(unsafe.String(unsafe.SliceData(data), len(data)))
}

// GetJSONDocShared is doc.Get for a large object or array that several passes
// read in turn. After an edit inside such a value, every doc.Get of it builds
// the whole text again. This stores the built text back in doc, so later reads
// share it until the next edit inside the value. A valid JSON document does not
// change. The result stays valid after later edits, because Doc never writes to
// text it has handed out.
func GetJSONDocShared(doc *gjson.Doc, path string) gjson.Result {
	result := doc.Get(path)
	// A value that runs to the end of the document is unterminated JSON, which
	// SetRaw would repair instead of keeping byte for byte.
	if result.Type == gjson.JSON && result.Index+len(result.Raw) < doc.Len() {
		_ = doc.SetRaw(path, result.Raw)
	}
	return result
}

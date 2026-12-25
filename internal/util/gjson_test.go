package util

import (
	"testing"
	"unsafe"

	gjson "github.com/MoeForge/moego/ojson"
)

func TestGetGJSONBytesNoCopy(t *testing.T) {
	input := []byte(`{"request":{"contents":[{"role":"user"}]}}`)
	contents := GetGJSONBytesNoCopy(input, "request.contents")
	if !contents.IsArray() || contents.Get("0.role").String() != "user" {
		t.Fatalf("request.contents = %s, want user content array", contents.Raw)
	}
}

func TestGetGJSONBytesNoCopyEmptyInput(t *testing.T) {
	if result := GetGJSONBytesNoCopy(nil, "contents"); result.Exists() {
		t.Fatalf("empty input result = %s, want missing", result.Raw)
	}
}

func TestParseGJSONBytesNoCopy(t *testing.T) {
	input := []byte(`{"request":{"contents":[{"role":"user"}]}}`)
	root := ParseGJSONBytesNoCopy(input)
	if !root.IsObject() || root.Get("request.contents.0.role").String() != "user" {
		t.Fatalf("parsed root = %s, want user content array", root.Raw)
	}
}

func TestParseGJSONBytesNoCopyReferencesInput(t *testing.T) {
	input := []byte(`{"contents":[{"role":"user"}]}`)
	root := ParseGJSONBytesNoCopy(input)
	if len(root.Raw) != len(input) {
		t.Fatalf("raw length = %d, want %d", len(root.Raw), len(input))
	}
	if unsafe.StringData(root.Raw) != unsafe.SliceData(input) {
		t.Fatal("parsed result copied the input instead of referencing it")
	}
}

func TestParseGJSONBytesNoCopyEmptyInput(t *testing.T) {
	if result := ParseGJSONBytesNoCopy(nil); result.Exists() {
		t.Fatalf("empty input result = %s, want missing", result.Raw)
	}
}

func TestGetJSONDocSharedKeepsDocumentAndSharesText(t *testing.T) {
	const input = ` { "messages" : [ {"role":"user"} , {"role":"assistant"} ] , "model" : "m" } `
	edit := func() *gjson.Doc {
		doc := gjson.NewDocString(input)
		for _, path := range []string{"messages.0.content", "messages.1.content"} {
			if errSet := doc.Set(path, "text"); errSet != nil {
				t.Fatal(errSet)
			}
		}
		return doc
	}
	doc := edit()
	shared := GetJSONDocShared(doc, "messages")
	if got, want := doc.String(), edit().String(); got != want {
		t.Fatalf("document changed:\n got %s\nwant %s", got, want)
	}
	if again := doc.Get("messages"); unsafe.StringData(again.Raw) != unsafe.StringData(shared.Raw) {
		t.Fatal("second read built the edited value again")
	}
	if errSet := doc.Set("messages.0.role", "system"); errSet != nil {
		t.Fatal(errSet)
	}
	if got := shared.Get("0.role").String(); got != "user" {
		t.Fatalf("later edit reached the earlier result: role = %q", got)
	}

	const unterminated = `{"model":"m","messages":[[1]`
	doc = gjson.NewDocString(unterminated)
	GetJSONDocShared(doc, "messages")
	if got := doc.String(); got != unterminated {
		t.Fatalf("unterminated document changed to %s", got)
	}
}

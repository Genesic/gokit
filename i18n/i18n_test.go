package i18n

import (
	"strings"
	"testing"
	"testing/fstest"
)

// Two languages may not claim one tag: Match could not tell them apart.
func TestLoadSharedTag(t *testing.T) {
	fsys := fstest.MapFS{"a.json": {Data: []byte(`{}`)}, "b.json": {Data: []byte(`{}`)}}
	_, err := Load(fsys, ".", Lang{Code: "a", Aliases: []string{"x"}}, Lang{Code: "b", Aliases: []string{"X"}})
	if err == nil || !strings.Contains(err.Error(), `"X" is both a and b`) {
		t.Errorf("err = %v", err)
	}
}

package spawn

import (
	"bytes"
	"testing"
)

func TestReadFrameRejectsUnknownAndTrailingData(t *testing.T) {
	for _, body := range []string{`{"Blocks":[],"Grant":"new"}`, `{"Blocks":[]} {}`} {
		var frame bytes.Buffer
		if err := writeBody(&frame, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := readFrame(&frame, new(result)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}

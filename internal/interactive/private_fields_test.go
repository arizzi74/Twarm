package interactive

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestBrowserPrivateFieldMasking(t *testing.T) {
	var a, b privateFields
	form := json.RawMessage(`{"fields":[{"type":"textbox","value":"sample"},{"type":"textbox","value":"sample-extended"},{"type":"textbox","value":"quote\"<&Ω"}]}`)
	if !a.add(form) || !a.add(form) || len(a) != 4 {
		t.Fatal("expected unique literal and escaped values")
	}
	raw := json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"sample-extended sample quote\"\u003c\u0026Ω quote\\\"<&Ω"},{"type":"image","data":"YWJj","mimeType":"image/png"}]}`)
	masked, err := a.filter(raw)
	if err != nil || !bytes.Contains(masked, []byte(`"text":"* * * *"`)) || !bytes.Contains(masked, []byte(`"isError":true`)) || !bytes.Contains(masked, []byte(`"data":"YWJj"`)) {
		t.Fatal("private form values, errors or images handled incorrectly")
	}
	if other, err := b.filter(raw); err != nil || !bytes.Equal(other, raw) {
		t.Fatal("one browser changed another browser's response")
	}
	if result, err := a.filter(json.RawMessage(`{"content":"sample"}`)); err == nil || result != nil {
		t.Fatal("malformed browser response was forwarded")
	}
	saved := a[0]
	a.clear()
	if len(a) != 0 || !bytes.Equal(saved, make([]byte, len(saved))) {
		t.Fatal("private values retained after cleanup")
	}
}

func TestBrowserPrivateFieldsRejectInvalidInput(t *testing.T) {
	var p privateFields
	for _, args := range []string{
		`{}`, `{"fields":[]}`, `{"fields":[{"type":"checkbox","value":"true"}]}`,
		`{"fields":[{"type":"textbox","value":"text"},{"type":"textbox","value":""}]}`,
		`{"fields":[{"type":"textbox","value":"` + strings.Repeat("x", 4097) + `"}]}`,
	} {
		if p.add(json.RawMessage(args)) || len(p) > 0 {
			t.Fatal("invalid fill was accepted or changed existing masks")
		}
	}
	if BrowserFill([]string{"/tmp/twarm-display-101/agent", "unexpected"}, strings.NewReader("")) == nil {
		t.Fatal("private form helper accepted command-line input")
	}
}

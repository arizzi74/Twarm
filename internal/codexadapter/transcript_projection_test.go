package codexadapter

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestTranscriptProjectionOnlyProjectsTurnItems(t *testing.T) {
	for _, raw := range []string{
		`{"id":1,"result":{"userAgent":"codex","codexHome":"/test"}}`,
		`{"id":2,"error":{"code":-32601,"message":"Unavailable"}}`,
		`{"method":"event","params":{"item":{"items":[{"id":"other"}]}}}`,
		`{"id":3,"result":{"data":[],"nextCursor":null}}`,
	} {
		got, err := projectTranscriptFrame(strings.NewReader(raw), func(json.RawMessage) (json.RawMessage, error) { t.Fatal("unexpected item"); return nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		var original, projected any
		_ = json.Unmarshal([]byte(raw), &original)
		_ = json.Unmarshal(got, &projected)
		a, _ := json.Marshal(original)
		b, _ := json.Marshal(projected)
		if !bytes.Equal(a, b) {
			t.Fatalf("unexpected envelope: %s", got)
		}
	}
	raw := `{"id":5,"result":{"nextCursor":"after","data":[{"id":"turn","items":[{"id":"a","result":{"items":[1]}},{"id":"b","output":"ignored"},{"id":"c"}]}]}}`
	count := 0
	result, err := projectTranscriptFrame(strings.NewReader(raw), func(item json.RawMessage) (json.RawMessage, error) {
		count++
		if count == 2 {
			return nil, nil
		}
		return item, nil
	})
	if err != nil || count != 3 || !bytes.Contains(result, []byte(`"id":"a"`)) || !bytes.Contains(result, []byte(`"id":"c"`)) || !bytes.Contains(result, []byte(`"nextCursor":"after"`)) || bytes.Contains(result, []byte("ignored")) {
		t.Fatalf("wrong projection %s: %v", result, err)
	}
}

func TestTranscriptProjectionRejectsAmbiguousAndIncompleteFrames(t *testing.T) {
	for _, raw := range []string{
		`{"id":5,"result":{"data":[{},{}]}}`,
		`{"id":5,"result":{"data":[{"items":[{"id":"x"}`,
		`{"id":5,"result":{"data":[{"items":[],"items":[]}]}}`,
		`{"id":5,"result":{"data":[{"items":{}}]}}`,
		`{"id":5,"result":{"data":[]},"result":{}}`,
		`{"id":5,"result":{"data":[]}} {"id":6}`,
	} {
		if _, err := projectTranscriptFrame(strings.NewReader(raw), func(item json.RawMessage) (json.RawMessage, error) { return item, nil }); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

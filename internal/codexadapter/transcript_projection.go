package codexadapter

import (
	"encoding/json"
	"errors"
	"io"
)

// Some versions advertise thread/items/list but return -32601. A single
// thread/turns/list reply can contain many images and command outputs. Only
// this private, read-only stream gets the larger aggregate input budget. A
// single item, the projected frame and all normal RPCs keep their old bounds.
const maxTranscriptSourceBytes = 256 << 20

// TranscriptProjection returns a replacement for one native item, or nil to
// omit it. No user-supplied method or native response is sent back to Codex.
type TranscriptProjection func(json.RawMessage) (json.RawMessage, error)

type transcriptDecoder struct {
	*json.Decoder
	source  *io.LimitedReader
	left    int
	project TranscriptProjection
}

// Keep JSON-RPC envelopes and errors intact. Descend only into the one-turn
// response shape. In particular a tool's nested "data" or "items" is opaque.
func projectTranscriptFrame(r io.Reader, project TranscriptProjection) ([]byte, error) {
	source := &io.LimitedReader{R: r, N: maxJSONRPCMessageBytes}
	d := transcriptDecoder{Decoder: json.NewDecoder(source), source: source, left: maxJSONRPCMessageBytes, project: project}
	result, err := d.object(0)
	if err != nil {
		return nil, err
	}
	d.source.N = maxJSONRPCMessageBytes
	if _, err := d.Token(); !errors.Is(err, io.EOF) || d.source.N == 0 || len(result) >= maxJSONRPCMessageBytes {
		return nil, ErrHistoryUnavailable
	}
	return result, nil
}

func (d *transcriptDecoder) expect(want json.Delim) error {
	got, err := d.Token()
	if err != nil || got != want {
		return ErrHistoryUnavailable
	}
	return nil
}

func (d *transcriptDecoder) object(level int) (json.RawMessage, error) {
	if err := d.expect('{'); err != nil {
		return nil, err
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || len(key) > 1024 || len(fields) >= 256 || fields[key] != nil {
			return nil, ErrHistoryUnavailable
		}
		var value json.RawMessage
		switch {
		case level == 0 && key == "result":
			value, err = d.object(1)
		case level == 1 && key == "data":
			value, err = d.array(false)
		case level == 2 && key == "items":
			value, err = d.array(true)
		default:
			err = d.Decode(&value)
			d.left -= len(value)
		}
		if err != nil {
			return nil, err
		}
		d.left -= len(key) + 4
		if d.left <= 0 {
			return nil, ErrHistoryUnavailable
		}
		fields[key] = value
	}
	if err := d.expect('}'); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

func (d *transcriptDecoder) array(items bool) (json.RawMessage, error) {
	if err := d.expect('['); err != nil {
		return nil, err
	}
	values := []json.RawMessage{}
	var raw json.RawMessage
	for count := 0; d.More(); count++ {
		if !items {
			if count != 0 {
				return nil, ErrHistoryUnavailable
			}
			turn, err := d.object(2)
			if err != nil {
				return nil, err
			}
			values = append(values, turn)
			continue
		}
		// Reset the input allowance per item. Decoder can buffer a prefix of
		// the following item, so also check the exact decoded size.
		d.source.N = maxJSONRPCMessageBytes
		if err := d.Decode(&raw); err != nil || len(raw) >= maxJSONRPCMessageBytes || count >= 100000 {
			return nil, ErrHistoryUnavailable
		}
		value, err := d.project(raw)
		if err != nil {
			return nil, err
		}
		if len(value) != 0 {
			d.left -= len(value) + 1
			if d.left <= 0 {
				return nil, ErrHistoryUnavailable
			}
			// The projector can return the input directly. Copy the small
			// retained slice so it neither aliases nor pins an image buffer.
			values = append(values, append(json.RawMessage(nil), value...))
		}
	}
	if err := d.expect(']'); err != nil {
		return nil, err
	}
	return json.Marshal(values)
}

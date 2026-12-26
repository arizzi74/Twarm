package interactive

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
)

// Playwright can repeat password fields in later snapshots, including after
// a partially successful form fill. Keep a bounded, per-display mask list in
// memory under the same lease as browser actions. Never persist these values.
type privateFields [][]byte

func (p *privateFields) add(args json.RawMessage) bool {
	var form struct {
		Fields []struct {
			Type, Value string
		}
	}
	if json.Unmarshal(args, &form) != nil || len(form.Fields) == 0 || len(form.Fields) > 32 {
		return false
	}
	values := slices.Clone(*p)
	for _, field := range form.Fields {
		if field.Type != "textbox" || field.Value == "" || len(field.Value) > 4096 {
			return false
		}
		// Snapshots can quote a value containing whitespace, quotes or slashes.
		quoted := strconv.Quote(field.Value)
		for _, v := range []string{field.Value, quoted[1 : len(quoted)-1]} {
			if slices.ContainsFunc(values, func(existing []byte) bool { return string(existing) == v }) {
				continue
			}
			if len(values) >= 64 {
				return false
			}
			values = append(values, []byte(v))
		}
	}
	// Match a complete value before any shorter prefix it may share.
	slices.SortFunc(values, func(a, b []byte) int { return len(b) - len(a) })
	*p = values
	return true
}

func (p privateFields) filter(raw json.RawMessage) (json.RawMessage, error) {
	if len(p) == 0 {
		return raw, nil
	}
	// Decode text before masking so JSON escapes do not hide a match.
	// Keep binary image data intact and never send an unparsed response.
	var reply struct {
		IsError bool `json:"isError,omitempty"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text,omitempty"`
			Data     string `json:"data,omitempty"`
			MimeType string `json:"mimeType,omitempty"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.Content == nil {
		return nil, errors.New("Cannot safely display the browser response.")
	}
	for i, item := range reply.Content {
		if item.Text == "" {
			continue
		}
		text := []byte(item.Text)
		for _, value := range p {
			text = bytes.ReplaceAll(text, value, []byte("*"))
		}
		reply.Content[i].Text = string(text)
	}
	return json.Marshal(reply)
}

func (p *privateFields) clear() {
	for _, value := range *p {
		clear(value)
	}
	*p = nil
}

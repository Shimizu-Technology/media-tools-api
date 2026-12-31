package textbench

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"unicode/utf8"
)

// All field names and scoring weight keys in the replay format use this
// spelling. Go's default decoder also accepts case variants of struct keys.
var replayKey = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Validate the original object members before decoding. A digest pins bytes,
// but a later member with the same name could otherwise erase a citation,
// price or review verdict before either inspection or scoring sees it.
func decodeReplay(raw []byte, dst any) error {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return errors.New("expected one valid UTF-8 JSON document")
	}
	tokens := json.NewDecoder(bytes.NewReader(raw))
	tokens.UseNumber()
	if err := checkReplayValue(tokens); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// Token unescapes names, so a Unicode escape cannot disguise a repeated key.
// Each sibling object has its own set of names, including objects in arrays.
func checkReplayValue(dec *json.Decoder) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return nil
	}
	var seen map[string]bool
	if token == json.Delim('{') {
		seen = make(map[string]bool)
	}
	for dec.More() {
		if seen != nil {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || !replayKey.MatchString(name) {
				return errors.New("expected a lowercase JSON field name")
			}
			if seen[name] {
				return errors.New("duplicate JSON field")
			}
			seen[name] = true
		}
		if err := checkReplayValue(dec); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

package zfs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Property values can hold any byte a user with the userprop (or
// mountpoint …) permission puts there, tab and newline included, so the
// tab-separated output of `zfs get -H` cannot be split safely as soon as
// it holds a value: a value with "\n<dataset>\t…" forges a line. Several
// values are therefore read as JSON (`zfs get -j -p`, OpenZFS 2.3+).
//
// Measured 2026-12-09, ZFS 2.4.4: -j ignores -o and prints every dataset
// as {"name","type","pool","createtxg","properties":{<prop>:{"value",
// "source":{"type","data"}}}}; with -p every value is a JSON string
// holding the parsable value (--json-int would turn numbers into JSON
// numbers, which is not needed here). A value that is not valid in the
// locale's character set (any non-ASCII byte under LC_ALL=C, invalid
// UTF-8 under C.UTF-8) ends the output in the middle of the string, with
// exit 0: the runner uses C.UTF-8, and a truncated output is an error.

// getJSON is the output of `zfs get -j`.
type getJSON struct {
	Name       string              `json:"name"`
	Properties map[string]propJSON `json:"properties"`
}

type propJSON struct {
	Value  json.RawMessage `json:"value"`
	Source struct {
		Type string `json:"type"`
		Data string `json:"data"`
	} `json:"source"`
}

// value returns a property value as zfs get -H -p prints it.
func (p propJSON) value() (string, error) {
	var s string
	if err := json.Unmarshal(p.Value, &s); err == nil {
		return s, nil
	}
	var n json.Number
	d := json.NewDecoder(bytes.NewReader(p.Value))
	d.UseNumber()
	if err := d.Decode(&n); err != nil {
		return "", fmt.Errorf("unexpected value %s", p.Value)
	}
	return n.String(), nil
}

// source returns the SOURCE column of zfs get -H.
func (p propJSON) source() (string, error) {
	switch p.Source.Type {
	case "LOCAL":
		return "local", nil
	case "DEFAULT":
		return "default", nil
	case "RECEIVED":
		return "received", nil
	case "TEMPORARY":
		return "temporary", nil
	case "NONE":
		return "-", nil
	case "INHERITED":
		return "inherited from " + p.Source.Data, nil
	}
	return "", fmt.Errorf("unknown source type %q", p.Source.Type)
}

// errTruncated explains a zfs get -j output that is not complete JSON.
var errTruncated = errors.New("zfs get -j output is not valid JSON (zfs ends it early at a property value that is not valid UTF-8)")

// parseGetJSON parses `zfs get -j -p` into the datasets in output order
// (zfs's order: parents before children) and their properties in the
// format of zfs get -H -p.
func parseGetJSON(out []byte) (names []string, m map[string]map[string]Prop, err error) {
	d := json.NewDecoder(bytes.NewReader(out))
	if err := expectDelim(d, '{'); err != nil {
		return nil, nil, err
	}
	m = map[string]map[string]Prop{}
	seen := false
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, nil, errTruncated
		}
		if key != "datasets" {
			var skip json.RawMessage
			if err := d.Decode(&skip); err != nil {
				return nil, nil, errTruncated
			}
			continue
		}
		seen = true
		if err := expectDelim(d, '{'); err != nil {
			return nil, nil, err
		}
		for d.More() {
			t, err := d.Token()
			if err != nil {
				return nil, nil, errTruncated
			}
			name, _ := t.(string)
			var ds getJSON
			if err := d.Decode(&ds); err != nil {
				return nil, nil, errTruncated
			}
			if name == "" || ds.Name != name || m[name] != nil {
				return nil, nil, fmt.Errorf("zfs get -j: unexpected dataset %q (name %q)", name, ds.Name)
			}
			props := map[string]Prop{}
			for p, v := range ds.Properties {
				val, err := v.value()
				if err != nil {
					return nil, nil, fmt.Errorf("zfs get -j: %s %s: %w", name, p, err)
				}
				src, err := v.source()
				if err != nil {
					return nil, nil, fmt.Errorf("zfs get -j: %s %s: %w", name, p, err)
				}
				props[p] = Prop{Value: val, Source: src}
			}
			m[name] = props
			names = append(names, name)
		}
		if err := expectDelim(d, '}'); err != nil {
			return nil, nil, err
		}
	}
	if err := expectDelim(d, '}'); err != nil {
		return nil, nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, nil, errTruncated
	}
	if !seen {
		return nil, nil, errors.New("zfs get -j: no datasets in the output")
	}
	return names, m, nil
}

func expectDelim(d *json.Decoder, want json.Delim) error {
	t, err := d.Token()
	if err != nil || t != want {
		return errTruncated
	}
	return nil
}

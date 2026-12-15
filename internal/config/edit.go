package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// DatasetNames returns the names in the datasets list of a config file.
// Only the YAML is decoded: the rest of the file is not validated.
func DatasetNames(data []byte) ([]string, error) {
	var c struct {
		Datasets []struct {
			Name string `yaml:"name"`
		} `yaml:"datasets"`
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	names := make([]string, len(c.Datasets))
	for i, d := range c.Datasets {
		if d.Name == "" {
			return nil, fmt.Errorf("datasets[%d]: no name", i)
		}
		names[i] = d.Name
	}
	return names, nil
}

// OffFile reports whether a config file sets nothing but an empty
// datasets list (comments aside), like the default config of the package:
// setup may replace it with the full template, nothing would be lost.
func OffFile(data []byte) bool {
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil {
		return false
	}
	for k, v := range m {
		if k != "datasets" {
			return false
		}
		if l, ok := v.([]any); v != nil && (!ok || len(l) > 0) {
			return false
		}
	}
	return true
}

// EditDatasets changes only the datasets list of a config file: the
// entries named in remove are deleted (with the comment lines right above
// them at the indentation of their "-"), the entries of add are appended
// (DatasetEntry, at the indentation of the list). Everything else stays
// byte for byte: the YAML node tree only locates the entries, the text
// is edited line by line, so comments and formatting survive.
func EditDatasets(data []byte, remove []string, add []TemplateDataset) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	lines := strings.SplitAfter(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(doc.Content) == 0 {
		return nil, errors.New("empty config file")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("config is not a YAML mapping")
	}
	var key, val *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "datasets" {
			key, val = root.Content[i], root.Content[i+1]
		}
	}

	entries := func(indent int) string {
		var b strings.Builder
		for _, d := range add {
			for _, l := range strings.SplitAfter(DatasetEntry(d), "\n") {
				if l != "" {
					b.WriteString(strings.Repeat(" ", indent) + strings.TrimPrefix(l, "  "))
				}
			}
		}
		return b.String()
	}
	ensureNL := func() {
		if n := len(lines); n > 0 && !strings.HasSuffix(lines[n-1], "\n") {
			lines[n-1] += "\n"
		}
	}

	switch {
	case key == nil:
		// No datasets key: append one.
		ensureNL()
		return []byte(strings.Join(lines, "") + "\ndatasets:\n" + entries(2)), nil
	case val.Kind == yaml.SequenceNode && val.Style&yaml.FlowStyle != 0:
		if len(val.Content) > 0 || val.Line != key.Line {
			return nil, errors.New("datasets is a flow list [...]: write it as a block list (- name: ...)")
		}
		// "datasets: []": drop the brackets, then fill it like an empty
		// value.
		l := lines[key.Line-1]
		c := val.Column - 1
		if c+2 > len(l) || l[c:c+2] != "[]" {
			return nil, errors.New("datasets: cannot locate []")
		}
		lines[key.Line-1] = l[:c] + l[c+2:]
		fallthrough
	case val.Kind == yaml.ScalarNode && val.Tag == "!!null":
		if val.Value != "" {
			return nil, fmt.Errorf("datasets: %s: replace it with a list", val.Value)
		}
		ensureNL()
		at := key.Line // the line after the key
		out := slices.Insert(lines, at, entries(key.Column-1+2))
		return []byte(strings.Join(out, "")), nil
	case val.Kind != yaml.SequenceNode:
		return nil, errors.New("datasets is not a list")
	}

	// Block list: the extent of every entry in lines.
	dash := make([]int, len(val.Content)) // line index of the "-"
	dashCol := -1
	for k, it := range val.Content {
		if it.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("datasets[%d] is not a mapping", k)
		}
		i := it.Line - 1
		for i > 0 && !strings.HasPrefix(strings.TrimLeft(lines[i], " "), "-") {
			i--
		}
		dash[k] = i
		if dashCol < 0 {
			dashCol = indent(lines[i])
		}
	}
	isComment := func(l string) bool { return strings.HasPrefix(strings.TrimLeft(l, " \t"), "#") }
	isBlank := func(l string) bool { return strings.TrimSpace(l) == "" }
	lead := func(k int) int {
		lo := key.Line - 1
		if k > 0 {
			lo = dash[k-1]
		}
		s := dash[k]
		for s-1 > lo && isComment(lines[s-1]) && indent(lines[s-1]) == dashCol {
			s--
		}
		return s
	}
	last := len(val.Content) - 1
	end := func(k int) int {
		if k < last {
			return lead(k + 1)
		}
		e := dash[k] + 1
		for e < len(lines) && (isBlank(lines[e]) || indent(lines[e]) > dashCol) {
			e++
		}
		for e > dash[k]+1 && isBlank(lines[e-1]) {
			e--
		}
		return e
	}

	drop := make([]bool, len(lines))
	for k, it := range val.Content {
		if !slices.Contains(remove, entryName(it)) {
			continue
		}
		for i := lead(k); i < end(k); i++ {
			drop[i] = true
		}
	}
	at := end(last)
	if at == len(lines) {
		ensureNL()
	}
	var b strings.Builder
	for i, l := range lines {
		if i == at {
			b.WriteString(entries(dashCol))
		}
		if !drop[i] {
			b.WriteString(l)
		}
	}
	if at == len(lines) {
		b.WriteString(entries(dashCol))
	}
	return []byte(b.String()), nil
}

func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func entryName(m *yaml.Node) string {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "name" {
			return m.Content[i+1].Value
		}
	}
	return ""
}

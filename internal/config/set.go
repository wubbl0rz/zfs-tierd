package config

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"zfs-tierd/internal/suggest"
)

// Kind is how a key's value is written.
type Kind int

// Kinds of values.
const (
	KindString Kind = iota // a string
	KindUnit               // a duration or percentage
	KindSize               // a size in ZFS form
	KindBool
	KindInt
	KindFloat
	KindList // a flow list of strings, one value per item
)

// Key is an option "config set" can change.
type Key struct {
	// Name is the dotted path: from the top of the file for a global
	// option, from the dataset entry for a dataset option.
	Name    string
	Dataset bool
	Kind    Kind
	// Form is the accepted form, for errors and the guide.
	Form string
}

// Keys are the options of the file in the order of the template. A test
// keeps them in step with Config and Dataset.
var Keys = []Key{
	{Name: "schedule", Form: `HH:MM-HH:MM (e.g. 02:00-06:00)`},
	{Name: "batch.max_bytes", Kind: KindSize, Form: "a size (e.g. 512M)"},
	{Name: "batch.max_seconds", Kind: KindInt, Form: "whole seconds, at least 1"},
	{Name: "batch.max_open_ratio", Kind: KindFloat, Form: "a number above 0, at most 1"},
	{Name: "emergency.enabled", Kind: KindBool, Form: "yes or no"},
	{Name: "emergency.start_at", Kind: KindUnit, Form: "a percentage up to 100% (e.g. 90%)"},
	{Name: "emergency.stop_at", Kind: KindUnit, Form: "a percentage below start_at (e.g. 75%)"},
	{Name: "emergency.min_age", Kind: KindUnit, Form: "a duration (e.g. 1h)"},
	{Name: "emergency.cooldown", Kind: KindUnit, Form: "a duration (e.g. 2h)"},
	{Name: "rewrite_flags.physical", Form: "auto, on or off"},
	{Name: "hooks.before", Form: "an absolute path, or \"\" for none"},
	{Name: "hooks.after", Form: "an absolute path, or \"\" for none"},
	{Name: "hooks.timeout", Kind: KindUnit, Form: "a duration from 1s to 1h (e.g. 60s)"},
	{Name: "metrics.listen", Form: "HOST:PORT (e.g. " + ExampleListen + "), or \"\" for off"},
	{Name: "enabled", Dataset: true, Kind: KindBool, Form: "yes or no"},
	{Name: "ssd_value", Dataset: true, Kind: KindSize, Form: "a size (e.g. 16M)"},
	{Name: "rules.min_age", Dataset: true, Kind: KindUnit, Form: "a duration (e.g. 24h, 7d, 0)"},
	{Name: "rules.min_size", Dataset: true, Kind: KindSize, Form: "a size (e.g. 1M, 0)"},
	{Name: "rules.max_size", Dataset: true, Kind: KindSize, Form: "a size, not below min_size (0: no limit)"},
	{Name: "rules.pinned", Dataset: true, Kind: KindList, Form: `.gitignore patterns (e.g. "*.tmp" cache/)`},
	{Name: "rules.snapshot_shared", Dataset: true, Form: "move or skip"},
	{Name: "rules.clone_shared", Dataset: true, Form: "move or skip"},
}

// FindKey returns the global (dataset false) or dataset key name.
func FindKey(name string, dataset bool) (Key, bool) {
	for _, k := range Keys {
		if k.Name == name && k.Dataset == dataset {
			return k, true
		}
	}
	return Key{}, false
}

// KeyNames returns the names of the global or dataset keys.
func KeyNames(dataset bool) []string {
	var ns []string
	for _, k := range Keys {
		if k.Dataset == dataset {
			ns = append(ns, k.Name)
		}
	}
	return ns
}

// NearKeys returns the keys (global and dataset) that name may mean:
// those with the same last part, or one typo away.
func NearKeys(name string) []string {
	var ns []string
	last := name[strings.LastIndex(name, ".")+1:]
	for _, k := range Keys {
		kl := k.Name[strings.LastIndex(k.Name, ".")+1:]
		if (kl == last || suggest.Distance(k.Name, name) <= max(2, len(name)/4) || suggest.Distance(kl, last) <= 1) && !slices.Contains(ns, k.Name) {
			ns = append(ns, k.Name)
		}
	}
	return ns
}

// ValueError is a value that does not fit its key.
type ValueError struct {
	Key   Key
	Value string
}

func (e *ValueError) Error() string {
	return fmt.Sprintf("%s: invalid value %q, expected %s", e.Key.Name, e.Value, e.Key.Form)
}

// ErrNoDataset: the dataset of a dataset key is not in the config.
var ErrNoDataset = errors.New("dataset not in the config")

// FormatValue returns values as the YAML text of k's value. It checks
// the form of booleans and numbers; the rest is up to Parse.
func FormatValue(k Key, values []string) (string, error) {
	if k.Kind == KindList {
		q := make([]string, len(values))
		for i, v := range values {
			q[i] = doubleQuoted(v)
		}
		return "[" + strings.Join(q, ", ") + "]", nil
	}
	if len(values) != 1 {
		return "", fmt.Errorf("%s takes one value", k.Name)
	}
	v := values[0]
	bad := &ValueError{Key: k, Value: v}
	switch k.Kind {
	case KindBool:
		// yes/no and on/off as the overviews show them; the file says
		// true or false.
		switch strings.ToLower(v) {
		case "true", "yes", "on":
			return "true", nil
		case "false", "no", "off":
			return "false", nil
		}
		return "", bad
	case KindInt:
		n, err := strconv.Atoi(v)
		if err != nil {
			return "", bad
		}
		return strconv.Itoa(n), nil
	case KindSize:
		if _, err := ParseSize(v); err != nil {
			if se, ok := errors.AsType[*SizeError](err); ok && se.Want != "" {
				return "", fmt.Errorf("%s: %w", k.Name, err)
			}
			return "", bad
		}
		if unitRe.MatchString(v) {
			return v, nil
		}
		return yamlString(v), nil
	case KindFloat:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return "", bad
		}
		return strconv.FormatFloat(f, 'f', -1, 64), nil
	}
	if strings.ContainsAny(v, "\n\r") {
		return "", bad
	}
	if k.Kind == KindUnit && unitRe.MatchString(v) {
		// Read by its own parser: "0" needs no quotes.
		return v, nil
	}
	return yamlString(v), nil
}

var unitRe = regexp.MustCompile(`^[0-9][0-9A-Za-z.%]*$`)

// doubleQuoted writes s as a YAML double-quoted scalar.
func doubleQuoted(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == unicode.ReplacementChar || r < 0x20 || r == 0x7f || !unicode.IsPrint(r) && r != ' ':
			if r <= 0xff {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else if r <= 0xffff {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ErrInPlace: SetValue cannot change the value without rewriting more
// of the file; the user edits it (config edit).
var ErrInPlace = errors.New("cannot change in place")

// SetValue returns data with key k set to the YAML text value (from
// FormatValue), of the entry of dataset for a dataset key. Like
// EditDatasets it edits the text: only the value changes, or the key is
// inserted at its place in the template order; every other byte stays.
// The result is not validated.
func SetValue(data []byte, dataset string, k Key, value string) ([]byte, error) {
	out, err := setValue(data, dataset, k, value)
	if err != nil {
		return nil, err
	}
	// The edit must read back as the value and nothing else.
	var want map[string]any
	if err := yaml.Unmarshal([]byte("v: "+value), &want); err != nil {
		return nil, fmt.Errorf("%s: %w", k.Name, err)
	}
	if v, ok := lookup(out, dataset, k); !ok || !reflect.DeepEqual(v, want["v"]) {
		return nil, fmt.Errorf("%s: %w", k.Name, ErrInPlace)
	}
	return out, nil
}

// lookup returns the decoded value of k in data.
func lookup(data []byte, dataset string, k Key) (any, bool) {
	var c map[string]any
	if yaml.Unmarshal(data, &c) != nil {
		return nil, false
	}
	m := c
	if k.Dataset {
		m = nil
		ds, _ := c["datasets"].([]any)
		for _, it := range ds {
			if e, ok := it.(map[string]any); ok && e["name"] == dataset {
				m = e
			}
		}
	}
	parts := strings.Split(k.Name, ".")
	for _, p := range parts[:len(parts)-1] {
		m, _ = m[p].(map[string]any)
	}
	v, ok := m[parts[len(parts)-1]]
	return v, ok
}

func setValue(data []byte, dataset string, k Key, value string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 {
		return nil, errors.New("empty config file")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || root.Style&yaml.FlowStyle != 0 {
		return nil, errors.New("config is not a YAML mapping")
	}
	e := &textEdit{lines: splitLines(data), key: k}
	m, order := root, rootOrder()
	parentCol := -2 // children of the root are at column 0
	if k.Dataset {
		_, ds := mapGet(root, "datasets")
		if ds == nil || ds.Kind != yaml.SequenceNode {
			return nil, ErrNoDataset
		}
		m = nil
		for _, it := range ds.Content {
			if it.Kind == yaml.MappingNode && entryName(it) == dataset {
				m = it
			}
		}
		if m == nil {
			return nil, ErrNoDataset
		}
		if m.Style&yaml.FlowStyle != 0 {
			return nil, fmt.Errorf("the entry of %s is written as {...}: %w", dataset, ErrInPlace)
		}
		order = keyOrder(true, "")
		parentCol = m.Content[0].Column - 1 - 2
	}
	parts := strings.Split(k.Name, ".")
	prefix := ""
	var parentKey *yaml.Node
	for i, p := range parts {
		key, val := mapGet(m, p)
		if key == nil {
			e.insert(m, parentKey, parentCol, order, parts[i:], value)
			return e.bytes(), nil
		}
		if i == len(parts)-1 {
			if err := e.replace(key, val, value); err != nil {
				return nil, err
			}
			return e.bytes(), nil
		}
		prefix += p + "."
		switch {
		case val.Kind == yaml.MappingNode && val.Style&yaml.FlowStyle == 0:
			m, parentKey, parentCol, order = val, key, key.Column-1, keyOrder(k.Dataset, prefix)
		case val.Kind == yaml.ScalarNode && val.Tag == "!!null" && val.Value == "":
			// "batch:" without options.
			e.insert(nil, key, key.Column-1, keyOrder(k.Dataset, prefix), parts[i+1:], value)
			return e.bytes(), nil
		default:
			return nil, fmt.Errorf("%s is not a block of options: %w", strings.TrimSuffix(prefix, "."), ErrInPlace)
		}
	}
	return nil, errors.New("unreachable")
}

// rootOrder is the order of the top-level keys of the template.
func rootOrder() []string { return append(keyOrder(false, ""), "datasets") }

// keyOrder returns the next parts of the keys below prefix in the order
// of Keys ("batch." → max_bytes, max_seconds, ...).
func keyOrder(dataset bool, prefix string) []string {
	var o []string
	if dataset && prefix == "" {
		o = append(o, "name")
	}
	for _, k := range Keys {
		if k.Dataset != dataset {
			continue
		}
		rest, ok := strings.CutPrefix(k.Name, prefix)
		if !ok {
			continue
		}
		p, _, _ := strings.Cut(rest, ".")
		if !slices.Contains(o, p) {
			o = append(o, p)
		}
	}
	return o
}

func mapGet(m *yaml.Node, name string) (key, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == name {
			key, val = m.Content[i], m.Content[i+1]
		}
	}
	return key, val
}

func splitLines(data []byte) []string {
	lines := strings.SplitAfter(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// textEdit changes lines of a file.
type textEdit struct {
	lines []string
	key   Key
}

func (e *textEdit) bytes() []byte { return []byte(strings.Join(e.lines, "")) }

// replace puts value in place of the value of key.
func (e *textEdit) replace(key, val *yaml.Node, value string) error {
	hand := fmt.Errorf("%s: %w", e.key.Name, ErrInPlace)
	li := key.Line - 1
	line := e.lines[li]
	afterColon := func() (int, bool) {
		c := key.Column - 1 + len(key.Value)
		if c > len(line) || line[key.Column-1:c] != key.Value {
			return 0, false
		}
		for c < len(line) && line[c] == ' ' {
			c++
		}
		if c >= len(line) || line[c] != ':' {
			return 0, false
		}
		return c + 1, true
	}
	switch {
	case val.Kind == yaml.ScalarNode && val.Tag == "!!null" && val.Value == "" && val.Style == 0:
		// "key:" without a value: put it after the colon.
		c, ok := afterColon()
		if !ok {
			return hand
		}
		e.lines[li] = line[:c] + " " + value + line[c:]
		return nil
	case val.Line == key.Line && (val.Kind == yaml.ScalarNode && val.Style&(yaml.LiteralStyle|yaml.FoldedStyle) == 0 ||
		val.Kind == yaml.SequenceNode && val.Style&yaml.FlowStyle != 0):
		start := val.Column - 1
		end, ok := scalarEnd(line, start, val)
		if !ok {
			return hand
		}
		e.lines[li] = line[:start] + value + line[end:]
		return nil
	case val.Kind == yaml.SequenceNode && val.Line > key.Line:
		// A block list: the flow list on the key's line, the items go.
		c, ok := afterColon()
		if !ok || strings.TrimSpace(strings.SplitN(line[c:], "#", 2)[0]) != "" {
			return hand
		}
		drop := map[int]bool{}
		for _, it := range val.Content {
			l := e.lines[it.Line-1]
			if it.Kind != yaml.ScalarNode || it.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 ||
				!strings.HasPrefix(strings.TrimLeft(l, " "), "-") {
				return hand
			}
			if end, ok := scalarEnd(l, it.Column-1, it); !ok || strings.TrimSpace(strings.SplitN(l[end:], "#", 2)[0]) != "" {
				return hand
			}
			drop[it.Line-1] = true
		}
		e.lines[li] = line[:c] + " " + value + line[c:]
		var out []string
		for i, l := range e.lines {
			if !drop[i] {
				out = append(out, l)
			}
		}
		e.lines = out
		return nil
	}
	return hand
}

// scalarEnd returns where the one-line value val starting at start of
// line ends (a scalar or a flow list).
func scalarEnd(line string, start int, val *yaml.Node) (int, bool) {
	if start >= len(line) {
		return 0, false
	}
	if val.Kind == yaml.SequenceNode {
		depth := 0
		for i := start; i < len(line); i++ {
			switch line[i] {
			case '"', '\'':
				j, ok := quotedEnd(line, i)
				if !ok {
					return 0, false
				}
				i = j - 1
			case '[':
				depth++
			case ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return 0, false
	}
	switch line[start] {
	case '"', '\'':
		return quotedEnd(line, start)
	}
	// A plain scalar on one line is its own text.
	end := start + len(val.Value)
	if end > len(line) || line[start:end] != val.Value {
		return 0, false
	}
	return end, true
}

// quotedEnd returns the index after the quoted scalar at line[start].
func quotedEnd(line string, start int) (int, bool) {
	q := line[start]
	for i := start + 1; i < len(line); i++ {
		switch {
		case q == '"' && line[i] == '\\':
			i++
		case line[i] == q && q == '\'' && i+1 < len(line) && line[i+1] == '\'':
			i++
		case line[i] == q:
			return i + 1, true
		}
	}
	return 0, false
}

// insert adds the keys parts (the last with value) to mapping m, below
// parentKey (nil: the root or a dataset entry); m is nil if parentKey
// has no value yet. Children of an empty mapping go two columns right
// of parentCol. The place follows order: after the last key before it,
// else above the first key after it with its comment lines, else right
// below parentKey.
func (e *textEdit) insert(m, parentKey *yaml.Node, parentCol int, order []string, parts []string, value string) {
	col := parentCol + 2
	if m != nil && len(m.Content) > 0 {
		col = m.Content[0].Column - 1
	}
	var b strings.Builder
	for j, p := range parts {
		b.WriteString(strings.Repeat(" ", col+2*j) + p + ":")
		if j == len(parts)-1 {
			b.WriteString(" " + value)
		}
		b.WriteString("\n")
	}
	text := b.String()

	want := slices.Index(order, parts[0])
	at := -1 // line index to insert before
	if m != nil {
		var prev, next *yaml.Node
		var prevVal *yaml.Node
		for i := 0; i+1 < len(m.Content); i += 2 {
			o := slices.Index(order, m.Content[i].Value)
			if o < 0 {
				continue
			}
			if o < want && (prev == nil || o > slices.Index(order, prev.Value)) {
				prev, prevVal = m.Content[i], m.Content[i+1]
			}
			if o > want && next == nil {
				next = m.Content[i]
			}
		}
		switch {
		case prev != nil:
			at = e.valueEnd(prev, prevVal)
		case next != nil:
			at = next.Line - 1
			for at > 0 && isCommentLine(e.lines[at-1]) && indent(e.lines[at-1]) == next.Column-1 {
				at--
			}
		}
	}
	if at < 0 {
		at = len(e.lines)
		if parentKey != nil {
			at = parentKey.Line
		}
	}
	if at > 0 && at == len(e.lines) && !strings.HasSuffix(e.lines[at-1], "\n") {
		e.lines[at-1] += "\n"
	}
	e.lines = slices.Insert(e.lines, at, text)
}

// valueEnd returns the line index after the value of key: the lines
// indented deeper than the key (or list items at its column), without
// trailing blank lines.
func (e *textEdit) valueEnd(key, val *yaml.Node) int {
	col := key.Column - 1
	last := maxLine(val) - 1
	i := key.Line
	for i < len(e.lines) {
		l := e.lines[i]
		if strings.TrimSpace(l) == "" || indent(l) > col || i <= last {
			i++
			continue
		}
		break
	}
	for i > key.Line && strings.TrimSpace(e.lines[i-1]) == "" {
		i--
	}
	return i
}

func maxLine(n *yaml.Node) int {
	m := n.Line
	for _, c := range n.Content {
		m = max(m, maxLine(c))
	}
	return m
}

func isCommentLine(l string) bool { return strings.HasPrefix(strings.TrimLeft(l, " \t"), "#") }

// Value returns the value of k in c (of the entry of dataset for a
// dataset key) as `config` shows it, defaults applied; "(unset)" for an
// option without a value or default. ok is false if dataset is not in c.
func (c *Config) Value(dataset string, k Key) (s string, ok bool) {
	v, ok := c.field(dataset, k)
	if !ok {
		return "", false
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			if v.Type().Elem().Kind() == reflect.Bool {
				return "true", true // every enabled defaults to true
			}
			return "(unset)", true
		}
		v = v.Elem()
	}
	if sz, isSize := v.Interface().(Size); isSize && sz == 0 {
		return "0", true // 0 = no limit, not a size
	}
	if st, isStringer := v.Interface().(fmt.Stringer); isStringer {
		return st.String(), true
	}
	switch v.Kind() {
	case reflect.Slice:
		if v.IsNil() {
			return "(unset)", true
		}
		q := make([]string, v.Len())
		for i := range q {
			q[i] = doubleQuoted(v.Index(i).String())
		}
		return "[" + strings.Join(q, ", ") + "]", true
	case reflect.String:
		if v.String() == "" {
			return "(unset)", true
		}
	}
	return fmt.Sprint(v.Interface()), true
}

// Values returns the value of k like Value, a list as its items and
// nil for an option without a value or default.
func (c *Config) Values(dataset string, k Key) ([]string, bool) {
	v, ok := c.field(dataset, k)
	if !ok {
		return nil, false
	}
	if v.Kind() == reflect.Slice {
		items := make([]string, v.Len())
		for i := range items {
			items[i] = v.Index(i).String()
		}
		return items, true
	}
	s, _ := c.Value(dataset, k)
	if s == "(unset)" {
		return nil, true
	}
	return []string{s}, true
}

// field returns the struct field of k in c (of the entry of dataset for
// a dataset key).
func (c *Config) field(dataset string, k Key) (reflect.Value, bool) {
	v := reflect.ValueOf(c).Elem()
	if k.Dataset {
		i := slices.IndexFunc(c.Datasets, func(d Dataset) bool { return d.Name == dataset })
		if i < 0 {
			return reflect.Value{}, false
		}
		v = v.FieldByName("Datasets").Index(i)
	}
	for _, p := range strings.Split(k.Name, ".") {
		f, found := yamlField(v, p)
		if !found {
			return reflect.Value{}, false
		}
		v = f
	}
	return v, true
}

// yamlField returns the field of struct v with the YAML name name.
func yamlField(v reflect.Value, name string) (reflect.Value, bool) {
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	for i := range v.NumField() {
		if tag, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("yaml"), ","); tag == name {
			return v.Field(i), true
		}
	}
	return reflect.Value{}, false
}

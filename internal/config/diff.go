package config

// Change is one difference between two configs: an option (Key) with
// its old and new value, or a dataset entry added or removed (Key "").
type Change struct {
	Dataset  string // "": a global option
	Key      string
	Old, New string // as config shows them, "" for unset
	// Entry is "added" or "removed" for a whole dataset entry.
	Entry string
}

// Attrs are the log attributes of c.
func (c Change) Attrs() []any {
	var a []any
	if c.Dataset != "" {
		a = append(a, "dataset", c.Dataset)
	}
	if c.Entry != "" {
		return append(a, "change", c.Entry)
	}
	return append(a, "option", c.Key, "old", c.Old, "new", c.New)
}

// Diff lists what changed from old to new: global options in the
// order of Keys, then the dataset entries in the order of new, removed
// ones last.
func Diff(old, new *Config) []Change {
	var cs []Change
	for _, k := range Keys {
		if !k.Dataset {
			cs = appendChange(cs, old, new, "", k)
		}
	}
	for _, d := range new.Datasets {
		if !old.has(d.Name) {
			cs = append(cs, Change{Dataset: d.Name, Entry: "added"})
			continue
		}
		for _, k := range Keys {
			if k.Dataset {
				cs = appendChange(cs, old, new, d.Name, k)
			}
		}
	}
	for _, d := range old.Datasets {
		if !new.has(d.Name) {
			cs = append(cs, Change{Dataset: d.Name, Entry: "removed"})
		}
	}
	return cs
}

func appendChange(cs []Change, old, new *Config, dataset string, k Key) []Change {
	o, _ := old.Value(dataset, k)
	n, _ := new.Value(dataset, k)
	if o == n {
		return cs
	}
	return append(cs, Change{Dataset: dataset, Key: k.Name, Old: shown(o), New: shown(n)})
}

// shown is a value for the log: "" for an unset one.
func shown(v string) string {
	if v == "(unset)" {
		return ""
	}
	return v
}

func (c *Config) has(name string) bool {
	for _, d := range c.Datasets {
		if d.Name == name {
			return true
		}
	}
	return false
}

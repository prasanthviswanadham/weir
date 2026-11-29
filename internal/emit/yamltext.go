package emitters

import (
	"fmt"
	"regexp"
	"strings"
)

// A line-based view of a YAML file that may also be a Helm or Argo CD
// template. Weir cannot parse such files as YAML ({{ ... }} directives,
// values embedded in a block scalar), so it finds keys by indentation and
// edits lines in place, leaving everything else byte-for-byte unchanged.

type lineKind int

const (
	lineBlank lineKind = iota
	lineComment
	lineTemplate // a {{ ... }} directive on its own line
	lineKey      // key: [value]
	lineItem     // - ... (a list entry)
	lineOther
)

type yline struct {
	kind   lineKind
	indent int
	key    string
	// value is the inline value after "key:", without a trailing comment.
	value string
	// chain is the key path from the top of the file to this key; list
	// entries appear as "-".
	chain []string
}

var keyLineRe = regexp.MustCompile(`^(\s*)("[^"]+"|'[^']+'|[A-Za-z0-9_.\-/]+):(?:\s+(.*))?$`)

func scanYAML(lines []string) []yline {
	type frame struct {
		indent int
		key    string
	}
	var stack []frame
	chain := func() []string {
		out := make([]string, len(stack))
		for i, f := range stack {
			out[i] = f.key
		}
		return out
	}
	out := make([]yline, len(lines))
	for i, l := range lines {
		trim := strings.TrimSpace(l)
		ind := len(l) - len(strings.TrimLeft(l, " "))
		switch {
		case trim == "":
			out[i] = yline{kind: lineBlank}
			continue
		case strings.HasPrefix(trim, "#"):
			out[i] = yline{kind: lineComment, indent: ind}
			continue
		case strings.HasPrefix(trim, "{{"):
			out[i] = yline{kind: lineTemplate, indent: ind}
			continue
		}
		if trim == "-" || strings.HasPrefix(trim, "- ") {
			for len(stack) > 0 && (stack[len(stack)-1].indent > ind || (stack[len(stack)-1].indent == ind && stack[len(stack)-1].key == "-")) {
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, frame{ind, "-"})
			out[i] = yline{kind: lineItem, indent: ind, chain: chain()}
			// "- key: value" opens a map inside the entry.
			rest := strings.TrimPrefix(trim, "-")
			sub := ind + 1 + len(rest) - len(strings.TrimLeft(rest, " "))
			if m := keyLineRe.FindStringSubmatch(strings.Repeat(" ", sub) + strings.TrimSpace(rest)); m != nil {
				stack = append(stack, frame{sub, unquote(m[2])})
			}
			continue
		}
		m := keyLineRe.FindStringSubmatch(l)
		if m == nil {
			out[i] = yline{kind: lineOther, indent: ind}
			continue
		}
		for len(stack) > 0 && stack[len(stack)-1].indent >= ind {
			stack = stack[:len(stack)-1]
		}
		key := unquote(m[2])
		stack = append(stack, frame{ind, key})
		out[i] = yline{kind: lineKey, indent: ind, key: key, value: stripComment(m[3]), chain: chain()}
	}
	return out
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') {
		return s[1 : len(s)-1]
	}
	return s
}

func stripComment(v string) string {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "#") {
		return ""
	}
	if i := strings.Index(v, " #"); i >= 0 && !strings.ContainsAny(v[:i], `"'`) {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

func sameChain(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// findKey returns the index of the first key line with this exact chain.
func findKey(ls []yline, chain []string) int {
	for i, l := range ls {
		if l.kind == lineKey && sameChain(l.chain, chain) {
			return i
		}
	}
	return -1
}

// blockEnd returns the index of the last line that belongs to the key at
// i: deeper lines, and list entries at the same indent when the key has
// no inline value. Comments and directives after the block are left out.
func blockEnd(ls []yline, i int) int {
	last := i
	base := ls[i].indent
	for j := i + 1; j < len(ls); j++ {
		l := ls[j]
		switch l.kind {
		case lineBlank, lineTemplate:
			continue
		case lineComment:
			if l.indent > base {
				last = j
				continue
			}
			return last
		case lineItem:
			if l.indent > base || (l.indent == base && ls[i].value == "") {
				last = j
				continue
			}
			return last
		default:
			if l.indent > base {
				last = j
				continue
			}
			return last
		}
	}
	return last
}

// childIndent is the indent of the key's first direct child, or base+2.
func childIndent(ls []yline, i int) int {
	end := blockEnd(ls, i)
	for j := i + 1; j <= end; j++ {
		if k := ls[j].kind; (k == lineKey || k == lineItem) && ls[j].indent >= ls[i].indent {
			if k == lineItem || ls[j].indent > ls[i].indent {
				return ls[j].indent
			}
		}
	}
	return ls[i].indent + 2
}

// valuesRoot finds the chain under which the chart's top-level keys live:
// the file's top level for a values.yaml, or the block of an embedded
// values string (an Argo CD Application's helm.values). It is the parent
// of the first top-level key it recognises.
func valuesRoot(ls []yline, topKeys map[string]bool) (chain []string, indent int, ok bool) {
	for _, l := range ls {
		if l.kind != lineKey || !topKeys[l.key] {
			continue
		}
		parent := l.chain[:len(l.chain)-1]
		if containsDash(parent) {
			continue
		}
		return parent, l.indent, true
	}
	return nil, 0, false
}

func containsDash(c []string) bool {
	for _, k := range c {
		if k == "-" {
			return true
		}
	}
	return false
}

// ensureList makes sure the values path exists as a block list inside the
// values root and holds a '# weir:begin <name>' region. defaults are the
// list items (YAML lines, unindented) written when Weir creates the list.
// It returns the new lines; the file is not touched when the region exists.
func ensureList(lines []string, root []string, rootIndent int, parts []string, name string, defaults func() ([]string, string, error)) ([]string, error) {
	for _, l := range lines {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "# weir:begin") && strings.TrimSpace(strings.TrimPrefix(t, "# weir:begin")) == name {
			return lines, nil
		}
	}
	ls := scanYAML(lines)
	// Deepest existing prefix of the path.
	at, depth := -1, 0
	for d := len(parts); d > 0; d-- {
		if i := findKey(ls, append(append([]string(nil), root...), parts[:d]...)); i >= 0 {
			at, depth = i, d
			break
		}
	}
	region := []string{"# weir:begin " + name, "# weir:end"}

	if depth == len(parts) {
		// The list exists: add the region after its last entry.
		l := ls[at]
		switch l.value {
		case "":
		case "[]":
			lines = append([]string(nil), lines...)
			lines[at] = strings.Replace(lines[at], ": []", ":", 1)
		default:
			return nil, fmt.Errorf("%s is written inline (%s); write it as a block list so Weir can add to it", name, l.value)
		}
		ind := l.indent + 2
		end := blockEnd(ls, at)
		for j := at + 1; j <= end; j++ {
			if ls[j].kind == lineItem {
				ind = ls[j].indent
				break
			}
		}
		return insertLines(lines, end+1, indentAll(region, ind)), nil
	}

	// Create the missing keys under the deepest existing parent.
	var parentIdx, ind int
	switch {
	case at >= 0:
		if v := ls[at].value; v != "" {
			return nil, fmt.Errorf("cannot add %s: %s is written inline (%s)", name, strings.Join(parts[:depth], "."), v)
		}
		parentIdx, ind = at, childIndent(ls, at)
	case len(root) == 0:
		parentIdx, ind = -1, rootIndent
	default:
		parentIdx = findKey(ls, root)
		if parentIdx < 0 {
			return nil, fmt.Errorf("cannot find the values block %s", strings.Join(root, "."))
		}
		ind = rootIndent
	}
	items, note, err := defaults()
	if err != nil {
		return nil, err
	}
	var add []string
	for k := depth; k < len(parts); k++ {
		add = append(add, strings.Repeat(" ", ind+2*(k-depth))+parts[k]+":")
	}
	itemInd := ind + 2*(len(parts)-depth)
	if len(items) > 0 {
		add = append(add, strings.Repeat(" ", itemInd)+"# "+note)
		add = append(add, indentAll(items, itemInd)...)
	}
	add = append(add, indentAll(region, itemInd)...)
	pos := len(lines)
	if parentIdx >= 0 {
		pos = blockEnd(ls, parentIdx) + 1
	} else {
		for pos > 0 && strings.TrimSpace(lines[pos-1]) == "" {
			pos--
		}
	}
	return insertLines(lines, pos, add), nil
}

func indentAll(ls []string, n int) []string {
	pad := strings.Repeat(" ", n)
	out := make([]string, len(ls))
	for i, l := range ls {
		if l == "" {
			out[i] = ""
			continue
		}
		out[i] = pad + l
	}
	return out
}

func insertLines(lines []string, at int, add []string) []string {
	out := make([]string, 0, len(lines)+len(add))
	out = append(out, lines[:at]...)
	out = append(out, add...)
	return append(out, lines[at:]...)
}

// prefixDepth is how many leading keys of parts already exist under root.
func prefixDepth(ls []yline, root, parts []string) int {
	for d := len(parts); d > 0; d-- {
		if findKey(ls, append(append([]string(nil), root...), parts[:d]...)) >= 0 {
			return d
		}
	}
	return 0
}

package promql

import (
	"regexp"
	"strings"
)

// SubstituteVariables replaces Grafana/Perses template variables
// ($var, ${var}, ${var:fmt}, [[var]], $__interval...) with placeholders
// that keep the expression parseable:
//
//   - inside quotes            -> __weir_var_<name>__
//   - inside [...] or offset   -> 5m
//   - in a label list (by/on)  -> __weir_var_<name>__ (treated as "all labels")
//   - in a numeric position    -> 1
//   - as a metric name         -> __weir_var_<name>__ (resolved via Options.VarNameRegex)
func SubstituteVariables(q string) string {
	if !strings.ContainsAny(q, "$[") {
		return q
	}
	var b strings.Builder
	var quote byte
	bracketDepth := 0
	// labelListDepth is the paren depth of an open by(/on(/... list, or -1.
	parenDepth := 0
	labelListDepth := -1

	for i := 0; i < len(q); {
		c := q[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(q) {
				b.WriteByte(c)
				b.WriteByte(q[i+1])
				i += 2
				continue
			}
			if c == quote {
				quote = 0
				b.WriteByte(c)
				i++
				continue
			}
			if name, n := varAt(q, i); n > 0 {
				b.WriteString(placeholder(name))
				i += n
				continue
			}
			b.WriteByte(c)
			i++
			continue
		}

		switch c {
		case '"', '\'', '`':
			quote = c
		case '[':
			if strings.HasPrefix(q[i:], "[[") {
				if name, n := varAt(q, i); n > 0 {
					b.WriteString(replacementFor(q, i, i+n, name, bracketDepth, labelListDepth == parenDepth))
					i += n
					continue
				}
			}
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '(':
			parenDepth++
			if isLabelListKeyword(q[:i]) {
				labelListDepth = parenDepth
			}
		case ')':
			if labelListDepth == parenDepth {
				labelListDepth = -1
			}
			parenDepth--
		case '$':
			if name, n := varAt(q, i); n > 0 {
				b.WriteString(replacementFor(q, i, i+n, name, bracketDepth, labelListDepth == parenDepth))
				i += n
				continue
			}
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

var (
	reBrace  = regexp.MustCompile(`^\$\{([A-Za-z0-9_]+)(?::[^}]*)?\}`)
	reDollar = regexp.MustCompile(`^\$([A-Za-z0-9_]+)`)
	reSquare = regexp.MustCompile(`^\[\[([A-Za-z0-9_]+)(?::[^\]]*)?\]\]`)
	reKw     = regexp.MustCompile(`(?i)\b(by|without|on|ignoring|group_left|group_right)\s*$`)
)

// varAt returns the variable name and its length at q[i:], or 0.
func varAt(q string, i int) (string, int) {
	s := q[i:]
	for _, re := range []*regexp.Regexp{reBrace, reSquare, reDollar} {
		if m := re.FindStringSubmatch(s); m != nil {
			return m[1], len(m[0])
		}
	}
	return "", 0
}

func isLabelListKeyword(prefix string) bool { return reKw.MatchString(prefix) }

func placeholder(name string) string { return placeholderPrefix + name + "__" }

// scalarFuncs take a scalar as their first argument.
var scalarFirstArg = regexp.MustCompile(`(?i)\b(topk|bottomk|limitk|limit_ratio|quantile|histogram_quantile|quantile_over_time|histogram_fraction)\s*\(\s*$`)

func replacementFor(q string, start, end int, name string, bracketDepth int, inLabelList bool) string {
	if strings.HasPrefix(name, "__") {
		return builtinValue(name)
	}
	if bracketDepth > 0 || prevWord(q[:start]) == "offset" {
		return "5m"
	}
	if inLabelList {
		return placeholder(name)
	}
	prev := prevSignificant(q[:start])
	next := nextSignificant(q[end:])
	switch {
	case next == '{' || next == '[':
		return placeholder(name)
	case strings.ContainsRune("+-*/%^<>=!", prev):
		return "1"
	case (prev == '(' || prev == ',') && scalarFirstArg.MatchString(q[:start]):
		return "1"
	}
	return placeholder(name)
}

// builtinValue returns a value for Grafana's built-in variables.
func builtinValue(name string) string {
	switch {
	case strings.HasSuffix(name, "_ms"):
		return "60000"
	case strings.HasSuffix(name, "_s"):
		return "60"
	}
	return "5m"
}

func prevSignificant(s string) rune {
	s = strings.TrimRight(s, " \t\n\r")
	if s == "" {
		return 0
	}
	return rune(s[len(s)-1])
}

func nextSignificant(s string) rune {
	s = strings.TrimLeft(s, " \t\n\r")
	if s == "" {
		return 0
	}
	return rune(s[0])
}

func prevWord(s string) string {
	s = strings.TrimRight(s, " \t\n\r")
	i := strings.LastIndexAny(s, " \t\n\r()[]{},")
	return strings.ToLower(s[i+1:])
}

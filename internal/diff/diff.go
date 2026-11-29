// Package diff renders a unified diff between two small text files.
package diff

import (
	"fmt"
	"strings"
)

// Unified returns a unified diff of a and b with 3 lines of context, or ""
// when they are equal.
func Unified(name string, a, b string, aExists bool) string {
	if a == b {
		return ""
	}
	al, bl := split(a), split(b)
	ops := lcsOps(al, bl)
	var out strings.Builder
	from := "a/" + name
	if !aExists {
		from = "/dev/null"
	}
	fmt.Fprintf(&out, "--- %s\n+++ b/%s\n", from, name)

	const ctx = 3
	// Group ops into hunks.
	type line struct {
		kind byte // ' ', '-', '+'
		text string
		ai   int
		bi   int
	}
	var lines []line
	ai, bi := 0, 0
	for _, op := range ops {
		switch op {
		case '=':
			lines = append(lines, line{' ', al[ai], ai, bi})
			ai++
			bi++
		case '-':
			lines = append(lines, line{'-', al[ai], ai, bi})
			ai++
		case '+':
			lines = append(lines, line{'+', bl[bi], ai, bi})
			bi++
		}
	}
	for i := 0; i < len(lines); {
		if lines[i].kind == ' ' {
			i++
			continue
		}
		start := max(0, i-ctx)
		end := i
		for end < len(lines) {
			if lines[end].kind != ' ' {
				end++
				continue
			}
			// Look ahead: does another change start within 2*ctx lines?
			j := end
			for j < len(lines) && j < end+2*ctx && lines[j].kind == ' ' {
				j++
			}
			if j < len(lines) && j < end+2*ctx+1 && lines[j].kind != ' ' {
				end = j
				continue
			}
			break
		}
		stop := min(len(lines), end+ctx)
		aStart, bStart, aCount, bCount := lines[start].ai, lines[start].bi, 0, 0
		for _, l := range lines[start:stop] {
			if l.kind != '+' {
				aCount++
			}
			if l.kind != '-' {
				bCount++
			}
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", aStart+1, aCount, bStart+1, bCount)
		for _, l := range lines[start:stop] {
			out.WriteByte(l.kind)
			out.WriteString(l.text)
			out.WriteByte('\n')
		}
		i = stop
	}
	return out.String()
}

func split(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// lcsOps returns edit operations ('=', '-', '+') turning a into b.
func lcsOps(a, b []string) []byte {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	var ops []byte
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, '=')
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, '-')
			i++
		default:
			ops = append(ops, '+')
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, '-')
	}
	for ; j < m; j++ {
		ops = append(ops, '+')
	}
	return ops
}

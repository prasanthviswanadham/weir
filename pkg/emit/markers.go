package emit

import (
	"fmt"
	"strings"
)

// Marker lines delimit regions Weir may rewrite inside user-owned files.
const (
	BeginMarker = "# weir:begin"
	EndMarker   = "# weir:end"
)

// ReplaceMarkers replaces the body of every weir:begin / weir:end region
// in content. body receives the region name (text after "# weir:begin")
// and returns the new lines, which are indented like the begin marker.
// Text outside the markers is never touched.
func ReplaceMarkers(content string, body func(region string) []string) (string, int, error) {
	lines := strings.Split(content, "\n")
	var out []string
	regions := 0
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trim := strings.TrimSpace(line)
		if !strings.HasPrefix(trim, BeginMarker) {
			if strings.HasPrefix(trim, EndMarker) {
				return "", 0, fmt.Errorf("line %d: %s without %s", i+1, EndMarker, BeginMarker)
			}
			out = append(out, line)
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		region := strings.TrimSpace(strings.TrimPrefix(trim, BeginMarker))
		end := -1
		for j := i + 1; j < len(lines); j++ {
			t := strings.TrimSpace(lines[j])
			if strings.HasPrefix(t, BeginMarker) {
				return "", 0, fmt.Errorf("line %d: nested %s", j+1, BeginMarker)
			}
			if strings.HasPrefix(t, EndMarker) {
				end = j
				break
			}
		}
		if end < 0 {
			return "", 0, fmt.Errorf("line %d: %s without %s", i+1, BeginMarker, EndMarker)
		}
		out = append(out, line)
		for _, b := range body(region) {
			if b == "" {
				out = append(out, "")
				continue
			}
			out = append(out, indent+b)
		}
		out = append(out, lines[end])
		i = end
		regions++
	}
	return strings.Join(out, "\n"), regions, nil
}

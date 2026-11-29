package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration accepts Go durations plus d (days) and w (weeks): "30d", "2w", "1h30m".
type Duration time.Duration

var dayWeek = regexp.MustCompile(`(\d+)([dw])`)

// ParseDuration parses a duration with optional d/w units.
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	var extra time.Duration
	rest := dayWeek.ReplaceAllStringFunc(s, func(m string) string {
		parts := dayWeek.FindStringSubmatch(m)
		n, _ := strconv.Atoi(parts[1])
		unit := 24 * time.Hour
		if parts[2] == "w" {
			unit = 7 * 24 * time.Hour
		}
		extra += time.Duration(n) * unit
		return ""
	})
	if rest == "" {
		return extra, nil
	}
	d, err := time.ParseDuration(rest)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return extra + d, nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML implements yaml.Marshaler.
func (d Duration) MarshalYAML() (any, error) { return FormatDuration(time.Duration(d)), nil }

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// FormatDuration prints whole days as "30d", otherwise Go format.
func FormatDuration(d time.Duration) string {
	day := 24 * time.Hour
	if d > 0 && d%day == 0 {
		return fmt.Sprintf("%dd", d/day)
	}
	return d.String()
}

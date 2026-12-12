// Package units parses and formats human durations ("30m", "1h30m") and memory
// sizes ("2g").
package units

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	durationRE = regexp.MustCompile(`(\d+)\s*([smhd])`)
	memoryRE   = regexp.MustCompile(`^(\d+)([kmg])$`)
	unitSecs   = map[string]int{"s": 1, "m": 60, "h": 3600, "d": 86400}
)

// ParseDuration returns seconds for strings like "90s", "30m", "1h30m", or a
// plain number of seconds.
func ParseDuration(value string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(value))
	invalid := fmt.Errorf("invalid duration: '%s' (use e.g. 90s, 30m, 1h30m)", value)
	if n, err := strconv.Atoi(s); err == nil {
		if n <= 0 {
			return 0, fmt.Errorf("duration must be positive")
		}
		return n, nil
	}
	pos, total := 0, 0
	for _, m := range durationRE.FindAllStringSubmatchIndex(s, -1) {
		if strings.TrimSpace(s[pos:m[0]]) != "" {
			return 0, invalid
		}
		n, err := strconv.Atoi(s[m[2]:m[3]])
		if err != nil {
			return 0, invalid
		}
		total += n * unitSecs[s[m[4]:m[5]]]
		pos = m[1]
	}
	if pos != len(s) || total <= 0 {
		return 0, invalid
	}
	return total, nil
}

// ParseMemory validates a Docker memory limit like "512m" or "2g" and returns
// it normalized.
func ParseMemory(value string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(value))
	if !memoryRE.MatchString(s) {
		return "", fmt.Errorf("invalid memory size: '%s' (use e.g. 512m, 2g)", value)
	}
	return s, nil
}

// MemoryBytes converts a validated memory limit to bytes.
func MemoryBytes(value string) (int64, error) {
	m := memoryRE.FindStringSubmatch(strings.ToLower(strings.TrimSpace(value)))
	if m == nil {
		return 0, fmt.Errorf("invalid memory size: '%s'", value)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	return n * map[string]int64{"k": 1 << 10, "m": 1 << 20, "g": 1 << 30}[m[2]], nil
}

// FormatSeconds renders a duration for people: "45s", "3m 20s", "2h 5m".
func FormatSeconds(seconds int) string {
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	m, s := seconds/60, seconds%60
	if m < 60 {
		if s > 0 {
			return fmt.Sprintf("%dm %ds", m, s)
		}
		return fmt.Sprintf("%dm", m)
	}
	h, m := m/60, m%60
	if m > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dh", h)
}

// Format is FormatSeconds for a time.Duration.
func Format(d time.Duration) string { return FormatSeconds(int(d.Seconds())) }

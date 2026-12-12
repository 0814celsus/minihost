package units

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"
)

func TestMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/misc.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Durations map[string]int
		Formats   map[string]string
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	for s, want := range golden.Durations {
		if got, err := ParseDuration(s); err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	for s, want := range golden.Formats {
		n, _ := strconv.Atoi(s)
		if got := FormatSeconds(n); got != want {
			t.Errorf("FormatSeconds(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestInvalid(t *testing.T) {
	for _, s := range []string{"", "soon", "0", "-5", "5x", "1h foo", "foo 1h", "0s"} {
		if n, err := ParseDuration(s); err == nil {
			t.Errorf("ParseDuration(%q) = %d", s, n)
		}
	}
	for _, s := range []string{"", "2", "2gb", "1.5g", "-1g"} {
		if _, err := ParseMemory(s); err == nil {
			t.Errorf("ParseMemory(%q) accepted", s)
		}
	}
	if n, err := MemoryBytes("512M"); err != nil || n != 512<<20 {
		t.Errorf("MemoryBytes = %d, %v", n, err)
	}
}

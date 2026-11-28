package ui

import (
	"bytes"
	"strings"
	"testing"
)

func TestOutputToAPipeIsPlain(t *testing.T) {
	var buf bytes.Buffer
	SetOutput(&buf) // not a terminal: no color, no animation

	Success("done")
	Error("broken")
	Label("Key", "value")
	s := NewSpinner("working")
	s.Start()
	s.Stop(true)
	ProgressBar(1, 2, "half")
	ProgressBar(2, 2, "all")

	got := buf.String()
	if strings.Contains(got, "\033[") {
		t.Errorf("escape codes in piped output: %q", got)
	}
	if strings.Contains(got, "\r") {
		t.Errorf("carriage returns in piped output: %q", got)
	}
	for _, want := range []string{"done", "broken", "value", "✓ working", "2/2 all"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if strings.Count(got, "working") != 1 {
		t.Errorf("spinner wrote more than its final line: %q", got)
	}
}

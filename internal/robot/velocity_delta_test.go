package robot

import "testing"

func TestVelocityDeltaWithFixedScreenRows(t *testing.T) {
	tests := []struct {
		name, before, after string
		added               int
	}{
		{"header", "top\nlong old answer\na\nb\n", "top\na\nb\nc\n", 2},
		{"footer", "long old answer\na\nb\nfooter", "a\nb\nc\nfooter", 2},
		{"header and two footers", "top\nlong old answer\na\nb\n› composer\nstatus\n", "top\na\nb\n猫🐦\n› composer\nstatus\n", 3},
		{"growing transcript", "top\nold\na\nb\nfooter", "top\na\nb\na longer row\nfooter", 13},
		{"padded footer", "long old answer\na\nb\nfooter\n\n\n", "a\nb\nc\nfooter\n\n\n", 2},
		{"only truncation", "top\na\nb\nc\nfooter", "top\nb\nc\nfooter", 0},
		{"clear between fixed rows", "top\nlong old answer\nfooter", "top\nx\nfooter", 0},
		{"unchanged", "top\na\nfooter", "top\na\nfooter", 0},
		{"redraw", "top\nphase 8/9\nfooter", "top\nphase 9/9\nfooter", 1},
		{"insertion before footer", "top\na\nfooter", "top\na\n插入\nfooter", 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := capturedOutputRunesAdded(tc.before, tc.after); got != tc.added {
				t.Errorf("capturedOutputRunesAdded(%q, %q) = %d, want %d", tc.before, tc.after, got, tc.added)
			}
		})
	}
}

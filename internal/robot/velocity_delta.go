package robot

import (
	"strings"
	"unicode/utf8"
)

// capturedOutputRunesAdded estimates new visible output between two captures.
// Line-boundary overlap distinguishes a rolling viewport from a clear/reset;
// an unrelated shrinking capture establishes a new baseline without inventing
// output. Same-size redraws still count changed text, but ANSI-only repainting
// has already been stripped by the caller.
func capturedOutputRunesAdded(previous, current string) int {
	if strings.HasPrefix(current, previous) {
		return utf8.RuneCountInString(current[len(previous):])
	}
	// A TUI may scroll only the transcript between a fixed header and
	// footer. Strip identical whole rows at the edges before looking for
	// overlap in the moving region. Partial matching lines are redraws.
	for len(previous) > 0 && len(current) > 0 {
		end := strings.IndexByte(previous, '\n') + 1
		if end == 0 || !strings.HasPrefix(current, previous[:end]) {
			break
		}
		previous, current = previous[end:], current[end:]
	}
	for len(previous) > 0 && len(current) > 0 {
		oldStart := strings.LastIndexByte(previous[:len(previous)-1], '\n') + 1
		newStart := strings.LastIndexByte(current[:len(current)-1], '\n') + 1
		if previous[oldStart:] != current[newStart:] {
			break
		}
		previous, current = previous[:oldStart], current[:newStart]
	}
	if strings.HasPrefix(current, previous) {
		return utf8.RuneCountInString(current[len(previous):])
	}
	for start := 0; start < len(previous); {
		newline := strings.IndexByte(previous[start:], '\n')
		if newline < 0 {
			break
		}
		start += newline + 1
		if start < len(previous) && strings.HasPrefix(current, previous[start:]) {
			return utf8.RuneCountInString(current[len(previous)-start:])
		}
	}
	oldRunes, newRunes := []rune(previous), []rune(current)
	if len(newRunes) < len(oldRunes) {
		return 0
	}
	prefix := 0
	for prefix < len(oldRunes) && oldRunes[prefix] == newRunes[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldRunes)-prefix &&
		oldRunes[len(oldRunes)-1-suffix] == newRunes[len(newRunes)-1-suffix] {
		suffix++
	}
	return len(newRunes) - prefix - suffix
}

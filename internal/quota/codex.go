package quota

import "regexp"

// Preserve the Codex preflight classifier's established limit recognition.
// Passive quota scans additionally require a current provider error frame.
var codexUsageLimitPattern = regexp.MustCompile("(?i)\\b(?:rate[\\s-]*limit(?:ed)?|limit[\\s-]*(?:exceeded|reached)|(?:hit|reached)\\s+your\\s+(?:usage|plan)\\s+limit|quota[\\s-]*(?:exceeded|exhausted|reached)|exceeded\\s+quota)\\b")

// DetectUsageLimit reports whether captured Codex output indicates an account
// usage, rate, or quota limit. The Codex preflight classifier uses this helper.
func DetectUsageLimit(output string) bool {
	return codexUsageLimitPattern.MatchString(output)
}

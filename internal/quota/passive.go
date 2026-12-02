package quota

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// ReadVisibleQuota observes this physical pane without opening menus or typing
// a command. A nil reading means its visible frame supplies no actionable
// evidence. It is not a measurement of zero usage.
func ReadVisibleQuota(ctx context.Context, pane tmux.Pane, provider Provider) (*QuotaInfo, error) {
	if provider == ProviderOmp {
		return &QuotaInfo{Provider: provider, FetchedAt: time.Now(), Unsupported: OmpQuotaUnsupported}, nil
	}
	sel, err := tmux.ParsePaneSelector(pane.ID)
	if err != nil || sel.Kind != tmux.PaneSelectorID || pane.ID != "%"+strconv.Itoa(sel.Index) {
		return nil, fmt.Errorf("invalid physical pane ID %q", pane.ID)
	}
	output, err := tmux.CapturePaneVisibleContext(ctx, pane.ID)
	if err != nil {
		return nil, err
	}
	kind := pane.Type.Canonical()
	if agent.BackgroundJobCount(output, kind, pane.Width) > 0 || agent.HasTrailingShellExitPrompt(output) {
		return nil, nil
	}
	if kind == tmux.AgentClaude {
		if frame := agent.ClaudeUsageOverlay(output, pane.Width); frame != "" {
			// An open usage panel supplies percentages, not a hard refusal.
			// Ignore unrelated transcript above it and any unlabeled percentages.
			return claudeOverlayQuota(frame), nil
		}
	}
	if _, blocked := agent.DetectInteractiveGate(output, pane.Width); blocked {
		return nil, nil
	}
	if ratelimit.LiveRateLimitBanner(output, kind, pane.Width) != "" {
		return &QuotaInfo{Provider: provider, FetchedAt: time.Now(), IsLimited: true}, nil
	}
	return nil, nil
}

// Match a labeled provider quota meter (possibly on the next row). Requiring
// "used" keeps remaining percentages and context occupancy out of rotation.
var claudeOverlayMeter = regexp.MustCompile(`(?im)^[ \t│]*(current session|current week(?: \([^()\n]+\))?|weekly limit)[ \t:│]*\n?[ \t│▉-▏█░▒▓▰▱ ━─]*([0-9]+(?:\.[0-9]+)?)%[ \t]+used[ \t│]*$`)

func claudeOverlayQuota(frame string) *QuotaInfo {
	var info *QuotaInfo
	for _, match := range claudeOverlayMeter.FindAllStringSubmatch(frame, -1) {
		used, err := strconv.ParseFloat(match[2], 64)
		if err != nil || used > 100 {
			continue
		}
		if info == nil {
			info = &QuotaInfo{Provider: ProviderClaude, FetchedAt: time.Now()}
		}
		switch label := strings.ToLower(match[1]); {
		case label == "current session":
			info.SessionUsage = used
		case strings.Contains(label, "sonnet"):
			info.SonnetUsage = used
		default:
			info.WeeklyUsage = max(info.WeeklyUsage, used)
		}
	}
	return info
}

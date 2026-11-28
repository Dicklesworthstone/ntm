package robot

import (
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/config"
)

// =============================================================================
// contextUsageForPane tests
// =============================================================================

func TestContextUsageForPane(t *testing.T) {

	tests := []struct {
		name   string
		usage  map[string]float64
		paneID string
		want   float64
	}{
		{"nil map", nil, "%41", 0},
		{"empty map", map[string]float64{}, "%41", 0},
		{"key exists", map[string]float64{"%41": 45.5, "%51": 80.0}, "%41", 45.5},
		{"other window", map[string]float64{"%41": 45.5, "%51": 80.0}, "%51", 80.0},
		{"key missing", map[string]float64{"%41": 45.5}, "%51", 0},
		{"zero value exists", map[string]float64{"%0": 0.0}, "%0", 0},
		{"missing identity", map[string]float64{"%41": 45.5}, "", 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := contextUsageForPane(tc.usage, tc.paneID)
			if got != tc.want {
				t.Errorf("contextUsageForPane(_, %q) = %f, want %f", tc.paneID, got, tc.want)
			}
		})
	}
}

func TestNewAgentScorerFromConfig_HonorsExplicitZeroWeight(t *testing.T) {
	cfg := config.Default()
	cfg.Routing.ContextWeight = 0.0
	cfg.Routing.StateWeight = 0.8
	cfg.Routing.RecencyWeight = 0.2

	scorer := NewAgentScorerFromConfig(cfg)
	if scorer.config.ContextWeight != 0.0 {
		t.Fatalf("ContextWeight = %f, want 0.0", scorer.config.ContextWeight)
	}
	if scorer.config.StateWeight != 0.8 {
		t.Fatalf("StateWeight = %f, want 0.8", scorer.config.StateWeight)
	}
	if scorer.config.RecencyWeight != 0.2 {
		t.Fatalf("RecencyWeight = %f, want 0.2", scorer.config.RecencyWeight)
	}
}

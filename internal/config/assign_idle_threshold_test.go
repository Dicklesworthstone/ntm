package config

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestAssignIdleThresholdDuration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"empty uses default", "", DefaultAssignIdleThreshold},
		{"whitespace uses default", "  ", DefaultAssignIdleThreshold},
		{"explicit minutes", "15m", 15 * time.Minute},
		{"explicit seconds", "300s", 300 * time.Second},
		{"legacy 120s tuning still honored", "120s", 120 * time.Second},
		{"invalid falls back to default", "banana", DefaultAssignIdleThreshold},
		{"zero falls back to default", "0s", DefaultAssignIdleThreshold},
		{"negative falls back to default", "-5m", DefaultAssignIdleThreshold},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := AssignConfig{IdleThreshold: tt.raw}
			if got := cfg.IdleThresholdDuration(); got != tt.want {
				t.Errorf("IdleThresholdDuration(%q) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestDefaultAssignIdleThresholdIsGenerous(t *testing.T) {
	t.Parallel()
	// GH#238: the historical 120s window falsely failed healthy agents that
	// were silent while an external subprocess ran (review CLIs, long builds,
	// remote verification), then injected a second prompt mid-task. The
	// default must stay comfortably above realistic silent stretches.
	if DefaultAssignIdleThreshold < 10*time.Minute {
		t.Errorf("DefaultAssignIdleThreshold = %v, want >= 10m", DefaultAssignIdleThreshold)
	}
}

func TestValidateAssignConfigIdleThreshold(t *testing.T) {
	t.Parallel()
	if err := ValidateAssignConfig(&AssignConfig{}); err != nil {
		t.Errorf("empty idle_threshold must validate, got %v", err)
	}
	if err := ValidateAssignConfig(&AssignConfig{IdleThreshold: "15m"}); err != nil {
		t.Errorf("valid idle_threshold rejected: %v", err)
	}
	if err := ValidateAssignConfig(&AssignConfig{IdleThreshold: "banana"}); err == nil {
		t.Error("invalid idle_threshold must be rejected")
	}
	if err := ValidateAssignConfig(&AssignConfig{IdleThreshold: "-2m"}); err == nil {
		t.Error("negative idle_threshold must be rejected")
	}
	if err := ValidateAssignConfig(nil); err != nil {
		t.Errorf("nil config must validate, got %v", err)
	}
}

func TestAssignIdleThresholdConfigShowGetDiff(t *testing.T) {
	t.Parallel()

	cfg := Default()
	cfg.Assign.IdleThreshold = "20m"

	var buf bytes.Buffer
	if err := Print(cfg, &buf); err != nil {
		t.Fatalf("Print(cfg): %v", err)
	}
	rendered := buf.String()
	assignIdx := strings.Index(rendered, "\n[assign]\n")
	if assignIdx < 0 {
		t.Fatalf("Print output missing [assign] section:\n%s", rendered)
	}
	rest := rendered[assignIdx+len("\n[assign]\n"):]
	nextSection := strings.Index(rest, "\n[")
	assignSection := rest
	if nextSection >= 0 {
		assignSection = rest[:nextSection]
	}
	if !strings.Contains(assignSection, `idle_threshold = "20m"`) {
		t.Fatalf("[assign] section in config show omitted idle_threshold:\n%s", assignSection)
	}

	got, err := GetValue(cfg, "assign.idle_threshold")
	if err != nil {
		t.Fatalf("GetValue(assign.idle_threshold): %v", err)
	}
	if got != "20m" {
		t.Fatalf("GetValue(assign.idle_threshold) = %#v, want %q", got, "20m")
	}

	diffs := Diff(cfg)
	foundDiff := false
	for _, d := range diffs {
		if d.Key == "assign.idle_threshold" {
			foundDiff = true
			if d.Current != "20m" {
				t.Fatalf("Diff assign.idle_threshold current = %#v, want %q", d.Current, "20m")
			}
		}
	}
	if !foundDiff {
		t.Fatalf("Diff(cfg) omitted assign.idle_threshold: %+v", diffs)
	}
}

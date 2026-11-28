package export

import (
	"bytes"
	"encoding/xml"
	"image/png"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

// Test helpers

func createTestEvents() []state.AgentEvent {
	now := time.Now()
	return []state.AgentEvent{
		{
			AgentID:   "cc_1",
			AgentType: state.AgentTypeClaude,
			SessionID: "testproject",
			State:     state.TimelineIdle,
			Timestamp: now.Add(-30 * time.Minute),
		},
		{
			AgentID:   "cc_1",
			AgentType: state.AgentTypeClaude,
			SessionID: "testproject",
			State:     state.TimelineWorking,
			Timestamp: now.Add(-25 * time.Minute),
		},
		{
			AgentID:   "cc_1",
			AgentType: state.AgentTypeClaude,
			SessionID: "testproject",
			State:     state.TimelineWaiting,
			Timestamp: now.Add(-10 * time.Minute),
		},
		{
			AgentID:   "cc_1",
			AgentType: state.AgentTypeClaude,
			SessionID: "testproject",
			State:     state.TimelineWorking,
			Timestamp: now.Add(-5 * time.Minute),
		},
		{
			AgentID:   "cod_1",
			AgentType: state.AgentTypeCodex,
			SessionID: "testproject",
			State:     state.TimelineIdle,
			Timestamp: now.Add(-30 * time.Minute),
		},
		{
			AgentID:   "cod_1",
			AgentType: state.AgentTypeCodex,
			SessionID: "testproject",
			State:     state.TimelineWorking,
			Timestamp: now.Add(-20 * time.Minute),
		},
		{
			AgentID:   "cod_1",
			AgentType: state.AgentTypeCodex,
			SessionID: "testproject",
			State:     state.TimelineError,
			Timestamp: now.Add(-8 * time.Minute),
		},
		{
			AgentID:   "gmi_1",
			AgentType: state.AgentTypeGemini,
			SessionID: "testproject",
			State:     state.TimelineWorking,
			Timestamp: now.Add(-15 * time.Minute),
		},
	}
}

// TestDefaultExportOptions verifies default options are sensible
func TestDefaultExportOptions(t *testing.T) {
	opts := DefaultExportOptions()

	t.Logf("Default options: Format=%s Width=%d Scale=%d", opts.Format, opts.Width, opts.Scale)

	if opts.Format != FormatSVG {
		t.Errorf("Expected default format SVG, got %s", opts.Format)
	}
	if opts.Width != 1200 {
		t.Errorf("Expected default width 1200, got %d", opts.Width)
	}
	if opts.Scale != 1 {
		t.Errorf("Expected default scale 1, got %d", opts.Scale)
	}
	if !opts.IncludeLegend {
		t.Error("Expected IncludeLegend to be true by default")
	}
	if !opts.IncludeMetadata {
		t.Error("Expected IncludeMetadata to be true by default")
	}
}

// TestDefaultTheme verifies theme colors are set
func TestDefaultTheme(t *testing.T) {
	theme := DefaultTheme()

	t.Logf("Default theme: Background=%s Working=%s", theme.BackgroundColor, theme.WorkingColor)

	if theme.BackgroundColor == "" {
		t.Error("BackgroundColor should not be empty")
	}
	if theme.WorkingColor == "" {
		t.Error("WorkingColor should not be empty")
	}
	if theme.ErrorColor == "" {
		t.Error("ErrorColor should not be empty")
	}
}

// TestLightTheme verifies light theme differs from default
func TestLightTheme(t *testing.T) {
	dark := DefaultTheme()
	light := LightTheme()

	t.Logf("Dark background: %s, Light background: %s", dark.BackgroundColor, light.BackgroundColor)

	if dark.BackgroundColor == light.BackgroundColor {
		t.Error("Light theme should have different background than dark theme")
	}
}

// TestNewTimelineExporter creates exporter with options
func TestNewTimelineExporter(t *testing.T) {
	opts := ExportOptions{
		Width: 800,
		Scale: 2,
	}

	exporter := NewTimelineExporter(opts)

	if exporter.options.Width != 800 {
		t.Errorf("Expected width 800, got %d", exporter.options.Width)
	}
	if exporter.options.Scale != 2 {
		t.Errorf("Expected scale 2, got %d", exporter.options.Scale)
	}
	// Theme should have been set to default
	if exporter.options.Theme.BackgroundColor == "" {
		t.Error("Theme should have been initialized with defaults")
	}
}

// TestNewTimelineExporter_Defaults applies defaults for zero values
func TestNewTimelineExporter_Defaults(t *testing.T) {
	opts := ExportOptions{} // All zero values

	exporter := NewTimelineExporter(opts)

	if exporter.options.Width != 1200 {
		t.Errorf("Expected default width 1200, got %d", exporter.options.Width)
	}
	if exporter.options.Scale != 1 {
		t.Errorf("Expected default scale 1, got %d", exporter.options.Scale)
	}
}

// TestExportSVG_Basic verifies basic SVG export
func TestExportSVG_Basic(t *testing.T) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.SessionName = "testproject"

	exporter := NewTimelineExporter(opts)
	data, err := exporter.ExportSVG(events)

	if err != nil {
		t.Fatalf("ExportSVG failed: %v", err)
	}

	t.Logf("Generated SVG: %d bytes", len(data))

	svgStr := string(data)

	// Verify SVG structure
	if !strings.HasPrefix(svgStr, "<?xml") {
		t.Error("SVG should start with XML declaration")
	}
	if !strings.Contains(svgStr, "<svg") {
		t.Error("SVG should contain <svg> element")
	}
	if !strings.Contains(svgStr, "</svg>") {
		t.Error("SVG should have closing </svg> tag")
	}

	// Verify content
	if !strings.Contains(svgStr, "cc_1") {
		t.Error("SVG should contain agent ID cc_1")
	}
	if !strings.Contains(svgStr, "cod_1") {
		t.Error("SVG should contain agent ID cod_1")
	}
	if !strings.Contains(svgStr, "testproject") {
		t.Error("SVG should contain session name")
	}
}

// TestExportSVG_EmptyEvents returns error for empty events
func TestExportSVG_EmptyEvents(t *testing.T) {
	opts := DefaultExportOptions()
	exporter := NewTimelineExporter(opts)

	_, err := exporter.ExportSVG([]state.AgentEvent{})

	if err == nil {
		t.Error("Expected error for empty events")
	}
	if !strings.Contains(err.Error(), "no events") {
		t.Errorf("Expected 'no events' error, got: %v", err)
	}
}

// TestExportSVG_LightTheme verifies light theme is applied
func TestExportSVG_LightTheme(t *testing.T) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.Theme = LightTheme()

	exporter := NewTimelineExporter(opts)
	data, err := exporter.ExportSVG(events)

	if err != nil {
		t.Fatalf("ExportSVG failed: %v", err)
	}

	svgStr := string(data)

	// Light theme should have white-ish background
	if !strings.Contains(svgStr, "#ffffff") {
		t.Error("Light theme SVG should contain white background color")
	}
}

// TestExportSVG_NoLegend omits legend when disabled
func TestExportSVG_NoLegend(t *testing.T) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.IncludeLegend = false

	exporter := NewTimelineExporter(opts)
	data, err := exporter.ExportSVG(events)

	if err != nil {
		t.Fatalf("ExportSVG failed: %v", err)
	}

	svgStr := string(data)

	// Legend should not appear
	if strings.Contains(svgStr, "Legend:") {
		t.Error("SVG should not contain legend when IncludeLegend=false")
	}
}

// TestExportSVG_NoMetadata omits metadata when disabled
func TestExportSVG_NoMetadata(t *testing.T) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.IncludeMetadata = false
	opts.SessionName = "testproject"

	exporter := NewTimelineExporter(opts)
	data, err := exporter.ExportSVG(events)

	if err != nil {
		t.Fatalf("ExportSVG failed: %v", err)
	}

	svgStr := string(data)

	// Should still have agent tracks but no title metadata
	if !strings.Contains(svgStr, "cc_1") {
		t.Error("SVG should still contain agent tracks")
	}
}

// TestExportSVG_TimeRange filters events by time
func TestExportSVG_TimeRange(t *testing.T) {
	events := createTestEvents()
	now := time.Now()

	opts := DefaultExportOptions()
	opts.Since = now.Add(-15 * time.Minute) // Only last 15 minutes

	exporter := NewTimelineExporter(opts)
	data, err := exporter.ExportSVG(events)

	if err != nil {
		t.Fatalf("ExportSVG failed: %v", err)
	}

	t.Logf("Time-filtered SVG: %d bytes", len(data))

	// SVG should still be valid
	svgStr := string(data)
	if !strings.Contains(svgStr, "<svg") {
		t.Error("SVG should still be valid with time filter")
	}
}

func TestPrepareData_TimeRangeFiltersAndSeedsPriorState(t *testing.T) {
	base := time.Date(2026, 5, 17, 12, 0, 0, 0, time.UTC)
	events := []state.AgentEvent{
		{
			AgentID:   "cc_1",
			AgentType: state.AgentTypeClaude,
			State:     state.TimelineIdle,
			Timestamp: base,
		},
		{
			AgentID:   "cc_1",
			AgentType: state.AgentTypeClaude,
			State:     state.TimelineWorking,
			Timestamp: base.Add(5 * time.Minute),
		},
		{
			AgentID:   "cc_1",
			AgentType: state.AgentTypeClaude,
			State:     state.TimelineWaiting,
			Timestamp: base.Add(20 * time.Minute),
		},
		{
			AgentID:   "cod_1",
			AgentType: state.AgentTypeCodex,
			State:     state.TimelineWorking,
			Timestamp: base.Add(25 * time.Minute),
		},
	}

	opts := DefaultExportOptions()
	opts.Since = base.Add(10 * time.Minute)
	opts.Until = base.Add(18 * time.Minute)
	exporter := NewTimelineExporter(opts)

	data := exporter.prepareData(events)
	if data.TotalEvents != 0 {
		t.Fatalf("TotalEvents = %d, want 0 in-range source events", data.TotalEvents)
	}
	if len(data.Agents) != 1 {
		t.Fatalf("expected only the seeded cc_1 track, got %d tracks", len(data.Agents))
	}
	track := data.Agents[0]
	if track.AgentID != "cc_1" {
		t.Fatalf("AgentID = %q, want cc_1", track.AgentID)
	}
	if len(track.Segments) != 1 {
		t.Fatalf("expected one seeded segment, got %d", len(track.Segments))
	}
	segment := track.Segments[0]
	if segment.State != state.TimelineWorking {
		t.Fatalf("seeded segment state = %s, want %s", segment.State, state.TimelineWorking)
	}
	if !segment.StartTime.Equal(opts.Since) || !segment.EndTime.Equal(opts.Until) {
		t.Fatalf("seeded segment range = %s..%s, want %s..%s", segment.StartTime, segment.EndTime, opts.Since, opts.Until)
	}
	if segment.XStart < float64(data.LeftMargin) || segment.XEnd > float64(data.LeftMargin+data.BarWidth) {
		t.Fatalf("segment coordinates outside bar: start %.1f end %.1f", segment.XStart, segment.XEnd)
	}
}

// TestExportPNG_Basic verifies basic PNG export
func TestExportPNG_Basic(t *testing.T) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.Format = FormatPNG
	opts.SessionName = "testproject"

	exporter := NewTimelineExporter(opts)
	data, err := exporter.ExportPNG(events)

	if err != nil {
		t.Fatalf("ExportPNG failed: %v", err)
	}

	t.Logf("Generated PNG: %d bytes", len(data))

	// Verify PNG structure
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("PNG decode failed: %v", err)
	}

	bounds := img.Bounds()
	t.Logf("PNG dimensions: %dx%d", bounds.Dx(), bounds.Dy())

	if bounds.Dx() != 1200 {
		t.Errorf("Expected width 1200, got %d", bounds.Dx())
	}
}

// TestExportPNG_Scale verifies scale multiplier
func TestExportPNG_Scale(t *testing.T) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.Format = FormatPNG
	opts.Width = 600
	opts.Scale = 2

	exporter := NewTimelineExporter(opts)
	data, err := exporter.ExportPNG(events)

	if err != nil {
		t.Fatalf("ExportPNG failed: %v", err)
	}

	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("PNG decode failed: %v", err)
	}

	bounds := img.Bounds()
	t.Logf("Scaled PNG dimensions: %dx%d", bounds.Dx(), bounds.Dy())

	// Width should be 600 * 2 = 1200
	if bounds.Dx() != 1200 {
		t.Errorf("Expected scaled width 1200, got %d", bounds.Dx())
	}
}

// TestExportPNG_EmptyEvents returns error for empty events
func TestExportPNG_EmptyEvents(t *testing.T) {
	opts := DefaultExportOptions()
	opts.Format = FormatPNG
	exporter := NewTimelineExporter(opts)

	_, err := exporter.ExportPNG([]state.AgentEvent{})

	if err == nil {
		t.Error("Expected error for empty events")
	}
}

// TestParseHexColor parses valid hex colors
func TestParseHexColor(t *testing.T) {
	tests := []struct {
		input string
		wantR uint8
		wantG uint8
		wantB uint8
	}{
		{"#ffffff", 255, 255, 255},
		{"#000000", 0, 0, 0},
		{"#a6e3a1", 166, 227, 161},
		{"ffffff", 255, 255, 255}, // Without # prefix
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			c := parseHexColor(tt.input)
			t.Logf("parseHexColor(%s) = RGBA(%d,%d,%d,%d)", tt.input, c.R, c.G, c.B, c.A)

			if c.R != tt.wantR || c.G != tt.wantG || c.B != tt.wantB {
				t.Errorf("parseHexColor(%s) = (%d,%d,%d), want (%d,%d,%d)",
					tt.input, c.R, c.G, c.B, tt.wantR, tt.wantG, tt.wantB)
			}
			if c.A != 255 {
				t.Errorf("Alpha should be 255, got %d", c.A)
			}
		})
	}
}

// TestParseHexColor_Invalid returns default for invalid input
func TestParseHexColor_Invalid(t *testing.T) {
	c := parseHexColor("invalid")
	t.Logf("parseHexColor(invalid) = RGBA(%d,%d,%d,%d)", c.R, c.G, c.B, c.A)

	// Should return gray fallback
	if c.R != 128 || c.G != 128 || c.B != 128 {
		t.Errorf("Invalid input should return gray, got (%d,%d,%d)", c.R, c.G, c.B)
	}
}

// TestGetAgentType detects agent types from IDs
func TestGetAgentType(t *testing.T) {
	exporter := NewTimelineExporter(DefaultExportOptions())

	tests := []struct {
		name     string
		agentID  string
		events   []state.AgentEvent
		expected string
	}{
		{name: "legacy claude prefix", agentID: "cc_1", expected: "claude"},
		{name: "legacy codex prefix", agentID: "cod_3", expected: "codex"},
		{name: "legacy gemini prefix", agentID: "gmi_2", expected: "gemini"},
		{name: "modern windsurf prefix", agentID: "ws_2", expected: "windsurf"},
		{name: "modern cursor prefix", agentID: "cursor_1", expected: "cursor"},
		{name: "event agent type wins", agentID: "agent_17", events: []state.AgentEvent{{AgentType: agent.AgentTypeOllama}}, expected: "ollama"},
		{name: "unknown fallback", agentID: "unknown_1", expected: "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := exporter.getAgentType(tt.agentID, tt.events)
			t.Logf("getAgentType(%s) = %s", tt.agentID, result)

			if result != tt.expected {
				t.Errorf("getAgentType(%s) = %s, want %s", tt.agentID, result, tt.expected)
			}
		})
	}
}

// TestGetStateColor returns correct colors for states
func TestGetStateColor(t *testing.T) {
	theme := DefaultTheme()
	exporter := NewTimelineExporter(ExportOptions{Theme: theme})

	tests := []struct {
		state    state.TimelineState
		expected string
	}{
		{state.TimelineIdle, theme.IdleColor},
		{state.TimelineWorking, theme.WorkingColor},
		{state.TimelineWaiting, theme.WaitingColor},
		{state.TimelineError, theme.ErrorColor},
		{state.TimelineStopped, theme.StoppedColor},
		{state.TimelineState("unknown-state"), theme.IdleColor}, // default branch
	}

	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			result := exporter.getStateColor(tt.state)
			t.Logf("getStateColor(%s) = %s", tt.state, result)

			if result != tt.expected {
				t.Errorf("getStateColor(%s) = %s, want %s", tt.state, result, tt.expected)
			}
		})
	}
}

// TestGetAgentColor returns correct colors for agent types
func TestGetAgentColor(t *testing.T) {
	theme := DefaultTheme()
	exporter := NewTimelineExporter(ExportOptions{Theme: theme})

	tests := []struct {
		agentType string
		expected  string
	}{
		{"claude", theme.ClaudeColor},
		{"codex", theme.CodexColor},
		{"gemini", theme.GeminiColor},
		{"cursor", theme.CursorColor},
		{"windsurf", theme.WindsurfColor},
		{"aider", theme.AiderColor},
		{"ollama", theme.OllamaColor},
		{"user", theme.UserColor},
		{"unknown", theme.TextColor}, // default branch
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			result := exporter.getAgentColor(tt.agentType)
			if result != tt.expected {
				t.Errorf("getAgentColor(%s) = %s, want %s", tt.agentType, result, tt.expected)
			}
		})
	}
}

// TestBuildSegments creates segments from events
func TestBuildSegments(t *testing.T) {
	exporter := NewTimelineExporter(DefaultExportOptions())

	now := time.Now()
	events := []state.AgentEvent{
		{
			AgentID:   "cc_1",
			State:     state.TimelineWorking,
			Timestamp: now.Add(-20 * time.Minute),
		},
		{
			AgentID:   "cc_1",
			State:     state.TimelineIdle,
			Timestamp: now.Add(-10 * time.Minute),
		},
	}

	timeStart := now.Add(-30 * time.Minute)
	timeEnd := now
	duration := timeEnd.Sub(timeStart)

	segments := exporter.buildSegments(events, timeStart, timeEnd, duration, 100, 1000)

	t.Logf("Built %d segments", len(segments))
	for i, seg := range segments {
		t.Logf("  Segment %d: State=%s Duration=%v XStart=%.1f Width=%.1f",
			i, seg.State, seg.Duration, seg.XStart, seg.Width)
	}

	// Should have 3 segments: idle (before first event), working, idle
	if len(segments) != 3 {
		t.Errorf("Expected 3 segments, got %d", len(segments))
	}

	// First segment should be idle (before first event)
	if segments[0].State != state.TimelineIdle {
		t.Errorf("First segment should be idle, got %s", segments[0].State)
	}

	// Second segment should be working
	if segments[1].State != state.TimelineWorking {
		t.Errorf("Second segment should be working, got %s", segments[1].State)
	}

	// Third segment should be idle
	if segments[2].State != state.TimelineIdle {
		t.Errorf("Third segment should be idle, got %s", segments[2].State)
	}
}

// TestPrepareData groups events by agent
func TestPrepareData(t *testing.T) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.SessionName = "testproject"

	exporter := NewTimelineExporter(opts)
	data := exporter.prepareData(events)

	t.Logf("Prepared data: %d agents, %d total events", len(data.Agents), data.TotalEvents)
	for _, agent := range data.Agents {
		t.Logf("  Agent %s: %d segments, color=%s", agent.AgentID, len(agent.Segments), agent.Color)
	}

	if len(data.Agents) != 3 {
		t.Errorf("Expected 3 agents, got %d", len(data.Agents))
	}

	if data.TotalEvents != len(events) {
		t.Errorf("Expected %d total events, got %d", len(events), data.TotalEvents)
	}

	if data.SessionName != "testproject" {
		t.Errorf("Expected session name 'testproject', got '%s'", data.SessionName)
	}
}

func TestExportSVG_EscapesXSSCommentsColorsAndZeroDuration(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)
	events := []state.AgentEvent{
		{
			SessionID: "sess<script>alert(1)</script>",
			AgentID:   "cc_1---><script>evil()</script>",
			AgentType: "claude",
			State:     state.TimelineWorking,
			Timestamp: ts,
		},
	}
	opts := DefaultExportOptions()
	opts.SessionName = "sess<script>alert(1)</script>"
	opts.Theme = ExportTheme{
		BackgroundColor: "#111111; } </style><script>x</script>",
		TextColor:       "#ffffff",
		AxisColor:       "#aaaaaa",
		WorkingColor:    "#00ff00",
		WaitingColor:    "#ffff00",
		IdleColor:       "#888888",
		ErrorColor:      "#ff0000",
		StoppedColor:    "#333333",
	}
	exporter := NewTimelineExporter(opts)
	svgBytes, err := exporter.ExportSVG(events)
	if err != nil {
		t.Fatalf("ExportSVG failed: %v", err)
	}
	svg := string(svgBytes)
	if strings.Contains(svg, "<script>") {
		t.Fatalf("SVG contains unescaped <script> tag:\n%s", svg)
	}
	if strings.Contains(svg, "NaN") {
		t.Fatalf("SVG contains NaN coordinates on single-timestamp timeline:\n%s", svg)
	}
	if strings.Contains(svg, "</style><script>") {
		t.Fatalf("SVG allowed CSS/style breakout via theme color:\n%s", svg)
	}
	if !strings.Contains(svg, "<!-- Agent: cc_1- - -&gt;") {
		t.Fatalf("SVG agent comment missing sanitized triple-hyphen sequence:\n%s", svg)
	}
	// Verify every XML comment is well-formed (no "--", no trailing "-") and the entire SVG parses as valid XML 1.0.
	dec := xml.NewDecoder(bytes.NewReader(svgBytes))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("exported SVG is not valid XML: %v\n%s", err, svg)
		}
		if comment, ok := tok.(xml.Comment); ok {
			body := string(comment)
			if strings.Contains(body, "--") || strings.HasSuffix(body, "-") {
				t.Fatalf("invalid XML comment %q in exported SVG", body)
			}
		}
	}
}

func TestExportPNG_RejectsOversizedDimensions(t *testing.T) {
	t.Parallel()
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.Format = FormatPNG
	opts.Width = 50000
	opts.Scale = 4
	exporter := NewTimelineExporter(opts)
	if _, err := exporter.ExportPNG(events); err == nil {
		t.Fatal("expected ExportPNG to reject dimensions exceeding pixel safety limit")
	}
}

// BenchmarkExportSVG measures SVG export performance
func BenchmarkExportSVG(b *testing.B) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	exporter := NewTimelineExporter(opts)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := exporter.ExportSVG(events)
		if err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkExportPNG measures PNG export performance
func BenchmarkExportPNG(b *testing.B) {
	events := createTestEvents()
	opts := DefaultExportOptions()
	opts.Format = FormatPNG
	exporter := NewTimelineExporter(opts)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := exporter.ExportPNG(events)
		if err != nil {
			b.Fatal(err)
		}
	}
}

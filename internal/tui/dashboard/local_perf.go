package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/tui/components"
)

type tokenEvent struct {
	At     time.Time
	Tokens int
}

// localPerfTracker tracks best-effort performance metrics for "local" agents
// (currently: Ollama panes). The inputs are pane output deltas and prompt history
// timestamps, so these metrics are estimates rather than ground truth.
type localPerfTracker struct {
	window time.Duration

	events []tokenEvent
	total  int

	pendingPromptTimes []time.Time

	latencySum   time.Duration
	latencyCount int

	lastTPS     float64
	lastLatency time.Duration
	avgLatency  time.Duration

	// TPSHistory stores recent tokens-per-second samples for sparkline rendering.
	// Updated on each addOutputDelta call. Capped at 30 entries.
	TPSHistory []float64

	springs *components.SpringManager
}

func newLocalPerfTracker(window time.Duration) *localPerfTracker {
	if window <= 0 {
		window = 10 * time.Second
	}
	return &localPerfTracker{
		window:  window,
		springs: components.NewSpringManager(),
	}
}

const maxPendingPromptTimes = 128

func (t *localPerfTracker) addPrompt(ts time.Time) {
	if ts.IsZero() {
		return
	}
	t.pendingPromptTimes = append(t.pendingPromptTimes, ts)
	if len(t.pendingPromptTimes) > maxPendingPromptTimes {
		t.pendingPromptTimes = append([]time.Time(nil), t.pendingPromptTimes[len(t.pendingPromptTimes)-maxPendingPromptTimes:]...)
	}
}

func (t *localPerfTracker) addOutputDelta(at time.Time, deltaTokens int) {
	if at.IsZero() || deltaTokens <= 0 {
		return
	}

	t.events = append(t.events, tokenEvent{At: at, Tokens: deltaTokens})
	t.total += deltaTokens
	t.prune(at)
	t.lastTPS = t.tokensPerSecond(at)

	// Record TPS sample for sparkline display (capped at 30 entries)
	t.TPSHistory = append(t.TPSHistory, t.lastTPS)
	if len(t.TPSHistory) > 30 {
		t.TPSHistory = t.TPSHistory[len(t.TPSHistory)-30:]
	}
	t.syncAnimatedTPSHistory()

	// First-token latency: when we see the first output delta after a prompt timestamp.
	if len(t.pendingPromptTimes) > 0 {
		ts := t.pendingPromptTimes[0]
		if !ts.IsZero() && at.After(ts) {
			lat := at.Sub(ts)
			t.pendingPromptTimes = t.pendingPromptTimes[1:]
			t.lastLatency = lat
			t.latencySum += lat
			t.latencyCount++
			t.avgLatency = time.Duration(int64(t.latencySum) / int64(t.latencyCount))
		}
	}
}

func (t *localPerfTracker) prune(now time.Time) {
	if len(t.events) == 0 {
		return
	}
	cutoff := now.Add(-t.window)

	keep := 0
	for ; keep < len(t.events); keep++ {
		if t.events[keep].At.After(cutoff) {
			break
		}
	}
	if keep == 0 {
		return
	}
	t.events = append([]tokenEvent(nil), t.events[keep:]...)
}

func (t *localPerfTracker) tokensPerSecond(at time.Time) float64 {
	if len(t.events) == 0 {
		return 0
	}

	sum := 0
	oldest := t.events[0].At
	for _, ev := range t.events {
		sum += ev.Tokens
		if ev.At.Before(oldest) {
			oldest = ev.At
		}
	}

	span := at.Sub(oldest)
	if span <= 0 {
		span = t.window
	}
	if span > t.window {
		span = t.window
	}

	sec := span.Seconds()
	if sec <= 0.25 {
		sec = 0.25
	}
	return float64(sum) / sec
}

func (t *localPerfTracker) snapshot() (tps float64, total int, lastLatency time.Duration, avgLatency time.Duration) {
	return t.animatedLastTPS(), t.total, t.lastLatency, t.avgLatency
}

func (t *localPerfTracker) syncAnimatedTPSHistory() {
	if t == nil || t.springs == nil {
		return
	}

	for i, value := range t.TPSHistory {
		key := fmt.Sprintf("tps:%d", i)
		if !t.springs.Has(key) {
			t.springs.SetImmediate(key, value)
			continue
		}
		t.springs.SetWithParams(key, value, 8.0, 0.5)
	}
}

func (t *localPerfTracker) tick() {
	if t == nil || t.springs == nil {
		return
	}
	t.springs.Tick()
}

func (t *localPerfTracker) isAnimating() bool {
	return t != nil && t.springs != nil && t.springs.IsAnimating()
}

func (t *localPerfTracker) animatedTPSHistory() []float64 {
	if t == nil || len(t.TPSHistory) == 0 {
		return nil
	}
	if t.springs == nil {
		return append([]float64(nil), t.TPSHistory...)
	}

	history := make([]float64, len(t.TPSHistory))
	for i, value := range t.TPSHistory {
		key := fmt.Sprintf("tps:%d", i)
		if t.springs.Has(key) {
			history[i] = t.springs.Get(key)
			continue
		}
		history[i] = value
	}
	return history
}

func (t *localPerfTracker) animatedLastTPS() float64 {
	if t == nil || len(t.TPSHistory) == 0 || t.springs == nil {
		return t.lastTPS
	}
	key := fmt.Sprintf("tps:%d", len(t.TPSHistory)-1)
	if t.springs.Has(key) {
		return t.springs.Get(key)
	}
	return t.lastTPS
}

func (m *Model) ensureLocalPerfTracker(paneID string) *localPerfTracker {
	if paneID == "" {
		return nil
	}
	if m.localPerfByPaneID == nil {
		m.localPerfByPaneID = make(map[string]*localPerfTracker)
	}
	tr := m.localPerfByPaneID[paneID]
	if tr == nil {
		tr = newLocalPerfTracker(10 * time.Second)
		m.localPerfByPaneID[paneID] = tr
	}
	return tr
}

func (m *Model) tickLocalPerfAnimations() {
	if m == nil {
		return
	}
	for _, tracker := range m.localPerfByPaneID {
		if tracker != nil {
			tracker.tick()
		}
	}
}

func (m Model) localPerfAnimating() bool {
	for _, tracker := range m.localPerfByPaneID {
		if tracker != nil && tracker.isAnimating() {
			return true
		}
	}
	return false
}

type ollamaPSResponse struct {
	Models []ollamaPSModel `json:"models"`
}

type ollamaPSModel struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	SizeVRAM int64  `json:"size_vram"`
}

var (
	localPerfHTTPClientOnce sync.Once
	localPerfHTTPClient     *http.Client
)

func getLocalPerfHTTPClient() *http.Client {
	localPerfHTTPClientOnce.Do(func() {
		var transport *http.Transport
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			transport = dt.Clone()
		} else {
			transport = &http.Transport{}
		}
		defaultProxy := transport.Proxy
		transport.Proxy = func(req *http.Request) (*url.URL, error) {
			if req != nil && req.URL != nil {
				h := strings.ToLower(strings.TrimSpace(req.URL.Hostname()))
				if h == "localhost" {
					return nil, nil
				}
				if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
					return nil, nil
				}
			}
			if defaultProxy != nil {
				return defaultProxy(req)
			}
			return nil, nil
		}
		localPerfHTTPClient = &http.Client{
			Timeout:   750 * time.Millisecond,
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	})
	return localPerfHTTPClient
}

func normalizeOllamaPerfHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", fmt.Errorf("missing host")
	}
	if !strings.Contains(host, "://") {
		if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		host = "http://" + host
	}
	parsed, err := url.Parse(host)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Opaque != "" {
		return "", fmt.Errorf("invalid ollama host")
	}
	if parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(host, "?#") {
		return "", fmt.Errorf("invalid ollama host: credentials, query, or fragment not allowed")
	}
	return strings.ToLower(parsed.Scheme) + "://" + parsed.Host + strings.TrimSuffix(parsed.EscapedPath(), "/"), nil
}

func ollamaHostFromEnv() string {
	host := strings.TrimSpace(os.Getenv("NTM_OLLAMA_HOST"))
	if host == "" {
		host = strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	}
	if host == "" {
		host = "http://127.0.0.1:11434"
	}
	normalized, err := normalizeOllamaPerfHost(host)
	if err != nil {
		return ""
	}
	return normalized
}

func fetchOllamaPS(ctx context.Context, host string) (map[string]int64, error) {
	normalized, err := normalizeOllamaPerfHost(host)
	if err != nil {
		return nil, err
	}

	psURL := normalized + "/api/ps"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, psURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := getLocalPerfHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("ollama /api/ps: status %s", resp.Status)
	}

	var ps ollamaPSResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10*1024*1024)).Decode(&ps); err != nil {
		return nil, err
	}

	out := make(map[string]int64, len(ps.Models))
	for _, model := range ps.Models {
		name := strings.TrimSpace(model.Name)
		if name == "" {
			continue
		}
		mem := model.SizeVRAM
		if mem <= 0 {
			mem = model.Size
		}
		out[name] = mem
	}
	return out, nil
}

// OllamaPSResultMsg is the result of fetching Ollama PS data.
type OllamaPSResultMsg struct {
	Memory map[string]int64
	Err    error
}

func fetchOllamaPSCmd(host string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
		defer cancel()
		mem, err := fetchOllamaPS(ctx, host)
		return OllamaPSResultMsg{Memory: mem, Err: err}
	}
}

func isLocalAgentType(agentType string) bool {
	return strings.EqualFold(agentType, string(agent.AgentTypeOllama))
}

func (m *Model) refreshOllamaPSIfNeeded(now time.Time) tea.Cmd {
	if m.fetchingOllamaPS {
		return nil
	}

	// Only refresh occasionally
	if !m.lastOllamaPSFetch.IsZero() && now.Sub(m.lastOllamaPSFetch) < 5*time.Second {
		return nil
	}

	m.fetchingOllamaPS = true
	m.lastOllamaPSFetch = now
	host := ollamaHostFromEnv()

	return fetchOllamaPSCmd(host)
}

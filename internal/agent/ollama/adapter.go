// Package ollama provides an adapter for communicating with local Ollama instances.
// It enables NTM to use local LLMs for agent operations.
package ollama

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Default Ollama settings
const (
	DefaultHost    = "http://localhost:11434"
	DefaultTimeout = 120 * time.Second
)

// Common errors
var (
	ErrNotConnected          = errors.New("not connected to Ollama")
	ErrConnectionFailed      = errors.New("failed to connect to Ollama")
	ErrModelNotFound         = errors.New("model not found")
	ErrContextLengthExceeded = errors.New("context length exceeded")
	ErrGPUMemoryExhausted    = errors.New("GPU memory exhausted")
	ErrPullFailed            = errors.New("model pull failed")
	ErrDeleteFailed          = errors.New("model delete failed")
	ErrStreamClosed          = errors.New("response stream closed")
)

// AgentBackend defines the interface for LLM agent backends.
// This allows NTM to interact with different LLM providers uniformly.
type AgentBackend interface {
	// Connect establishes a connection to the backend
	Connect(host string) error

	// SendPrompt sends a prompt and returns the complete response
	SendPrompt(ctx context.Context, prompt string) (*Response, error)

	// StreamResponse sends a prompt and returns a channel of tokens
	StreamResponse(ctx context.Context, prompt string) (<-chan Token, error)

	// ListModels returns available models
	ListModels(ctx context.Context) ([]Model, error)

	// PullModel downloads a model
	PullModel(ctx context.Context, name string) error

	// PullModelWithProgress downloads a model and streams progress updates.
	PullModelWithProgress(ctx context.Context, name string, onProgress func(ModelPullProgress)) error

	// DeleteModel removes a local model.
	DeleteModel(ctx context.Context, name string) error

	// Close releases any resources
	Close() error
}

// Response represents a complete LLM response
type Response struct {
	Content      string        `json:"content"`
	Model        string        `json:"model"`
	Done         bool          `json:"done"`
	TotalTokens  int           `json:"total_tokens,omitempty"`
	PromptTokens int           `json:"prompt_tokens,omitempty"`
	OutputTokens int           `json:"output_tokens,omitempty"`
	Duration     time.Duration `json:"duration,omitempty"`
}

// Token represents a single token from a streaming response
type Token struct {
	Content string `json:"content"`
	Done    bool   `json:"done"`
	Error   error  `json:"-"`
}

// Model represents an available Ollama model
type Model struct {
	Name       string       `json:"name"`
	Size       int64        `json:"size"`
	Digest     string       `json:"digest"`
	ModifiedAt time.Time    `json:"modified_at"`
	Details    ModelDetails `json:"details,omitempty"`
}

// ModelDetails contains additional model metadata
type ModelDetails struct {
	Format            string   `json:"format,omitempty"`
	Family            string   `json:"family,omitempty"`
	Families          []string `json:"families,omitempty"`
	ParameterSize     string   `json:"parameter_size,omitempty"`
	QuantizationLevel string   `json:"quantization_level,omitempty"`
}

// ModelPullProgress represents a single pull progress update from Ollama.
type ModelPullProgress struct {
	Status    string `json:"status"`
	Digest    string `json:"digest,omitempty"`
	Total     int64  `json:"total,omitempty"`
	Completed int64  `json:"completed,omitempty"`
	Done      bool   `json:"done,omitempty"`
}

// Adapter implements AgentBackend for Ollama
type Adapter struct {
	mu        sync.RWMutex
	host      string
	client    *http.Client
	model     string // Current model to use
	connected bool
}

func isLoopbackHostname(host string) bool {
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

var (
	sharedOllamaTransportOnce sync.Once
	sharedOllamaTransport     atomic.Pointer[http.Transport]
)

func getOllamaHTTPTransport() *http.Transport {
	sharedOllamaTransportOnce.Do(func() {
		dialer := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		var transport *http.Transport
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			transport = dt.Clone()
		} else {
			transport = &http.Transport{}
		}
		defaultProxy := transport.Proxy
		transport.Proxy = func(req *http.Request) (*url.URL, error) {
			if req != nil && req.URL != nil && isLoopbackHostname(req.URL.Hostname()) {
				return nil, nil
			}
			if defaultProxy != nil {
				return defaultProxy(req)
			}
			return nil, nil
		}
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if isLoopbackHostname(host) {
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				var lastErr error
				for _, ipAddr := range ips {
					if !ipAddr.IP.IsLoopback() {
						return nil, fmt.Errorf("ollama loopback host %q resolved to non-loopback address %s", host, ipAddr.IP)
					}
					conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
					if dialErr == nil {
						return conn, nil
					}
					lastErr = dialErr
				}
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, fmt.Errorf("no loopback addresses resolved for %q", host)
			}
			return dialer.DialContext(ctx, network, addr)
		}
		sharedOllamaTransport.Store(transport)
	})
	return sharedOllamaTransport.Load()
}

func newOllamaHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   DefaultTimeout,
		Transport: getOllamaHTTPTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// NewAdapter creates a new Ollama adapter with default settings
func NewAdapter() *Adapter {
	return &Adapter{
		client: newOllamaHTTPClient(),
	}
}

func redactRawURL(raw string) string {
	if p, err := url.Parse(raw); err == nil {
		return p.Redacted()
	}
	if schemeIdx := strings.Index(raw, "://"); schemeIdx >= 0 {
		rest := raw[schemeIdx+3:]
		if atIdx := strings.Index(rest, "@"); atIdx >= 0 {
			slashIdx := strings.IndexAny(rest, "/?#")
			if slashIdx < 0 || atIdx < slashIdx {
				return raw[:schemeIdx+3] + "REDACTED@" + rest[atIdx+1:]
			}
		}
	}
	return raw
}

// Connect establishes a connection to the Ollama server
func (a *Adapter) Connect(host string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		host = DefaultHost
	}

	// Normalize host URL (wrap bare IPv6 literals like "::1" in brackets)
	if !strings.Contains(host, "://") {
		if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		host = "http://" + host
	}
	parsed, err := url.Parse(host)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Opaque != "" {
		return fmt.Errorf("%w: invalid host URL %q", ErrConnectionFailed, redactRawURL(host))
	}
	if parsed.User != nil {
		return fmt.Errorf("%w: host URL %q must not contain credentials", ErrConnectionFailed, parsed.Redacted())
	}
	if parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(host, "?#") {
		return fmt.Errorf("%w: host URL %q must not contain query or fragment", ErrConnectionFailed, parsed.Redacted())
	}
	host = strings.ToLower(parsed.Scheme) + "://" + parsed.Host + strings.TrimSuffix(parsed.EscapedPath(), "/")

	// Test connection with a simple API call
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", host+"/api/tags", nil)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrConnectionFailed, err)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v (is Ollama running at %s?)", ErrConnectionFailed, err, host)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: server returned %d", ErrConnectionFailed, resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	a.mu.Lock()
	a.host = host
	a.connected = true
	a.mu.Unlock()
	return nil
}

// Host returns the current Ollama host
func (a *Adapter) Host() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.host
}

// ollamaGenerateRequest is the request body for /api/generate
type ollamaGenerateRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	Stream bool   `json:"stream"`
}

// ollamaChatRequest is the request body for /api/chat
type ollamaChatRequest struct {
	Model    string        `json:"model"`
	Messages []ChatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
}

// ChatMessage represents a message in a chat conversation
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ollamaGenerateResponse is the response from /api/generate
type ollamaGenerateResponse struct {
	Model              string `json:"model"`
	Response           string `json:"response"`
	Done               bool   `json:"done"`
	Context            []int  `json:"context,omitempty"`
	TotalDuration      int64  `json:"total_duration,omitempty"`
	LoadDuration       int64  `json:"load_duration,omitempty"`
	PromptEvalCount    int    `json:"prompt_eval_count,omitempty"`
	PromptEvalDuration int64  `json:"prompt_eval_duration,omitempty"`
	EvalCount          int    `json:"eval_count,omitempty"`
	EvalDuration       int64  `json:"eval_duration,omitempty"`
}

// ollamaTagsResponse is the response from /api/tags
type ollamaTagsResponse struct {
	Models []ollamaModel `json:"models"`
}

// ollamaModel is a model entry from /api/tags
type ollamaModel struct {
	Name       string       `json:"name"`
	Size       int64        `json:"size"`
	Digest     string       `json:"digest"`
	ModifiedAt time.Time    `json:"modified_at"`
	Details    ModelDetails `json:"details"`
}

// ollamaPullRequest is the request body for /api/pull
type ollamaPullRequest struct {
	Name   string `json:"name"`
	Stream bool   `json:"stream"`
}

// ollamaDeleteRequest is the request body for /api/delete
type ollamaDeleteRequest struct {
	Name string `json:"name"`
}

// ollamaPullResponse is a streaming response from /api/pull
type ollamaPullResponse struct {
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Digest    string `json:"digest,omitempty"`
	Total     int64  `json:"total,omitempty"`
	Completed int64  `json:"completed,omitempty"`
}

const maxOllamaPullStreamBytes = 16 << 20 // 16 MiB cap for pull NDJSON progress metadata

// ListModels returns all available models on the Ollama server
func (a *Adapter) ListModels(ctx context.Context) ([]Model, error) {
	a.mu.RLock()
	if !a.connected {
		a.mu.RUnlock()
		return nil, ErrNotConnected
	}
	host := a.host
	a.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, "GET", host+"/api/tags", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, a.classifyError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, a.parseErrorResponse(resp)
	}

	var tagsResp ollamaTagsResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10*1024*1024)).Decode(&tagsResp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	models := make([]Model, len(tagsResp.Models))
	for i, m := range tagsResp.Models {
		models[i] = Model(m)
	}

	return models, nil
}

// PullModel downloads a model from the Ollama registry
func (a *Adapter) PullModel(ctx context.Context, name string) error {
	return a.PullModelWithProgress(ctx, name, nil)
}

// PullModelWithProgress downloads a model from the Ollama registry and emits progress callbacks.
func (a *Adapter) PullModelWithProgress(ctx context.Context, name string, onProgress func(ModelPullProgress)) error {
	a.mu.RLock()
	if !a.connected {
		a.mu.RUnlock()
		return ErrNotConnected
	}
	host := a.host
	a.mu.RUnlock()

	reqBody := ollamaPullRequest{
		Name:   name,
		Stream: true,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", host+"/api/pull", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPullFailed, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return a.parseErrorResponse(resp)
	}

	// Read streaming response to completion (bounded to prevent unbounded metadata OOM)
	limitedBody := &io.LimitedReader{R: resp.Body, N: maxOllamaPullStreamBytes + 1}
	scanner := bufio.NewScanner(limitedBody)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var lastStatus string
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if limitedBody.N == 0 {
			return fmt.Errorf("%w: pull progress stream exceeded %d-byte limit", ErrPullFailed, maxOllamaPullStreamBytes)
		}

		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var pullResp ollamaPullResponse
		if err := json.Unmarshal(line, &pullResp); err != nil {
			continue // Skip malformed lines
		}
		if errMsg := strings.TrimSpace(pullResp.Error); errMsg != "" {
			return fmt.Errorf("%w: %s", ErrPullFailed, errMsg)
		}

		lastStatus = pullResp.Status
		done := pullResp.Status == "success" ||
			strings.Contains(strings.ToLower(pullResp.Status), "done") ||
			strings.Contains(strings.ToLower(pullResp.Status), "complete")
		if onProgress != nil {
			onProgress(ModelPullProgress{
				Status:    pullResp.Status,
				Digest:    pullResp.Digest,
				Total:     pullResp.Total,
				Completed: pullResp.Completed,
				Done:      done,
			})
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%w: stream error: %v", ErrPullFailed, err)
	}
	if limitedBody.N == 0 {
		return fmt.Errorf("%w: pull progress stream exceeded %d-byte limit", ErrPullFailed, maxOllamaPullStreamBytes)
	}

	if lastStatus == "" {
		return fmt.Errorf("%w: no valid response received from server", ErrPullFailed)
	}
	if lastStatus != "success" {
		// Some status messages indicate completion without "success"
		if !strings.Contains(strings.ToLower(lastStatus), "done") &&
			!strings.Contains(strings.ToLower(lastStatus), "complete") {
			return fmt.Errorf("%w: %s", ErrPullFailed, lastStatus)
		}
	}

	return nil
}

// DeleteModel removes a local model from Ollama.
func (a *Adapter) DeleteModel(ctx context.Context, name string) error {
	a.mu.RLock()
	if !a.connected {
		a.mu.RUnlock()
		return ErrNotConnected
	}
	host := a.host
	a.mu.RUnlock()

	reqBody := ollamaDeleteRequest{Name: name}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "DELETE", host+"/api/delete", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrDeleteFailed, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return a.parseErrorResponse(resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	return nil
}

// Close releases any resources held by the adapter
func (a *Adapter) Close() error {
	a.mu.Lock()
	a.connected = false
	client := a.client
	a.mu.Unlock()
	if client != nil && client.Transport != nil && client.Transport != sharedOllamaTransport.Load() {
		client.CloseIdleConnections()
	}
	return nil
}

// classifyError converts network/connection errors to specific error types
func (a *Adapter) classifyError(err error) error {
	if err == nil {
		return nil
	}

	errStr := err.Error()

	// Connection refused usually means Ollama isn't running
	if strings.Contains(errStr, "connection refused") {
		return fmt.Errorf("%w: %v (is Ollama running?)", ErrConnectionFailed, err)
	}

	// Timeout errors
	if strings.Contains(errStr, "timeout") || strings.Contains(errStr, "deadline exceeded") {
		return fmt.Errorf("request timed out: %w", err)
	}

	return err
}

// parseErrorResponse extracts error information from an HTTP response
func (a *Adapter) parseErrorResponse(resp *http.Response) error {
	// Limit read to 1MB to prevent OOM on unexpected large error responses
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	bodyStr := string(body)

	// Try to parse as JSON error
	var errResp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error != "" {
		bodyStr = errResp.Error
	}

	// Classify error based on status code and message
	switch resp.StatusCode {
	case http.StatusNotFound:
		if strings.Contains(bodyStr, "model") {
			return fmt.Errorf("%w: %s", ErrModelNotFound, bodyStr)
		}
		return fmt.Errorf("not found: %s", bodyStr)

	case http.StatusBadRequest:
		if strings.Contains(strings.ToLower(bodyStr), "context") &&
			strings.Contains(strings.ToLower(bodyStr), "length") {
			return ErrContextLengthExceeded
		}
		return fmt.Errorf("bad request: %s", bodyStr)

	case http.StatusInternalServerError:
		if strings.Contains(strings.ToLower(bodyStr), "memory") ||
			strings.Contains(strings.ToLower(bodyStr), "gpu") ||
			strings.Contains(strings.ToLower(bodyStr), "cuda") {
			return fmt.Errorf("%w: %s", ErrGPUMemoryExhausted, bodyStr)
		}
		return fmt.Errorf("server error: %s", bodyStr)

	default:
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bodyStr)
	}
}

package supervisor

// Tests for the MCP-aware cm health probe (bd-ws1-truth-safety-l5ddi.2).
//
// cm 0.2.x speaks MCP JSON-RPC at its root and has NO REST /health endpoint.
// The old REST probe (GET :8200/health) could never pass, so a supervised cm
// pinned in StateStarting forever. These tests prove:
//   - an MCP-speaking stub daemon transitions StateStarting -> StateRunning;
//   - a REST-only stub transitions to StateUnhealthy within the startup
//     health timeout — never StateStarting-forever;
//   - a JSON-RPC error object inside an HTTP 200 body (the 200-with-error
//     trap) is UNHEALTHY;
//   - a missing daemon binary fails fast and loud at Start().

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCheckHealthMCP(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    bool
	}{
		{
			name: "mcp initialize round-trip is healthy",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					http.Error(w, "method", http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","serverInfo":{"name":"stub-cm"}}}`)
			},
			want: true,
		},
		{
			name: "REST-only 200 body is unhealthy",
			handler: func(w http.ResponseWriter, r *http.Request) {
				// A REST health server answers 200 with a non-JSON-RPC body.
				fmt.Fprint(w, "OK")
			},
			want: false,
		},
		{
			name: "json-rpc error in 200 body is unhealthy (200-with-error trap)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Unsupported method"}}`)
			},
			want: false,
		},
		{
			name: "200 with unrelated JSON is unhealthy",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"status":"ok"}`)
			},
			want: false,
		},
		{
			name: "200 with non-null result but no jsonrpc marker is unhealthy (squatter defense)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				// A REST API that answers {"result": ...} without being a
				// JSON-RPC server must not be blessed (bd-2c0yh.3).
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"result":{"serverInfo":{"name":"impostor"}}}`)
			},
			want: false,
		},
		{
			name: "jsonrpc result without serverInfo is unhealthy (not an initialize answer)",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
			},
			want: false,
		},
		{
			name: "wrong jsonrpc version is unhealthy",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"jsonrpc":"1.0","id":1,"result":{"serverInfo":{"name":"old"}}}`)
			},
			want: false,
		},
		{
			name: "non-object result is unhealthy",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"pong"}`)
			},
			want: false,
		},
		{
			name: "non-200 is unhealthy",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "not found", http.StatusNotFound)
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(tt.handler)
			defer ts.Close()
			err := probeHealth(t, DaemonSpec{HealthMCP: true, HealthURL: ts.URL})
			if got := err == nil; got != tt.want {
				t.Errorf("MCP health probe healthy = %v (err: %v), want %v", got, err, tt.want)
			}
		})
	}

	t.Run("connection refused is unhealthy", func(t *testing.T) {
		port, err := findAvailablePort()
		if err != nil {
			t.Fatalf("findAvailablePort: %v", err)
		}
		if err := probeHealth(t, DaemonSpec{HealthMCP: true, HealthURL: fmt.Sprintf("http://127.0.0.1:%d/", port)}); err == nil {
			t.Error("MCP health probe passed for a closed port")
		}
	})
}

// TestStubCMHelper is re-executed by the supervised MCP tests as a real daemon
// process without paying a `go build` compilation round-trip per test.
func TestStubCMHelper(t *testing.T) {
	if os.Getenv("NTM_STUBCM_HELPER") != "1" {
		return
	}
	args := os.Args[1:]
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("stubcm", flag.ExitOnError)
	port := fs.Int("port", 8200, "")
	_ = fs.Parse(args)

	mux := http.NewServeMux()
	if os.Getenv("STUBCM_MODE") == "rest" {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "OK")
		})
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"protocolVersion": "2024-11-05", "serverInfo": map[string]string{"name": "stub-cm"}},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"tools": []any{}},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": -32601, "message": "Unsupported method"},
				})
			}
		})
	}
	if err := http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", *port), mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func stubCMCommand(t *testing.T, mode string) (string, []string, []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub daemon behavioral test requires unix process semantics")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := []string{"NTM_STUBCM_HELPER=1"}
	if mode != "" {
		env = append(env, "STUBCM_MODE="+mode)
	}
	return exe, []string{"-test.run=^TestStubCMHelper$", "--", "serve"}, env
}

// waitForDaemonState polls until the daemon reaches want (returning the final
// snapshot) or the deadline expires.
func waitForDaemonState(t *testing.T, s *Supervisor, name string, want DaemonState, deadline time.Duration) *ManagedDaemon {
	t.Helper()
	end := time.Now().Add(deadline)
	var last *ManagedDaemon
	for time.Now().Before(end) {
		if d, ok := s.GetDaemon(name); ok {
			last = d
			if d.State == want {
				return d
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if last != nil {
		t.Fatalf("daemon %s never reached state %q within %v (last state %q, restarts %d)", name, want, deadline, last.State, last.Restarts)
	}
	t.Fatalf("daemon %s never tracked within %v", name, deadline)
	return nil
}

func TestSupervisedMCPDaemonTurnsHealthy(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cmdPath, cmdArgs, cmdEnv := stubCMCommand(t, "")

	s, err := New(Config{
		SessionID:      "mcp-healthy",
		ProjectDir:     tmpDir,
		StartupDelay:   20 * time.Millisecond,
		HealthInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer s.Shutdown()

	port, err := findAvailablePort()
	if err != nil {
		t.Fatalf("findAvailablePort: %v", err)
	}
	spec := DaemonSpec{
		Name:        "cm",
		Command:     cmdPath,
		Args:        cmdArgs,
		Env:         cmdEnv,
		HealthMCP:   true,
		PortFlag:    "--port",
		DefaultPort: port,
	}
	if err := s.Start(spec); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	waitForDaemonState(t, s, "cm", StateRunning, 10*time.Second)

	logData, err := os.ReadFile(s.logPath("cm"))
	if err != nil {
		t.Fatalf("read supervisor log: %v", err)
	}
	log := string(logData)
	if !strings.Contains(log, "launched daemon cm") {
		t.Errorf("log missing launch line:\n%s", log)
	}
	if !strings.Contains(log, "state starting -> running") {
		t.Errorf("log missing starting -> running transition:\n%s", log)
	}
}

func TestSupervisedRESTOnlyDaemonTurnsUnhealthyNotStartingForever(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cmdPath, cmdArgs, cmdEnv := stubCMCommand(t, "rest")

	const startupTimeout = 300 * time.Millisecond
	s, err := New(Config{
		SessionID:            "mcp-rest-only",
		ProjectDir:           tmpDir,
		StartupDelay:         20 * time.Millisecond,
		HealthInterval:       50 * time.Millisecond,
		StartupHealthTimeout: startupTimeout,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer s.Shutdown()

	port, err := findAvailablePort()
	if err != nil {
		t.Fatalf("findAvailablePort: %v", err)
	}
	spec := DaemonSpec{
		Name:        "cm",
		Command:     cmdPath,
		Args:        cmdArgs,
		Env:         cmdEnv,
		HealthMCP:   true,
		PortFlag:    "--port",
		DefaultPort: port,
	}
	if err := s.Start(spec); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	// A REST-only daemon must transition out of StateStarting within the
	// probe timeout (2s monitor warm-up + startup timeout + probe slack) —
	// StateStarting-forever is the audited bug.
	d := waitForDaemonState(t, s, "cm", StateUnhealthy, 10*time.Second)
	if d.State == StateRunning {
		t.Fatal("REST-only daemon must never be blessed as running")
	}

	logData, err := os.ReadFile(s.logPath("cm"))
	if err != nil {
		t.Fatalf("read supervisor log: %v", err)
	}
	log := string(logData)
	if !strings.Contains(log, "state starting -> unhealthy") {
		t.Errorf("log missing starting -> unhealthy transition:\n%s", log)
	}
	if strings.Contains(log, "-> running") {
		t.Errorf("REST-only daemon was wrongly marked running:\n%s", log)
	}
}

func TestStartMissingBinaryFailsFastAndLoud(t *testing.T) {
	tmpDir := t.TempDir()

	s, err := New(Config{
		SessionID:  "missing-binary",
		ProjectDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer s.Shutdown()

	start := time.Now()
	err = s.Start(DaemonSpec{
		Name:    "cm",
		Command: "definitely-not-a-real-cm-binary-l5ddi2",
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Start() with missing binary must fail")
	}
	if elapsed > 2*time.Second {
		t.Errorf("Start() took %v; missing binary must fail fast", elapsed)
	}
	if !strings.Contains(err.Error(), "definitely-not-a-real-cm-binary-l5ddi2") {
		t.Errorf("error must name the missing binary; got: %v", err)
	}
	if !strings.Contains(err.Error(), "not found in PATH") {
		t.Errorf("error must say the binary is not in PATH; got: %v", err)
	}
	if _, exists := s.GetDaemon("cm"); exists {
		t.Error("no daemon should be tracked after a failed start")
	}
}

func TestDefaultSpecsCMUsesMCPProbe(t *testing.T) {
	for _, spec := range DefaultSpecs() {
		if spec.Name != "cm" {
			continue
		}
		if !spec.HealthMCP {
			t.Error("cm spec must use the MCP health probe (HealthMCP)")
		}
		if spec.HealthURL != "" {
			t.Errorf("cm spec must not carry a REST HealthURL (cm has no REST /health); got %q", spec.HealthURL)
		}
		if !spec.NoPortFallback {
			t.Error("cm spec must refuse random-port fallback (bd-2c0yh.1): a busy default port means another cm already serves this store, and a fallback would silently start a second daemon against the same database")
		}
		return
	}
	t.Fatal("DefaultSpecs() missing 'cm' daemon")
}

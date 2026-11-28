package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A misspelled preview flag must fail before command execution. Asynchronous
// jobs already reject unknown parameters; these tests cover direct REST paths.
func TestPipelineRESTStrictAdmissionRejectsUnsafeFallbacks(t *testing.T) {
	root := t.TempDir()
	srv := &Server{projectDir: root}
	marker := filepath.Join(root, "must-not-run")
	workflow := "{\"schema_version\":\"2.0\",\"name\":\"strict-admission\",\"steps\":[{\"id\":\"effect\",\"command\":\"printf ran > " + marker + "\"}]}"
	workflowFile := filepath.Join(root, "candidate.yaml")
	fileContent := "schema_version: '2.0'\nname: strict-file\nsteps:\n  - id: effect\n    command: 'printf ran > " + marker + "'\n"
	if err := os.WriteFile(workflowFile, []byte(fileContent), 0o600); err != nil {
		t.Fatal(err)
	}
	const session = "strict-admission"
	run := "{\"workflow_file\":\"candidate.yaml\",\"session\":\"" + session + "\",\"dry_run\":true}"
	exec := "{\"session\":\"" + session + "\",\"workflow\":" + workflow + "}"
	validate := "{\"workflow_content\":\"schema_version: '2.0'\\nname: strict-validation\\nsteps:\\n  - id: effect\\n    command: 'true'\\n\"}"
	for _, tc := range []struct {
		name    string
		path    string
		body    string
		handler http.HandlerFunc
	}{
		{"misspelled run preview", "/api/v1/pipelines/run", strings.Replace(run, "\"dry_run\"", "\"dryrun\"", 1), srv.handleRunPipeline},
		{"unknown run control", "/api/v1/pipelines/run", strings.TrimSuffix(run, "}") + ",\"reset\":false}", srv.handleRunPipeline},
		{"run second document", "/api/v1/pipelines/run", run + " {\"dry_run\":false}", srv.handleRunPipeline},
		{"run trailing scalar", "/api/v1/pipelines/run", run + " true", srv.handleRunPipeline},
		{"run trailing garbage", "/api/v1/pipelines/run", run + " garbage", srv.handleRunPipeline},
		{"misspelled exec setting", "/api/v1/pipelines/exec", strings.TrimSuffix(exec, "}") + ",\"dryrun\":true}", srv.handleExecPipeline},
		{"unsupported exec preview", "/api/v1/pipelines/exec", strings.TrimSuffix(exec, "}") + ",\"dry_run\":true}", srv.handleExecPipeline},
		{"exec second document", "/api/v1/pipelines/exec", exec + " {\"background\":true}", srv.handleExecPipeline},
		{"unknown validation field", "/api/v1/pipelines/validate", strings.TrimSuffix(validate, "}") + ",\"workflowfile\":\"candidate.yaml\"}", srv.handleValidatePipeline},
		{"validation second document", "/api/v1/pipelines/validate", validate + " {}", srv.handleValidatePipeline},
		{"invalid null", "/api/v1/pipelines/exec", "null {}", srv.handleExecPipeline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("ambiguous pipeline intent accepted with %d: %s", rec.Code, rec.Body)
			}
			var response map[string]interface{}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response["error_code"] != ErrCodeBadRequest {
				t.Fatalf("unexpected rejection for %s: %d %s: %v", tc.name, rec.Code, rec.Body, err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("invalid request caused a side effect: %v", err)
			}
		})
	}
}

// Strict decoding must preserve exact JSON numbers and correct control fields.
func TestPipelineRESTStrictAdmissionPreservesNumericVariables(t *testing.T) {
	const body = "{\"workflow_file\":\"workflow.yaml\",\"session\":\"numeric\",\"dry_run\":true,\"variables\":{\"id\":9007199254740993,\"fraction\":0.10000000000000000001}}"
	var req PipelineRunRequest
	if err := decodePipelineRequest(strings.NewReader(body), &req); err != nil {
		t.Fatal(err)
	}
	if !req.DryRun || req.Session != "numeric" {
		t.Fatalf("valid control fields were lost: %+v", req)
	}
	for key, want := range map[string]string{"id": "9007199254740993", "fraction": "0.10000000000000000001"} {
		got, ok := req.Variables[key].(json.Number)
		if !ok || got.String() != want {
			t.Fatalf("strict pipeline admission rounded %s: %v (%T)", key, req.Variables[key], req.Variables[key])
		}
	}
}

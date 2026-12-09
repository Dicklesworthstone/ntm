package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Dicklesworthstone/ntm/internal/robot"
)

var (
	sharedRouterOpenAPISpecOnce sync.Once
	sharedRouterOpenAPISpec     *OpenAPISpec
	sharedRouterOpenAPISpecErr  error
)

func getSharedRouterOpenAPISpec(t *testing.T) *OpenAPISpec {
	t.Helper()
	sharedRouterOpenAPISpecOnce.Do(func() {
		sharedRouterOpenAPISpec, sharedRouterOpenAPISpecErr = GenerateOpenAPISpecFromRouter("test", "http://localhost:8080")
	})
	if sharedRouterOpenAPISpecErr != nil {
		t.Fatalf("generate shared OpenAPI spec: %v", sharedRouterOpenAPISpecErr)
	}
	return sharedRouterOpenAPISpec
}

func TestRouterSpecAgentMailProjectSelector(t *testing.T) {
	t.Parallel()
	spec := getSharedRouterOpenAPISpec(t)
	for path, item := range spec.Paths {
		for _, op := range []*Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if op == nil {
				continue
			}
			found := false
			for _, param := range op.Parameters {
				if param.Name == "project" && param.In == "query" {
					found = true
					if param.Required || param.Schema == nil || param.Schema.Type != "string" {
						t.Errorf("%s has an invalid project selector: %+v", path, param)
					}
					for _, guarantee := range []string{"absolute", "server default", "idempotency", "approvals", "events"} {
						if !strings.Contains(param.Description, guarantee) {
							t.Errorf("%s project selector omits %s: %s", path, guarantee, param.Description)
						}
					}
				}
			}
			want := (strings.HasPrefix(path, "/api/v1/mail/") && path != "/api/v1/mail/health") ||
				path == "/api/v1/reservations" || strings.HasPrefix(path, "/api/v1/reservations/")
			if found != want {
				t.Errorf("%s project selector present=%v; want %v", path, found, want)
			}
		}
	}
}

// bd-rr3a5: the diff route resolves the session's own project and answers
// 409, 503 and 504 when that fails (resolveSessionDiffProject); its contract
// listed only the generic statuses.
func TestRouterSpecSessionDiffDocumentsProjectResolutionStatuses(t *testing.T) {
	t.Parallel()
	spec := getSharedRouterOpenAPISpec(t)
	item, ok := spec.Paths["/api/v1/sessions/{id}/diff"]
	if !ok || item.Get == nil {
		t.Fatal("served diff route is missing from the spec")
	}
	for status, mention := range map[string]string{
		"404": "SESSION_NOT_FOUND",
		"409": "CONFLICT",
		"500": "details.tmux_error",
		"503": "remote tmux host",
		"504": "TIMEOUT",
	} {
		resp, ok := item.Get.Responses[status]
		if !ok || !strings.Contains(resp.Description, mention) {
			t.Errorf("diff contract HTTP %s = %+v (present %v), want a description naming %s", status, resp, ok, mention)
		}
	}
}

func TestRouterSpecPipelineDetachedResumeContract(t *testing.T) {
	t.Parallel()
	spec := getSharedRouterOpenAPISpec(t)
	op := spec.Paths["/api/v1/pipelines/{id}/resume"].Post
	if op == nil || op.RequestBody == nil {
		t.Fatal("served resume route has no request contract")
	}
	for _, status := range []string{"200", "202", "400", "403", "409", "504"} {
		if _, ok := op.Responses[status]; !ok {
			t.Errorf("resume contract omits HTTP %s", status)
		}
	}
	if op.RequestBody.Required {
		t.Fatal("resume contract must retain optional empty-body requests")
	}
	bodySchema := op.RequestBody.Content["application/json"].Schema
	if bodySchema == nil || bodySchema.Ref != "#/components/schemas/PipelineResumeRequest" {
		t.Fatal("resume request contract must be reflected from PipelineResumeRequest")
	}
	request := spec.Components.Schemas["PipelineResumeRequest"]
	if request == nil || request.Type != "object" || len(request.Required) != 0 {
		t.Fatal("resume request component must preserve optional recovery controls")
	}
	if allowed, ok := request.AdditionalProperties.(bool); !ok || allowed {
		t.Fatal("resume contract must reject unknown recovery controls")
	}
	for name, wantType := range map[string]string{
		"background":                      "boolean",
		"iteration":                       "integer",
		"max_materialized_step_nodes":     "integer",
		"max_resume_age":                  "string",
		"max_selector_output_bytes_total": "integer",
		"max_step_count_total":            "integer",
		"mode":                            "string",
		"on_roster_change":                "string",
		"reset":                           "boolean",
		"session":                         "string",
		"step_id":                         "string",
		"variables":                       "object",
	} {
		if property := request.Properties[name]; property == nil || property.Type != wantType {
			t.Fatalf("resume contract field %s = %+v, want %s", name, property, wantType)
		}
	}
	if request.Properties["max_selector_output_bytes_total"].Format != "int64" {
		t.Fatal("resume contract narrowed the selector-output byte budget")
	}
	if request.Properties["variables"].AdditionalProperties != true || !strings.Contains(request.Properties["variables"].Description, "rejected") {
		t.Fatal("resume contract must retain variable maps and reject detached overrides")
	}
	for name, guarantees := range map[string][]string{
		"background":       {"saved run", "202", "completed runs require an explicit reset or force-iter", "safety checks"},
		"mode":             {"continue (default)", "restart-failed", "force-iter", "side effects"},
		"reset":            {"false", "preserving completed work", "takes precedence over mode", "detached replay of a completed run", "safety checks"},
		"iteration":        {"Zero-based", "Defaults to 0", "nonnegative"},
		"step_id":          {"required", "force-iter"},
		"on_roster_change": {"abort (default)", "proceed", "receipt safety"},
		"max_resume_age":   {"24h", "7d", "2w", "zero", "negative", "overflowing"},
	} {
		for _, guarantee := range guarantees {
			if !strings.Contains(request.Properties[name].Description, guarantee) {
				t.Errorf("resume contract field %s omits %q", name, guarantee)
			}
		}
	}
	for _, behavior := range []string{"client disconnection", "server exit", "not workflow completion", "poll", "cancel", "side effects", "pipeline_resume jobs", "Completed runs require an explicit reset or force-iter"} {
		if !strings.Contains(op.Description, behavior) {
			t.Errorf("resume contract omits %q", behavior)
		}
	}
	for _, behavior := range []string{"empty body", "exactly one JSON object", "unknown fields", "trailing JSON"} {
		if !strings.Contains(op.RequestBody.Description, behavior) {
			t.Errorf("resume request contract omits %q", behavior)
		}
	}
}

// TestRouterSpecDeterminism verifies two independent generations are
// byte-identical — the property the openapi-drift CI job depends on.
func TestRouterSpecDeterminism(t *testing.T) {
	t.Parallel()
	spec1, err := GenerateOpenAPISpecFromRouter("1.0.0", "http://localhost:8080")
	if err != nil {
		t.Fatalf("generate spec1: %v", err)
	}
	spec2, err := GenerateOpenAPISpecFromRouter("1.0.0", "http://localhost:8080")
	if err != nil {
		t.Fatalf("generate spec2: %v", err)
	}

	data1, err := json.MarshalIndent(spec1, "", "  ")
	if err != nil {
		t.Fatalf("marshal spec1: %v", err)
	}
	data2, err := json.MarshalIndent(spec2, "", "  ")
	if err != nil {
		t.Fatalf("marshal spec2: %v", err)
	}
	if !bytes.Equal(data1, data2) {
		t.Fatal("router-walk OpenAPI generation is not deterministic")
	}
}

// TestRouterSpecCoversEveryServedRoute asserts the generated operation count
// equals the chi.Walk route count of the same served router: the document is
// the router, not a subset. It also pins a floor so a silently empty router
// cannot pass.
//
// NOTE on the workstream's "~263 handlers" figure: that count came from
// grepping `.Get(`/`.Post(`-style call sites, which also matched
// `r.URL.Query().Get(...)` parameter reads. The served router registers 178
// routes (verified by chi.Walk); the honest assertion is exact equality with
// the walk plus a >150 floor.
func TestRouterSpecCoversEveryServedRoute(t *testing.T) {
	t.Parallel()
	srv := NewHermeticServer("test")
	defer srv.Stop()

	walkCount := 0
	err := chi.Walk(srv.Router(), func(method, route string, handler http.Handler, mws ...func(http.Handler) http.Handler) error {
		walkCount++
		return nil
	})
	if err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}

	spec, err := buildRouterOpenAPISpec(srv.Router(), "test", "http://localhost:8080")
	if err != nil {
		t.Fatalf("generate spec: %v", err)
	}

	opCount := 0
	for _, item := range spec.Paths {
		for _, op := range []*Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if op != nil {
				opCount++
			}
		}
	}

	if opCount != walkCount {
		t.Errorf("generated operation count %d != chi.Walk route count %d", opCount, walkCount)
	}
	if opCount <= 150 {
		t.Errorf("generated operation count %d suspiciously low (kernel registry had 13; served router has ~178)", opCount)
	}
	if len(spec.Paths) <= 13 {
		t.Errorf("path count %d looks like the retired kernel-registry generator (13 paths)", len(spec.Paths))
	}
}

// TestRouterSpecRobotSchemaJoin spot-checks the schema join for five known
// endpoints: the 200 response must reference the robot registry component,
// and the component must expose a known field of the real Go type.
func TestRouterSpecRobotSchemaJoin(t *testing.T) {
	t.Parallel()
	spec := getSharedRouterOpenAPISpec(t)

	cases := []struct {
		method    string
		path      string
		component string
		field     string
	}{
		{"GET", "/api/v1/robot/status", "StatusOutput", "sessions"},
		{"GET", "/api/v1/robot/health", "HealthOutput", "checked_at"},
		{"GET", "/api/v1/robot/snapshot", "SnapshotOutput", "sessions"},
		{"GET", "/api/v1/capabilities", "CapabilitiesOutput", "commands"},
		{"POST", "/api/v1/sessions/{sessionId}/agents/spawn", "SpawnOutput", "working_dir"},
	}

	for _, tc := range cases {
		item, ok := spec.Paths[tc.path]
		if !ok {
			t.Errorf("%s %s: path missing from spec", tc.method, tc.path)
			continue
		}
		var op *Operation
		switch tc.method {
		case "GET":
			op = item.Get
		case "POST":
			op = item.Post
		}
		if op == nil {
			t.Errorf("%s %s: operation missing", tc.method, tc.path)
			continue
		}
		resp, ok := op.Responses["200"]
		if !ok {
			t.Errorf("%s %s: no 200 response", tc.method, tc.path)
			continue
		}
		schema := resp.Content["application/json"].Schema
		wantRef := "#/components/schemas/" + tc.component
		if schema == nil || schema.Ref != wantRef {
			got := "<nil>"
			if schema != nil {
				got = schema.Ref
			}
			t.Errorf("%s %s: 200 schema ref = %q, want %q", tc.method, tc.path, got, wantRef)
			continue
		}
		comp, ok := spec.Components.Schemas[tc.component]
		if !ok {
			t.Errorf("%s %s: component %s not registered", tc.method, tc.path, tc.component)
			continue
		}
		if _, ok := comp.Properties[tc.field]; !ok {
			t.Errorf("%s %s: component %s missing expected field %q", tc.method, tc.path, tc.component, tc.field)
		}
	}
}

// TestRouterSpecUnjoinedRoutesGetHonestGenerics verifies unmapped handlers
// reference the generic envelope, never a fabricated robot schema, while
// explicitly typed REST handlers bind to their exact envelope schemas rather
// than colliding with same-named robot outputs.
func TestRouterSpecUnjoinedRoutesGetHonestGenerics(t *testing.T) {
	t.Parallel()
	spec := getSharedRouterOpenAPISpec(t)

	// Legacy /health is an unmapped liveness route and must stay on the generic
	// SuccessEnvelope rather than falsely joining to robot.HealthOutput.
	item, ok := spec.Paths["/health"]
	if !ok || item.Get == nil {
		t.Fatal("GET /health missing from spec")
	}
	ref := item.Get.Responses["200"].Content["application/json"].Schema.Ref
	if ref != "#/components/schemas/SuccessEnvelope" {
		t.Errorf("GET /health 200 ref = %q, want generic SuccessEnvelope (unmapped handler)", ref)
	}

	// /api/v1/version binds to its dedicated VersionV1EnvelopeResponse, NOT
	// robot.VersionOutput, despite the name similarity.
	item, ok = spec.Paths["/api/v1/version"]
	if !ok || item.Get == nil {
		t.Fatal("GET /api/v1/version missing from spec")
	}
	ref = item.Get.Responses["200"].Content["application/json"].Schema.Ref
	if ref != "#/components/schemas/VersionV1EnvelopeResponse" {
		t.Errorf("GET /api/v1/version 200 ref = %q, want VersionV1EnvelopeResponse", ref)
	}
	verSchema := spec.Components.Schemas["VersionV1EnvelopeResponse"]
	if verSchema == nil || verSchema.Properties["version"] == nil || verSchema.Properties["api_version"] == nil || verSchema.Properties["go_version"] == nil {
		t.Errorf("VersionV1EnvelopeResponse missing expected fields: %+v", verSchema)
	}

	// Legacy /api/robot/health delegates to robot.GetHealth() and joins to HealthOutput.
	item, ok = spec.Paths["/api/robot/health"]
	if !ok || item.Get == nil {
		t.Fatal("GET /api/robot/health missing from spec")
	}
	ref = item.Get.Responses["200"].Content["application/json"].Schema.Ref
	if ref != "#/components/schemas/HealthOutput" {
		t.Errorf("GET /api/robot/health 200 ref = %q, want HealthOutput (handler serves robot.GetHealth)", ref)
	}

	// /api/v1/robot/attention serves robot.GetAttention output, so it must join
	// to AttentionOutput.
	item, ok = spec.Paths["/api/v1/robot/attention"]
	if !ok || item.Get == nil {
		t.Fatal("GET /api/v1/robot/attention missing from spec")
	}
	ref = item.Get.Responses["200"].Content["application/json"].Schema.Ref
	if ref != "#/components/schemas/AttentionOutput" {
		t.Errorf("GET /api/v1/robot/attention 200 ref = %q, want AttentionOutput (handler serves GetAttention)", ref)
	}

	// /api/v1/health binds to HealthV1EnvelopeResponse (status + projection_state),
	// NOT robot.HealthOutput.
	item, ok = spec.Paths["/api/v1/health"]
	if !ok || item.Get == nil {
		t.Fatal("GET /api/v1/health missing from spec")
	}
	ref = item.Get.Responses["200"].Content["application/json"].Schema.Ref
	if ref != "#/components/schemas/HealthV1EnvelopeResponse" {
		t.Errorf("GET /api/v1/health 200 ref = %q, want HealthV1EnvelopeResponse", ref)
	}
	healthSchema := spec.Components.Schemas["HealthV1EnvelopeResponse"]
	if healthSchema == nil || healthSchema.Properties["status"] == nil || healthSchema.Properties["projection_state"] == nil {
		t.Errorf("HealthV1EnvelopeResponse missing expected fields: %+v", healthSchema)
	}
}

// TestRouterSpecAllRefsResolve verifies every $ref in the document points at
// a defined component, so validators and client generators never break.
func TestRouterSpecAllRefsResolve(t *testing.T) {
	t.Parallel()
	spec := getSharedRouterOpenAPISpec(t)

	valid := make(map[string]bool)
	for name := range spec.Components.Schemas {
		valid["#/components/schemas/"+name] = true
	}

	var check func(where string, s *Schema)
	check = func(where string, s *Schema) {
		if s == nil {
			return
		}
		if s.Ref != "" && !valid[s.Ref] {
			t.Errorf("%s: unresolved $ref %s", where, s.Ref)
		}
		check(where+".items", s.Items)
		for k, v := range s.Properties {
			check(where+"."+k, v)
		}
		if ap, ok := s.AdditionalProperties.(*Schema); ok {
			check(where+".additionalProperties", ap)
		}
	}

	for name, comp := range spec.Components.Schemas {
		check("components."+name, comp)
	}
	for path, item := range spec.Paths {
		for _, op := range []*Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if op == nil {
				continue
			}
			for code, resp := range op.Responses {
				for _, media := range resp.Content {
					check(path+" "+code, media.Schema)
				}
			}
			if op.RequestBody != nil {
				for _, media := range op.RequestBody.Content {
					check(path+" requestBody", media.Schema)
				}
			}
		}
	}
}

// TestParityMatrixGeneratedFromRouter verifies the generated parity matrix
// (bd-ws4-openapi-parity-wpwck.2.2): deterministic byte output, count equal
// to the chi.Walk route count, sorted rows, no timestamps, and the verified
// robot-schema joins present.
func TestParityMatrixGeneratedFromRouter(t *testing.T) {
	t.Parallel()
	m1, err := GenerateParityMatrixFromRouter("test")
	if err != nil {
		t.Fatalf("generate matrix: %v", err)
	}
	m2, err := GenerateParityMatrixFromRouter("test")
	if err != nil {
		t.Fatalf("generate matrix again: %v", err)
	}
	d1, err := json.MarshalIndent(m1, "", "  ")
	if err != nil {
		t.Fatalf("marshal m1: %v", err)
	}
	d2, err := json.MarshalIndent(m2, "", "  ")
	if err != nil {
		t.Fatalf("marshal m2: %v", err)
	}
	if !bytes.Equal(d1, d2) {
		t.Fatal("parity matrix generation is not deterministic")
	}
	if bytes.Contains(d1, []byte("generated_at")) {
		t.Fatal("parity matrix embeds a timestamp; output must be reproducible")
	}

	srv := NewHermeticServer("test")
	defer srv.Stop()
	walkCount := 0
	err = chi.Walk(srv.Router(), func(method, route string, handler http.Handler, mws ...func(http.Handler) http.Handler) error {
		walkCount++
		return nil
	})
	if err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	if m1.Count != walkCount || len(m1.Endpoints) != walkCount {
		t.Errorf("matrix count=%d endpoints=%d, want chi.Walk count %d", m1.Count, len(m1.Endpoints), walkCount)
	}
	if m1.Source != "chi-router-walk" {
		t.Errorf("matrix source=%q, want chi-router-walk", m1.Source)
	}

	for i := 1; i < len(m1.Endpoints); i++ {
		a, b := m1.Endpoints[i-1], m1.Endpoints[i]
		if a.Pattern > b.Pattern || (a.Pattern == b.Pattern && a.Method > b.Method) {
			t.Fatalf("endpoints not sorted at %d: %v %v then %v %v", i, a.Method, a.Pattern, b.Method, b.Pattern)
		}
	}

	joins := make(map[string]string)
	for _, ep := range m1.Endpoints {
		if ep.RobotSchema != "" {
			joins[ep.Method+" "+ep.Pattern] = ep.RobotSchema
		}
	}
	for route, want := range map[string]string{
		"GET /api/robot/health":                          "health",
		"GET /api/v1/robot/status":                       "status",
		"GET /api/v1/robot/attention":                    "attention",
		"GET /api/v1/policy/decisions":                   "policy_decisions",
		"POST /api/v1/sessions/{sessionId}/agents/spawn": "spawn",
	} {
		if got := joins[route]; got != want {
			t.Errorf("matrix join for %s = %q, want %q", route, got, want)
		}
	}
	if len(joins) < 15 {
		t.Errorf("matrix has %d robot-schema joins, want >=15 (verified join table)", len(joins))
	}
}

// TestRouterSpecOperationBasics verifies every operation carries an
// operationId, summary, path parameters, and a 200 response, and that
// operationIds are unique.
func TestRouterSpecOperationBasics(t *testing.T) {
	t.Parallel()
	spec := getSharedRouterOpenAPISpec(t)

	seen := make(map[string]string)
	for path, item := range spec.Paths {
		for method, op := range map[string]*Operation{
			"GET": item.Get, "POST": item.Post, "PUT": item.Put,
			"PATCH": item.Patch, "DELETE": item.Delete,
		} {
			if op == nil {
				continue
			}
			key := method + " " + path
			if op.OperationID == "" {
				t.Errorf("%s: missing operationId", key)
			}
			if prev, dup := seen[op.OperationID]; dup {
				t.Errorf("%s: operationId %q duplicates %s", key, op.OperationID, prev)
			}
			seen[op.OperationID] = key
			if op.Summary == "" {
				t.Errorf("%s: missing summary", key)
			}
			if _, ok := op.Responses["200"]; !ok {
				if _, accepted := op.Responses["202"]; !accepted {
					t.Errorf("%s: missing success (200/202) response", key)
				}
			}

			declared := make(map[string]bool)
			for _, p := range op.Parameters {
				if p.In == "path" {
					declared[p.Name] = true
				}
			}
			for _, part := range strings.Split(path, "/") {
				if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
					name := strings.Trim(part, "{}")
					if !declared[name] {
						t.Errorf("%s: path parameter %q not declared", key, name)
					}
				}
			}
		}
	}
}

// TestRouterSpecCompletenessAndArtifactFreshness enforces >=98% typed /api/v1/*
// schema coverage, default port 7337, SSE text/event-stream & WebSocket 101
// protocol schemas, byte-for-byte freshness of docs/openapi.json and
// docs/parity_matrix.json, and complete path coverage in web/src/lib/api/schema.d.ts
// (bd-rc-track-e-uplift-xkt68.1).
func TestRouterSpecCompletenessAndArtifactFreshness(t *testing.T) {
	t.Parallel()
	// The generation CLI stamps VERSION into checked-in artifacts. Compare
	// against that same release version so this gate rejects stale metadata
	// without requiring correctly stamped artifacts to advertise "dev".
	versionBytes, err := os.ReadFile(filepath.Join("..", "..", "VERSION"))
	if err != nil {
		t.Fatalf("read repository VERSION: %v", err)
	}
	version := strings.TrimSpace(string(versionBytes))
	if version == "" || version == "dev" {
		t.Fatalf("repository VERSION must contain a release version, got %q", version)
	}
	spec, err := GenerateOpenAPISpecFromRouter(version, DefaultOpenAPIServerURL)
	if err != nil {
		t.Fatalf("GenerateOpenAPISpecFromRouter: %v", err)
	}
	if len(spec.Servers) == 0 || spec.Servers[0].URL != "http://127.0.0.1:7337" {
		t.Fatalf("default OpenAPI server URL = %+v, want http://127.0.0.1:7337", spec.Servers)
	}

	v1Total := 0
	v1Typed := 0
	for path, item := range spec.Paths {
		if !strings.HasPrefix(path, "/api/v1/") {
			continue
		}
		for _, op := range []*Operation{item.Get, item.Post, item.Put, item.Patch, item.Delete} {
			if op == nil {
				continue
			}
			v1Total++
			typed := false
			if _, ok := op.Responses["101"]; ok {
				typed = true
			}
			for _, code := range []string{"200", "201", "202"} {
				resp, ok := op.Responses[code]
				if !ok {
					continue
				}
				if _, sse := resp.Content["text/event-stream"]; sse {
					typed = true
				}
				if _, gz := resp.Content["application/gzip"]; gz {
					typed = true
				}
				if media, ok := resp.Content["application/json"]; ok && media.Schema != nil {
					if media.Schema.Ref != "" && media.Schema.Ref != "#/components/schemas/SuccessEnvelope" {
						typed = true
					}
				}
			}
			if typed {
				v1Typed++
			}
		}
	}
	if v1Total == 0 {
		t.Fatal("expected /api/v1/* operations in spec, found 0")
	}
	ratio := float64(v1Typed) * 100.0 / float64(v1Total)
	t.Logf("OpenAPI /api/v1/* typed coverage: %d/%d (%.2f%%), components=%d",
		v1Typed, v1Total, ratio, len(spec.Components.Schemas))
	if v1Typed != v1Total {
		t.Fatalf("/api/v1/* typed schema coverage = %.2f%% (%d/%d), want 100.00%%", ratio, v1Typed, v1Total)
	}

	// Verify SSE text/event-stream and WebSocket 101 + WSMessage contracts.
	for _, ssePath := range []string{"/events", "/api/v1/attention/stream"} {
		eventsOp, ok := spec.Paths[ssePath]
		if !ok || eventsOp.Get == nil {
			t.Fatalf("GET %s missing", ssePath)
		}
		if _, ok := eventsOp.Get.Responses["200"].Content["text/event-stream"]; !ok {
			t.Fatalf("GET %s missing text/event-stream response content", ssePath)
		}
	}
	wsOp, ok := spec.Paths["/api/v1/ws"]
	if !ok || wsOp.Get == nil {
		t.Fatal("GET /api/v1/ws missing")
	}
	if _, ok := wsOp.Get.Responses["101"]; !ok {
		t.Fatal("GET /api/v1/ws missing 101 Switching Protocols response")
	}
	if _, ok := spec.Components.Schemas["WSMessage"]; !ok {
		t.Fatal("WSMessage schema missing from components")
	}

	// Verify byte-for-byte freshness of docs/openapi.json & docs/parity_matrix.json.
	specJSON, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	wantOpenAPI := append(specJSON, '\n')
	gotOpenAPI, err := os.ReadFile(filepath.Join("..", "..", "docs", "openapi.json"))
	if err != nil {
		t.Fatalf("read docs/openapi.json: %v", err)
	}
	if !bytes.Equal(gotOpenAPI, wantOpenAPI) {
		t.Fatal("docs/openapi.json is stale vs served router; run `bash scripts/gen_web_types.sh`")
	}

	matrix, err := GenerateParityMatrixFromRouter(version)
	if err != nil {
		t.Fatalf("GenerateParityMatrixFromRouter: %v", err)
	}
	matrixJSON, err := json.MarshalIndent(matrix, "", "  ")
	if err != nil {
		t.Fatalf("marshal parity matrix: %v", err)
	}
	wantMatrix := append(matrixJSON, '\n')
	gotMatrix, err := os.ReadFile(filepath.Join("..", "..", "docs", "parity_matrix.json"))
	if err != nil {
		t.Fatalf("read docs/parity_matrix.json: %v", err)
	}
	if !bytes.Equal(gotMatrix, wantMatrix) {
		t.Fatal("docs/parity_matrix.json is stale vs served router; run `bash scripts/gen_web_types.sh`")
	}

	// Verify web/src/lib/api/schema.d.ts contains every OpenAPI path.
	gotDTS, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "lib", "api", "schema.d.ts"))
	if err != nil {
		t.Fatalf("read web/src/lib/api/schema.d.ts: %v", err)
	}
	dtsText := string(gotDTS)
	for path := range spec.Paths {
		needle := `"` + path + `":`
		if !strings.Contains(dtsText, needle) {
			t.Errorf("web/src/lib/api/schema.d.ts missing path %s; run `bash scripts/gen_web_types.sh`", path)
		}
	}
}

// Robot-registry types reach the spec through registerRobotComponent and
// convertRobotSchema, which used to drop Enum: DriftStatus was served as a bare
// string although its robot schema lists the labels. Every enum a robot schema
// declares must survive the conversion, and the served spec must carry
// DriftStatus's labels.
func TestServedSpecCarriesRobotSchemaEnums(t *testing.T) {
	t.Parallel()
	spec, err := GenerateOpenAPISpecFromRouter("test", DefaultOpenAPIServerURL)
	if err != nil {
		t.Fatal(err)
	}
	health := spec.Components.Schemas["HealthSummary"]
	if health == nil || health.Properties["drift_status"] == nil {
		t.Fatal("HealthSummary.drift_status missing from the served spec")
	}
	drift := health.Properties["drift_status"]
	wantLabels := []any{"OK", "critical", "warning", "no baseline", "unknown"}
	if drift.Type != "string" || !reflect.DeepEqual(drift.Enum, wantLabels) {
		t.Errorf("served HealthSummary.drift_status = type %q enum %v, want string enum %v", drift.Type, drift.Enum, wantLabels)
	}

	enums := 0
	for _, schemaType := range robot.GetRobotRegistry().SchemaTypes {
		out, err := robot.GetSchema(schemaType)
		if err != nil || out == nil || out.Schema == nil {
			t.Errorf("robot schema %q: output %v, err %v", schemaType, out, err)
			continue
		}
		components := &OpenAPIComponents{}
		name, ok := registerRobotComponent(components, schemaType)
		if !ok {
			continue // unnamed binding: registerRobotComponent never serves it
		}
		enums += assertRobotEnumsSurvive(t, schemaType, out.Schema, components.Schemas[name])
		for defName, def := range out.Schema.Definitions {
			enums += assertRobotEnumsSurvive(t, schemaType+"#"+defName, def, components.Schemas[defName])
		}
	}
	if enums == 0 {
		t.Fatal("no robot schema declared an enum; DriftStatus should")
	}
	t.Logf("robot schema enum nodes checked: %d", enums)

	// An enum-only value schema must not collapse into additionalProperties: true.
	conv := convertRobotSchema(&robot.JSONSchema{
		Type:                 "object",
		AdditionalProperties: &robot.JSONSchema{Enum: []any{"a", "b"}},
	})
	if extra, ok := conv.AdditionalProperties.(*Schema); !ok || !reflect.DeepEqual(extra.Enum, []any{"a", "b"}) {
		t.Fatalf("enum-only additionalProperties converted to %#v, want a schema carrying enum [a b]", conv.AdditionalProperties)
	}
}

// assertRobotEnumsSurvive walks a robot JSON schema and its converted OpenAPI
// schema together, reports every enum the conversion lost or changed, and
// returns how many enum nodes it checked.
func assertRobotEnumsSurvive(t *testing.T, path string, js *robot.JSONSchema, s *Schema) int {
	t.Helper()
	if js == nil {
		return 0
	}
	if s == nil {
		t.Errorf("%s: dropped by convertRobotSchema", path)
		return 0
	}
	checked := 0
	if len(js.Enum) > 0 {
		checked++
		if !reflect.DeepEqual(s.Enum, js.Enum) {
			t.Errorf("%s: enum = %v, want %v", path, s.Enum, js.Enum)
		}
	}
	for name, prop := range js.Properties {
		checked += assertRobotEnumsSurvive(t, path+"."+name, prop, s.Properties[name])
	}
	checked += assertRobotEnumsSurvive(t, path+"[]", js.Items, s.Items)
	if extra, ok := s.AdditionalProperties.(*Schema); ok {
		checked += assertRobotEnumsSurvive(t, path+"{}", js.AdditionalProperties, extra)
	} else if js.AdditionalProperties != nil && len(js.AdditionalProperties.Enum) > 0 {
		checked++
		t.Errorf("%s{}: enum collapsed into additionalProperties: true", path)
	}
	return checked
}

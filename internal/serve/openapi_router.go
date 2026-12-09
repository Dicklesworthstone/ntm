// openapi_router.go generates the OpenAPI document from the SERVED chi router.
//
// This is the single-source-of-truth generator decided by the WS4 OpenAPI
// workstream (bd-ws4-openapi-parity-wpwck): instead of describing routes in a
// hand-maintained registry or a TypeScript script, the generator instantiates
// the same Server that `ntm serve` runs (hermetically — the listener is never
// bound), chi.Walk's its router, and emits one operation per registered
// route+method. Response shapes are joined from the robot schema registry
// (internal/robot/schema.go) where a handler verifiably serializes a robot
// output type; every other handler gets an honest generic envelope schema
// rather than an invented one.
package serve

import (
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/robot"
)

// RouterRoute is one route observed by walking the served chi router.
type RouterRoute struct {
	Method  string `json:"method"`
	Pattern string `json:"path"`
	// Handler is the short Go method name of the endpoint handler
	// (for example "handleRobotStatusV1"), or "" for anonymous closures.
	Handler string `json:"handler,omitempty"`
	// RobotSchema is the robot schema registry key joined to this route's
	// response shape, or "" when the response is not a registered robot type.
	RobotSchema string `json:"robot_schema,omitempty"`
}

// NewHermeticServer constructs the same Server `ntm serve` runs without
// binding a listener or starting any background loops. New() is documented
// side-effect-free, so the constructed router is exactly the served route
// table. Callers should Stop() the returned server when done.
func NewHermeticServer(version string) *Server {
	return New(Config{
		Port:     0,
		Version:  version,
		EventBus: events.NewEventBus(16),
	})
}

// WalkServedRoutes chi.Walk's the router and returns the served route table,
// sorted by (pattern, method) for deterministic output.
func WalkServedRoutes(router chi.Router) ([]RouterRoute, error) {
	var routes []RouterRoute
	err := chi.Walk(router, func(method, pattern string, handler http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		name := endpointHandlerName(handler)
		schemaType, _ := robotSchemaForHandler(name)
		routes = append(routes, RouterRoute{
			Method:      strings.ToUpper(method),
			Pattern:     pattern,
			Handler:     name,
			RobotSchema: schemaType,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk served router: %w", err)
	}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Pattern != routes[j].Pattern {
			return routes[i].Pattern < routes[j].Pattern
		}
		return routes[i].Method < routes[j].Method
	})
	return routes, nil
}

// endpointHandlerName resolves the short Go name of a route's endpoint
// handler. chi.Walk already unwraps ChainHandler middleware wrappers, so the
// handler here is the endpoint itself. Method-value handlers resolve to names
// like ".../serve.(*Server).handleRobotStatusV1-fm"; anonymous route closures
// resolve to ".../serve.(*Server).buildRouter.funcN" and are reported as "".
func endpointHandlerName(handler http.Handler) string {
	if ch, ok := handler.(*chi.ChainHandler); ok {
		handler = ch.Endpoint
	}
	v := reflect.ValueOf(handler)
	if v.Kind() != reflect.Func {
		return ""
	}
	fn := runtime.FuncForPC(v.Pointer())
	if fn == nil {
		return ""
	}
	name := fn.Name()
	name = strings.TrimSuffix(name, "-fm")
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		name = name[idx+1:]
	}
	if !strings.HasPrefix(name, "handle") {
		return ""
	}
	return name
}

// verifiedRobotHandlers is the join table between served handlers and robot
// schema registry keys (the join heuristic decided under
// bd-ws4-openapi-parity-wpwck.2.1). Every entry was verified by reading the
// handler body: the handler serializes exactly that robot output type
// (flattened at the top level via toJSONMap/writeSuccessResponse, plus the
// envelope's request_id/success/timestamp fields).
//
// The table is deliberately explicit rather than name-derived, because names
// alone can mislead (for example /api/v1/version returns an ad hoc map rather
// than robot.VersionOutput). Unlisted handlers get the honest generic envelope
// schema — honest generic beats invented specific. Add entries only after
// reading the handler body.
var verifiedRobotHandlers = map[string]string{
	// Robot read surface (thin adapters in server.go).
	"handleRobotStatusV1":    "status",
	"handleRobotHealthV1":    "health",
	"handleRobotSnapshotV1":  "snapshot",
	"handleRobotDigestV1":    "digest",
	"handleRobotAttentionV1": "attention",
	"handleRobotDashboardV1": "dashboard",
	"handleRobotTerseV1":     "terse",
	"handleRobotTriageV1":    "triage",
	"handleRobotPlanV1":      "plan",
	"handleRobotGraphV1":     "graph",
	"handleRobotActivityV1":  "activity",
	"handleRobotAlertsV1":    "alerts",
	// Legacy /api/robot/* endpoints delegate directly to robot.GetStatus / robot.GetHealth.
	"handleRobotStatus": "status",
	"handleRobotHealth": "health",
	// System, policy, and agent-lifecycle handlers verified to serialize robot outputs.
	"handleCapabilitiesV1":     "capabilities",
	"handlePolicyDecisionsV1":  "policy_decisions",
	"handleAgentSpawnV1":       "spawn",
	"handleAgentSendV1":        "send",
	"handleAgentInterruptV1":   "interrupt",
	"handleAgentWaitV1":        "wait",
	"handleGetRequestStatusV1": "action_status",
	"handleWaitRequestV1":      "wait_request",
	"handleCancelRequestV1":    "cancel_request",
}

// robotSchemaForHandler joins a handler name to a robot schema registry key
// via the verified join table.
func robotSchemaForHandler(handlerName string) (string, bool) {
	if handlerName == "" {
		return "", false
	}
	key, ok := verifiedRobotHandlers[handlerName]
	if !ok {
		return "", false
	}
	if _, bound := robot.GetRobotRegistry().SchemaBinding(key); bound {
		return key, true
	}
	return "", false
}

func camelToSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ParityMatrix is the generated CLI-vs-REST parity inventory: one row per
// served route, with the robot-schema join where verified. It replaces the
// hand-maintained docs/parity_matrix.json (bd-ws4-openapi-parity-wpwck.2.2)
// and is diff-gated in CI the same way as the OpenAPI document. No timestamps:
// output must be byte-reproducible.
type ParityMatrix struct {
	Source    string        `json:"source"`
	Count     int           `json:"count"`
	Endpoints []RouterRoute `json:"endpoints"`
}

// GenerateParityMatrixFromRouter builds the parity matrix by walking the same
// hermetically constructed served router the OpenAPI generator walks.
func GenerateParityMatrixFromRouter(version string) (*ParityMatrix, error) {
	srv := NewHermeticServer(version)
	defer srv.Stop()
	routes, err := WalkServedRoutes(srv.Router())
	if err != nil {
		return nil, err
	}
	return &ParityMatrix{
		Source:    "chi-router-walk",
		Count:     len(routes),
		Endpoints: routes,
	}, nil
}

// GenerateOpenAPISpecFromRouter builds the OpenAPI 3.1 document for the
// served router by instantiating the serve mux hermetically and walking it.
// Output is deterministic: routes are sorted, component maps marshal in key
// order, and no timestamps are embedded.
func GenerateOpenAPISpecFromRouter(version, serverURL string) (*OpenAPISpec, error) {
	srv := NewHermeticServer(version)
	defer srv.Stop()
	return buildRouterOpenAPISpec(srv.Router(), version, serverURL)
}

func buildRouterOpenAPISpec(router chi.Router, version, serverURL string) (*OpenAPISpec, error) {
	if strings.TrimSpace(serverURL) == "" {
		serverURL = DefaultOpenAPIServerURL
	}
	routes, err := WalkServedRoutes(router)
	if err != nil {
		return nil, err
	}

	spec := &OpenAPISpec{
		OpenAPI: "3.1.0",
		Info: OpenAPIInfo{
			Title:       "NTM REST API",
			Version:     version,
			Description: "REST API for NTM (Named Tmux Manager). Generated by walking the served chi router — the same mux `ntm serve` mounts — joined with the robot schema registry for response shapes.",
		},
		Servers: []OpenAPIServer{
			{URL: serverURL, Description: "NTM server"},
		},
		Paths: make(map[string]PathItem),
		Components: &OpenAPIComponents{
			Schemas: map[string]*Schema{
				"SuccessEnvelope": {
					Type:        "object",
					Description: "Generic success envelope. The handler's payload fields are merged at the top level alongside these envelope fields; this endpoint's payload shape is not registered in the robot schema registry, so only the envelope is documented.",
					Properties: map[string]*Schema{
						"success":    {Type: "boolean"},
						"timestamp":  {Type: "string", Format: "date-time"},
						"request_id": {Type: "string"},
					},
					Required:             []string{"success"},
					AdditionalProperties: true,
				},
				"ErrorResponse": {
					Type: "object",
					Properties: map[string]*Schema{
						"success":    {Type: "boolean"},
						"error":      {Type: "string"},
						"error_code": {Type: "string"},
						"timestamp":  {Type: "string", Format: "date-time"},
						"request_id": {Type: "string"},
						"details":    {Type: "object", AdditionalProperties: true},
						"hint":       {Type: "string"},
					},
					Required: []string{"success", "error", "error_code", "timestamp"},
				},
			},
			SecuritySchemes: map[string]*SecurityScheme{
				"bearerAuth": {
					Type:         "http",
					Scheme:       "bearer",
					BearerFormat: "JWT",
					Description:  "Bearer token authentication",
				},
				"apiKey": {
					Type:        "apiKey",
					Name:        "X-API-Key",
					In:          "header",
					Description: "API key authentication via X-API-Key header",
				},
			},
		},
	}

	reflector := newOpenAPIReflector(spec.Components)
	tagSet := make(map[string]bool)
	for _, rt := range routes {
		op := buildRouterOperation(rt, spec.Components, reflector)
		if op.Tags != nil {
			for _, t := range op.Tags {
				tagSet[t] = true
			}
		}

		item := spec.Paths[rt.Pattern]
		switch rt.Method {
		case "GET":
			item.Get = op
		case "POST":
			item.Post = op
		case "PUT":
			item.Put = op
		case "PATCH":
			item.Patch = op
		case "DELETE":
			item.Delete = op
		default:
			// HEAD/OPTIONS/etc. are not part of the documented surface.
			continue
		}
		spec.Paths[rt.Pattern] = item
	}

	tags := make([]string, 0, len(tagSet))
	for tag := range tagSet {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	for _, tag := range tags {
		spec.Tags = append(spec.Tags, OpenAPITag{
			Name:        tag,
			Description: fmt.Sprintf("Operations related to %s", tag),
		})
	}

	return spec, nil
}

// buildRouterOperation builds the OpenAPI operation for one walked route.
func buildRouterOperation(rt RouterRoute, components *OpenAPIComponents, reflector *openapiReflector) *Operation {
	responseRef := "#/components/schemas/SuccessEnvelope"
	joined := false
	if rt.RobotSchema != "" {
		if name, ok := registerRobotComponent(components, rt.RobotSchema); ok {
			responseRef = "#/components/schemas/" + name
			joined = true
		}
	}

	summary := routeSummary(rt)
	description := fmt.Sprintf("Served route `%s %s`.", rt.Method, rt.Pattern)
	if rt.Handler != "" {
		description += fmt.Sprintf(" Handler: `%s`.", rt.Handler)
	}
	if joined {
		description += fmt.Sprintf(" Response shape joined from robot schema registry type `%s`; the envelope fields success/timestamp/request_id are merged at the top level.", rt.RobotSchema)
	} else {
		description += " Response payload is not registered in the robot schema registry; the generic success envelope documents only the envelope fields."
	}

	op := &Operation{
		Tags:        []string{routeTag(rt.Pattern)},
		Summary:     summary,
		Description: description,
		OperationID: routeOperationID(rt),
		Parameters:  extractPathParams(rt.Pattern),
		Responses: map[string]Response{
			"200": {
				Description: "Successful operation",
				Content: map[string]MediaType{
					"application/json": {Schema: &Schema{Ref: responseRef}},
				},
			},
			"400": errorResponse("Bad request"),
			"401": errorResponse("Unauthorized"),
			"500": errorResponse("Internal server error"),
		},
	}
	if rt.Pattern != "/health" && rt.Pattern != "/docs" && rt.Pattern != "/docs/" && !strings.Contains(rt.Pattern, "*") {
		op.Responses["429"] = errorResponse("Request rate limit exceeded (RATE_LIMITED). Retry-After gives the retry delay in seconds; X-RateLimit-Limit, X-RateLimit-Remaining and X-RateLimit-Reset describe the limiting bucket.")
	}
	if isAgentMailProjectRoute(rt.Pattern) {
		op.Parameters = append(op.Parameters, Parameter{
			Name:        "project",
			In:          "query",
			Description: "Existing absolute project directory on the server host. Overrides the configured project for this mail or reservation request only; omitted uses the server default. The effective project is fixed before execution and idempotency replay, and scopes reservation approvals and events.",
			Schema:      &Schema{Type: "string"},
		})
	}

	// Document the codes the handler actually writes (WS4 contract
	// fidelity): routes addressing one resource by path parameter can miss
	// (404), and the async jobs surface accepts with 202, rejects unknown
	// job types with 501, and refuses to cancel settled jobs with 409.
	if strings.Contains(rt.Pattern, "{") {
		op.Responses["404"] = errorResponse("Not found")
	}
	switch rt.Handler {
	case "handleCreateJob":
		accepted := op.Responses["200"]
		accepted.Description = "Job accepted for asynchronous execution"
		op.Responses["202"] = accepted
		delete(op.Responses, "200")
		op.Responses["501"] = errorResponse("Job type not implemented")
		op.Responses["503"] = errorResponse("Job admission closed, queue full, or receipt could not be checkpointed")
	case "handleEnsembleStopV1":
		op.Responses["409"] = errorResponse("SESSION_IDENTITY_CHANGED: the session name no longer resolves to the tmux session this ensemble ran in; nothing was killed")
	case "handleSessionDiffV1":
		// The diff is of the session's own project (resolveSessionDiffProject).
		op.Responses["404"] = errorResponse("SESSION_NOT_FOUND: the session does not exist, or it or one of its panes ended while its project was being resolved")
		op.Responses["409"] = errorResponse("CONFLICT: the session has no one project to diff: its live panes work in more than one project or outside any project directory, or every pane is dead and NTM recorded no project for it")
		op.Responses["500"] = errorResponse("INTERNAL_ERROR: tmux failed while the session or its project was being looked up (for a failure during project resolution, details.tmux_error classifies it), or the diff itself failed")
		op.Responses["503"] = errorResponse("SERVICE_UNAVAILABLE: the session's panes are on a remote tmux host, so its project is not a directory on this server")
		op.Responses["504"] = errorResponse("TIMEOUT: resolving the session's project was canceled or exceeded its time budget")
	case "handleCancelJob":
		op.Responses["409"] = errorResponse("Job is not cancellable in its current state")
		op.Responses["503"] = errorResponse("Cancellation signalled but its receipt could not be checkpointed")
	case "handlePolicyDecisionsV1":
		op.Parameters = append(op.Parameters,
			Parameter{
				Name:        "limit",
				In:          "query",
				Description: "Maximum policy decision records to return (positive integer, default 100).",
				Schema:      &Schema{Type: "integer"},
			},
			Parameter{
				Name:        "entity_type",
				In:          "query",
				Description: "Optional filter by decision entity type (e.g. session, pane, approval).",
				Schema:      &Schema{Type: "string"},
			},
			Parameter{
				Name:        "entity_id",
				In:          "query",
				Description: "Optional filter by decision entity identifier.",
				Schema:      &Schema{Type: "string"},
			},
		)
		op.Responses["503"] = errorResponse("Runtime state store not available")
	case "handleMetricsExportV1":
		op.Parameters = append(op.Parameters,
			Parameter{
				Name:        "format",
				In:          "query",
				Description: "Export format: json (default), csv, md (alias: markdown), or prometheus (alias: prom).",
				Schema:      &Schema{Type: "string"},
			},
			Parameter{
				Name:        "session",
				In:          "query",
				Description: "Optional session identifier to scope exported metrics (defaults to all sessions).",
				Schema:      &Schema{Type: "string"},
			},
		)
		okResp := op.Responses["200"]
		okResp.Content["text/csv"] = MediaType{Schema: &Schema{Type: "string"}}
		okResp.Content["text/markdown"] = MediaType{Schema: &Schema{Type: "string"}}
		okResp.Content["text/plain"] = MediaType{Schema: &Schema{Type: "string"}}
		op.Responses["200"] = okResp
	case "handleResumePipeline":
		op.Description += " By default this request waits for the resumed workflow and remains tied to the HTTP connection. Set background=true to resume a saved run in a detached worker that survives client disconnection and server exit. Completed runs require an explicit reset or force-iter replay that passes the canonical engine's safety checks. A 202 response acknowledges worker startup, not workflow completion; poll the existing run ID for status and use its cancel endpoint to stop it. Detached resume uses saved variables and rejects nonempty variable overrides. An omitted session is resolved from the checkpoint by the worker after it acquires run ownership."
		op.Description += " Recovery defaults to mode=continue, preserving completed work, and on_roster_change=abort. Explicit restart-failed, force-iter, or reset controls can repeat external side effects and remain subject to the canonical engine's receipt checks. After option validation, reset takes precedence over mode. max_resume_age optionally rejects stale checkpoints. The same recovery fields are accepted by pipeline_resume jobs; those jobs own their lifetime and reject background=true."
		synchronous := op.Responses["200"]
		synchronous.Description = "Synchronous resume completed"
		op.Responses["200"] = synchronous
		accepted := synchronous
		accepted.Description = "Detached resume accepted; response includes the saved run_id, workflow_id, session, pending status, progress, resumed=true, and background=true"
		op.Responses["202"] = accepted
		op.Responses["403"] = errorResponse("Missing pipelines:write permission")
		op.Responses["409"] = errorResponse("Pipeline already has a live execution owner")
		op.Responses["504"] = errorResponse("Detached startup canceled or timed out before authorization")
	case "handleRecoverPipeline":
		op.Description += " Uses the server's configured project, fixed for execution and HTTP idempotency replay; project and session overrides are not accepted. GET returns deliveries, commands, and selectors arrays containing receipt identities and acceptance eligibility without prompt, transcript, or captured output contents. POST records one explicit acceptance only; it does not launch work, signal processes, or infer settlement from a saved PID. Before accepting command or selector output, independently verify that the original process and all descendants have finished. Use the ordinary resume endpoint or a pipeline_resume job to continue."
		op.Responses["403"] = errorResponse("Missing pipelines:read for inspection or pipelines:write for acceptance")
		op.Responses["409"] = errorResponse("Run is owned, receipt is stale, or the recovery decision conflicts with saved state")
		if rt.Method == http.MethodPost {
			op.Responses["413"] = errorResponse("Encoded recovery request exceeds the server's 10 MiB body limit")
			op.Responses["422"] = errorResponse("Request redaction refused sensitive outcome data before persistence")
		}
		op.Responses["503"] = errorResponse("Configured project is unavailable or recovery storage failed; inspect recovery before retrying")
		op.Responses["504"] = errorResponse("Recovery canceled or timed out")
	}

	if rt.Method == "POST" || rt.Method == "PUT" || rt.Method == "PATCH" {
		op.RequestBody = &RequestBody{
			Content: map[string]MediaType{
				"application/json": {
					Schema: &Schema{Type: "object", AdditionalProperties: true},
				},
			},
		}
	}
	if rt.Handler == "handleRecoverPipeline" && rt.Method == http.MethodPost {
		op.RequestBody.Required = true
		op.RequestBody.Description = "One JSON object of at most 10 MiB including encoded output and metadata. Unknown fields are rejected. Exactly one of accept_delivery, accept_command, or accept_selector must be true. Every decision requires the exact receipt_token returned by inspection and an operator observation. Command and selector decisions additionally require explicit exit_code and output values; an empty string records observed empty output. Delivery decisions cannot supply outcome fields. Output is never truncated, and invalid UTF-8 or unpaired Unicode surrogates are rejected. Enabled redact/block modes reject detected secrets before persistence."
		op.RequestBody.Content["application/json"] = MediaType{Schema: &Schema{
			Type: "object",
			Properties: map[string]*Schema{
				"step_id":         {Type: "string", Description: "Exact step_id returned by inspection."},
				"receipt":         {Type: "string", Description: "Exact 64-character lowercase hexadecimal receipt_token returned by inspection."},
				"accept_delivery": {Type: "boolean", Description: "Accept the inspected agent delivery; mutually exclusive with accept_command and accept_selector."},
				"accept_command":  {Type: "boolean", Description: "Accept the independently verified final outcome of the inspected foreground command; requires exit_code and output."},
				"accept_selector": {Type: "boolean", Description: "Accept the independently verified final outcome of the inspected selector; requires exit_code and output."},
				"exit_code":       {Type: "integer", Description: "Explicit observed exit code from 0 to 255 for a command or selector. Omitted and null values are refused for these decisions."},
				"output":          {Type: "string", Description: "Complete observed UTF-8 output, including an explicit empty string when no output was produced. Use stdout for selectors and commands with output_parse, otherwise combined stdout and stderr. The encoded request and frozen capture limits apply; binary selector output can be recovered through the CLI."},
				"reason":          {Type: "string", Description: "Operator observation; after trimming whitespace, 1 to 4096 UTF-8 bytes. Enabled redact/block modes reject detected secrets with 422 SECRETS_DETECTED before persistence; submitted values are never replaced with placeholders."},
			},
			Required:             []string{"step_id", "receipt", "reason"},
			AdditionalProperties: false,
		}}
	}
	applyReflectedRouteSchemas(rt, op, reflector, joined)
	if rt.Handler == "handleResumePipeline" && rt.Method == http.MethodPost {
		op.RequestBody.Description = "Resume the saved run; an empty body preserves synchronous behavior, saved session/variables, and completed work. Otherwise supply exactly one JSON object; unknown fields and trailing JSON are rejected."
		// Reflect the executable request so accepted controls and their types
		// cannot drift from the served contract. Only policy prose lives here.
		if request := components.Schemas["PipelineResumeRequest"]; request != nil {
			request.AdditionalProperties = false
			for name, description := range map[string]string{
				"background":                      "Start a detached worker for a saved run and return 202 after startup is accepted. Defaults to false; completed runs require an explicit reset or force-iter replay that passes the canonical safety checks.",
				"iteration":                       "Zero-based iteration index used with mode=force-iter. Defaults to 0 and must be nonnegative in that mode.",
				"max_materialized_step_nodes":     "Zero or a positive transient step-planning limit for this attempt. Zero uses the saved workflow.",
				"max_resume_age":                  "Maximum checkpoint age using Go duration units (for example 24h), or an integer number of days or weeks (7d, 2w). Omitted or zero disables the age limit; negative or overflowing durations are rejected.",
				"max_selector_output_bytes_total": "Zero or a positive selector-output byte budget for this attempt. Zero uses the saved workflow.",
				"max_step_count_total":            "Zero or a positive distinct runtime-step admission limit for this attempt. Zero uses the saved workflow.",
				"mode":                            "Recovery mode: continue (default), restart-failed, or force-iter. Explicit replay modes can repeat external side effects; force-iter replays the selected iteration and later ones.",
				"on_roster_change":                "Session-change policy: abort (default) or proceed. Changing the saved session requires explicit proceed and remains subject to receipt safety checks.",
				"reset":                           "Defaults to false, preserving completed work. Set true to restart the workflow and clear completed step outputs and iteration state; external side effects may repeat. After option validation, reset takes precedence over mode. This also permits detached replay of a completed run, subject to canonical safety checks.",
				"session":                         "Optional session override; omitted keeps the saved session. A different session requires on_roster_change=proceed and remains subject to normal resume identity checks.",
				"step_id":                         "Top-level iteration step ID required with mode=force-iter.",
				"variables":                       "Variable overrides for synchronous resume and pipeline_resume jobs. A nonempty object is rejected when background=true; detached resume retains saved variables.",
			} {
				if property := request.Properties[name]; property != nil {
					property.Description = description
				}
			}
		}
	}
	return op
}

func errorResponse(description string) Response {
	return Response{
		Description: description,
		Content: map[string]MediaType{
			"application/json": {
				Schema: &Schema{Ref: "#/components/schemas/ErrorResponse"},
			},
		},
	}
}

// routeOperationID derives a stable operationId from method+pattern (handler
// names are not used: anonymous closures have none, and operationIds must be
// unique and deterministic).
func routeOperationID(rt RouterRoute) string {
	p := rt.Pattern
	// Distinguish trailing-slash patterns ("/docs" vs "/docs/") so ids stay unique.
	if strings.HasSuffix(p, "/") && p != "/" {
		p += "index"
	}
	p = strings.Trim(p, "/")
	p = strings.NewReplacer("{", "", "}", "", "/", "_", "-", "_", ".", "_", "*", "wildcard").Replace(p)
	if p == "" {
		p = "root"
	}
	return strings.ToLower(rt.Method) + "_" + p
}

// routeSummary derives a human-readable summary from the handler name when
// present, else from the route itself.
func routeSummary(rt RouterRoute) string {
	if rt.Handler != "" {
		name := strings.TrimPrefix(rt.Handler, "handle")
		name = strings.TrimSuffix(name, "V1")
		words := camelToSnake(name)
		words = strings.ReplaceAll(words, "_", " ")
		if words != "" {
			return strings.ToUpper(words[:1]) + words[1:]
		}
	}
	return fmt.Sprintf("%s %s", rt.Method, rt.Pattern)
}

// routeTag buckets a route by its first meaningful path segment.
func routeTag(pattern string) string {
	p := strings.TrimPrefix(pattern, "/api/v1")
	legacy := false
	if rest, ok := strings.CutPrefix(p, "/api"); ok && rest != p {
		p = rest
		legacy = true
	}
	seg := strings.Trim(p, "/")
	if idx := strings.Index(seg, "/"); idx >= 0 {
		seg = seg[:idx]
	}
	seg = strings.TrimSuffix(seg, ".json")
	if seg == "" || strings.HasPrefix(seg, "{") {
		seg = "system"
	}
	if legacy {
		return "legacy-" + seg
	}
	return seg
}

// registerRobotComponent converts the robot registry's JSON Schema for the
// given schema type into OpenAPI component schemas (rewriting #/definitions/
// refs to #/components/schemas/) and returns the top-level component name.
func registerRobotComponent(components *OpenAPIComponents, schemaType string) (string, bool) {
	binding, ok := robot.GetRobotRegistry().SchemaBinding(schemaType)
	if !ok {
		return "", false
	}
	t := reflect.TypeOf(binding)
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	name := t.Name()
	if name == "" {
		return "", false
	}

	out, err := robot.GetSchema(schemaType)
	if err != nil || out == nil || out.Schema == nil {
		return "", false
	}
	js := out.Schema

	if components.Schemas == nil {
		components.Schemas = make(map[string]*Schema)
	}
	if _, exists := components.Schemas[name]; !exists {
		top := convertRobotSchema(&robot.JSONSchema{
			Description: js.Description,
			Type:        js.Type,
			Required:    js.Required,
			Properties:  js.Properties,
			Enum:        js.Enum,
		})
		if top.Description == "" {
			top.Description = fmt.Sprintf("Robot schema registry type %s (robot schema key %q).", name, schemaType)
		}
		components.Schemas[name] = top
	}

	// Lift nested definitions into components in sorted (deterministic) order.
	defNames := make([]string, 0, len(js.Definitions))
	for defName := range js.Definitions {
		defNames = append(defNames, defName)
	}
	sort.Strings(defNames)
	for _, defName := range defNames {
		if _, exists := components.Schemas[defName]; exists {
			continue
		}
		components.Schemas[defName] = convertRobotSchema(js.Definitions[defName])
	}

	return name, true
}

// convertRobotSchema converts a robot JSONSchema node to an OpenAPI schema
// node, rewriting internal definition refs to component refs.
func convertRobotSchema(js *robot.JSONSchema) *Schema {
	if js == nil {
		return nil
	}
	s := &Schema{
		Type:        js.Type,
		Format:      js.Format,
		Description: js.Description,
		Required:    js.Required,
		Enum:        js.Enum,
	}
	if len(js.Enum) > 0 {
		s.Enum = append([]any(nil), js.Enum...)
	}
	if js.Ref != "" {
		s.Ref = strings.Replace(js.Ref, "#/definitions/", "#/components/schemas/", 1)
	}
	if js.Items != nil {
		s.Items = convertRobotSchema(js.Items)
	}
	if len(js.Properties) > 0 {
		s.Properties = make(map[string]*Schema, len(js.Properties))
		for k, v := range js.Properties {
			s.Properties[k] = convertRobotSchema(v)
		}
	}
	if js.AdditionalProperties != nil {
		conv := convertRobotSchema(js.AdditionalProperties)
		// An empty schema means "any value"; encode as boolean true for brevity.
		if conv != nil && conv.Type == "" && conv.Ref == "" && len(conv.Properties) == 0 && conv.Items == nil && len(conv.Enum) == 0 {
			s.AdditionalProperties = true
		} else {
			s.AdditionalProperties = conv
		}
	}
	return s
}

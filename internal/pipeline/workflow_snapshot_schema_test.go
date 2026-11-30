package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
)

// This intentionally uses the actual workflow schema's shorthand decoders,
// normalization, and strict YAML parser, not a second snapshot-only parser.
func TestWorkflowSnapshotPreservesStructuredSchema(t *testing.T) {
	var workflow Workflow
	err := json.Unmarshal([]byte(`{
		"schema_version":"2.0",
		"name":"structured-snapshot",
		"notes":["saved definition", "resumable"],
		"vars":{"env":{"type":"string","default":"test"}},
		"settings":{"timeout":"30s","limits":{"max_selector_output_bytes_total":128,"max_step_count_total":1,"max_materialized_step_nodes":1}},
		"steps":[
			{"id":"first","command":"echo ${vars.env}","timeout":"2s"},
			{"id":"fanout","depends_on":["first"],"parallel":{"steps":[
				{"id":"left","command":"true"},
				{"id":"right","command":"true"}
			]}}
		]
	}`), &workflow)
	if err != nil {
		t.Fatal(err)
	}
	frozen, path, err := SnapshotWorkflow(context.Background(), t.TempDir(), &workflow)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, validation, err := LoadResumeWorkflow(path)
	if err != nil || !validation.Valid {
		t.Fatalf("structured snapshot is not resumable: %+v %v", validation, err)
	}
	if !reflect.DeepEqual(frozen, reloaded) {
		t.Fatal("resume changed normalized variables, durations, parallel steps, or dependencies")
	}
	if len(reloaded.Steps) != 2 || len(reloaded.Steps[1].Parallel.Steps) != 2 || reloaded.Vars["env"].Default != "test" {
		t.Fatalf("snapshot dropped structured workflow fields: %+v", reloaded)
	}
	if reloaded.Settings.Limits.MaxSelectorOutputBytesTotal != 128 {
		t.Fatalf("snapshot lost selector output budget: %+v", reloaded.Settings.Limits)
	}
	if reloaded.Settings.Limits.MaxStepCountTotal != 1 || reloaded.Settings.Limits.MaxMaterializedStepNodes != 1 {
		t.Fatalf("snapshot lost admission policy needed for attempt-local recovery: %+v", reloaded.Settings.Limits)
	}
}

func TestWorkflowSnapshotUsesYAMLSchemaMarshalers(t *testing.T) {
	// Encoding this struct as JSON and reading it as YAML is NOT a round trip:
	// PaneSpec and IntOrExpr JSON encode as objects, whereas their YAML
	// decoders accept only scalars. ParallelSpec has the same mismatch.
	workflow := &Workflow{
		SchemaVersion: "2.0", Name: "schema-marshalers",
		Steps: []Step{{
			ID: "prompt", Prompt: "review this project",
			Pane: PaneSpec{Index: 1}, OnFailure: OnFailureSpec{Action: "retry", RetryCount: 2},
		}},
	}
	_, path, err := SnapshotWorkflow(context.Background(), t.TempDir(), workflow)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, validation, err := LoadAndValidate(path)
	if err != nil || !validation.Valid {
		t.Fatalf("native YAML snapshot rejected: %+v %v", validation, err)
	}
	// Normalize folds the on_failure retry alias into the canonical
	// on_error/retry_count pair, so the policy survives in that form.
	if step := reloaded.Steps[0]; step.Pane.Index != 1 || step.OnError != ErrorActionRetry || step.RetryCount != 2 {
		t.Fatalf("schema marshalers lost selector or retry policy: %+v", reloaded.Steps[0])
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "pane: 1") {
		t.Fatalf("snapshot is not using native YAML field representations: %s %v", data, err)
	}
}

func TestWorkflowSnapshotPreservesDynamicNumericValues(t *testing.T) {
	t.Parallel()
	const values = `{"identifier":9007199254740993,"fraction":0.10000000000000000001,"tiny":1e-1000,"huge":1e1000,"zero":0.0,"negative_zero":-0.00e999999,"text":"9007199254740993"}`
	var original Workflow
	if err := json.Unmarshal([]byte(`{
		"schema_version":"2.0", "name":"numeric-snapshot",
		"vars":{"rows":{"type":"array","default":[`+values+`]}},
		"defaults":`+values+`,
		"steps":[
			{"id":"command","command":"true","args":`+values+`},
			{"id":"route","branch":"chosen","branches":{"chosen":{
				"id":"child","command":"true","retry_count":2,"args":`+values+`
			}}}
		]
	}`), &original); err != nil {
		t.Fatal(err)
	}
	frozen, path, err := SnapshotWorkflow(context.Background(), t.TempDir(), &original)
	if err != nil {
		t.Fatal(err)
	}
	reloaded, validation, err := LoadResumeWorkflow(path)
	if err != nil || !validation.Valid {
		t.Fatalf("numeric snapshot cannot resume: %+v %v", validation, err)
	}
	if !reflect.DeepEqual(frozen, reloaded) {
		t.Fatal("ordinary resume parsing changed numeric workflow values")
	}
	assertValues := func(t *testing.T, fields map[string]interface{}) {
		t.Helper()
		for key, want := range map[string]string{
			"identifier": "9007199254740993", "fraction": "0.10000000000000000001", "tiny": "1e-1000", "huge": "1e1000",
		} {
			encoded, err := json.Marshal(fields[key])
			if err != nil || string(encoded) != want {
				t.Fatalf("%s = %v (%T), encoded as %s, want number %s: %v", key, fields[key], fields[key], encoded, want, err)
			}
		}
		if fields["text"] != "9007199254740993" {
			t.Fatalf("numeric-looking text was changed: %#v", fields["text"])
		}
		wrong, err := EvaluateForeachFilter("item.zero || item.negative_zero || item.tiny <= 0 || item.identifier == 9007199254740992", FilterContext{Item: fields})
		if err != nil || wrong {
			t.Fatalf("snapshot changed numeric truthiness or comparison: wrong=%t err=%v values=%#v", wrong, err, fields)
		}
	}
	for name, workflow := range map[string]*Workflow{"original": &original, "frozen": frozen, "reloaded": reloaded} {
		t.Run(name, func(t *testing.T) {
			assertValues(t, workflow.Defaults)
			assertValues(t, workflow.Vars["rows"].Default.([]interface{})[0].(map[string]interface{}))
			assertValues(t, workflow.Steps[0].Args)
			children, err := parseBranchSteps(workflow.Steps[1].Branches["chosen"], "route", "chosen")
			if err != nil || len(children) != 1 || children[0].RetryCount != 2 {
				t.Fatalf("dynamic branch lost its typed retry policy: %+v %v", children, err)
			}
			assertValues(t, children[0].Args)
		})
	}
}

func TestWorkflowDynamicYAMLRetainsValidationAndAliases(t *testing.T) {
	t.Parallel()
	const workflow = "schema_version: '2.0'\nname: numeric-yaml\nsteps:\n  - id: noop\n    command: 'true'\n"
	for name, invalid := range map[string]string{
		"duplicate keys":  "defaults:\n  nested: {same: 1, same: 2}\n",
		"duplicate merge": "defaults:\n  a: &a {x: 1}\n  b: &b {y: 2}\n  merged:\n    <<: *a\n    <<: *b\n",
		"complex key":     "defaults:\n  nested:\n    ? [a, b]\n    : invalid\n",
		"recursive alias": "defaults:\n  nested: &loop {self: *loop}\n",
		"invalid int tag": "defaults:\n  number: !!int 1.5\n",
		"unknown field":   "vars:\n  rows:\n    default: []\n    misspelled: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseString(workflow+invalid, "yaml"); err == nil {
				t.Fatalf("numeric decoding bypassed ordinary YAML validation: %s", invalid)
			}
		})
	}
	parsed, err := ParseString(workflow+`defaults:
  explicit_float: !!float 2
  decimal_float: 2.0
  negative_float_zero: !!float -0
  unsigned_integer: 18446744073709551615
  base: &base
    identifier: 9007199254740993
    fraction: 0.10000000000000000001
  derived:
    <<: *base
    text: "9007199254740993"
  numeric_keys:
    1: one
`, "yaml")
	if err != nil {
		t.Fatal(err)
	}
	derived := parsed.Defaults["derived"].(map[string]interface{})
	for _, key := range []string{"explicit_float", "decimal_float"} {
		if value, ok := parsed.Defaults[key].(float64); !ok || value != 2 {
			t.Fatalf("YAML float %s lost its native kind: %v (%T)", key, parsed.Defaults[key], parsed.Defaults[key])
		}
	}
	if value, ok := parsed.Defaults["negative_float_zero"].(float64); !ok || value != 0 || !math.Signbit(value) {
		t.Fatalf("explicit floating zero lost its kind or sign: %v (%T)", parsed.Defaults["negative_float_zero"], parsed.Defaults["negative_float_zero"])
	}
	if value, ok := parsed.Defaults["unsigned_integer"].(uint64); !ok || fmt.Sprintf("%d", value) != "18446744073709551615" {
		t.Fatalf("YAML unsigned integer lost native formatting: %v (%T)", parsed.Defaults["unsigned_integer"], parsed.Defaults["unsigned_integer"])
	}
	if encoded, err := json.Marshal(derived); err != nil || string(encoded) != `{"fraction":0.10000000000000000001,"identifier":9007199254740993,"text":"9007199254740993"}` {
		t.Fatalf("YAML merge changed exact numbers or string values: %s %v", encoded, err)
	}
	keys, ok := parsed.Defaults["numeric_keys"].(map[interface{}]interface{})
	if !ok || keys[1] != "one" {
		t.Fatalf("numeric mapping keys changed type: %#v", parsed.Defaults["numeric_keys"])
	}
}

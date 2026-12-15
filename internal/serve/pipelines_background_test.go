//go:build unix

package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Dicklesworthstone/ntm/internal/pipeline"
)

// A real HTTP server launches the work in a separate Go process and then exits.
// The second dependent step cannot be started by a shell orphaned when the
// server died: only the surviving canonical workflow executor can dispatch it.
func TestRESTBackgroundPipelineSurvivesServerExit(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"file", "inline"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			id := launchAPIDetachedFixture(t, root, mode)
			if err := os.WriteFile(filepath.Join(root, "release"), []byte("ready"), 0600); err != nil {
				t.Fatal(err)
			}
			state := awaitAPIDetachedState(t, root, id, pipeline.StatusCompleted)
			if state.Steps["finish"].Status != pipeline.StatusCompleted {
				t.Fatal("dependent step was never scheduled after the launching server exited")
			}
			data, err := os.ReadFile(filepath.Join(root, "result"))
			if err != nil || string(data) != "completed" {
				t.Fatalf("dependent command did not complete: %q %v", data, err)
			}

			// A freshly constructed server must inspect and list the configured
			// project even though its own cwd is elsewhere and registry is empty.
			srv := &Server{projectDir: root}
			inspect := httptest.NewRecorder()
			srv.handleGetPipeline(inspect, apiDetachedRequest(http.MethodGet, id))
			if inspect.Code != http.StatusOK || !strings.Contains(inspect.Body.String(), `"completed"`) {
				t.Fatalf("fresh server cannot inspect result: %d %s", inspect.Code, inspect.Body.String())
			}
			listed := httptest.NewRecorder()
			srv.handleListPipelines(listed, httptest.NewRequest(http.MethodGet, "/api/v1/pipelines", nil))
			var list struct {
				Pipelines []pipeline.PipelineSummary `json:"pipelines"`
			}
			if err := json.Unmarshal(listed.Body.Bytes(), &list); err != nil || listed.Code != http.StatusOK || len(list.Pipelines) != 1 || list.Pipelines[0].RunID != id {
				t.Fatalf("fresh server lost configured-project run: %v %d %s", err, listed.Code, listed.Body.String())
			}

			// Replay the worker's actual ordered events after producer exit.
			// The stream footer is drained before run ownership is released.
			var kinds []string
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err = pipeline.FollowBackgroundProgress(ctx, root, id, func(event pipeline.ProgressEvent) {
				if _, ok := pipelineEventTypeFromProgressType(event.Type); ok {
					kinds = append(kinds, event.Type+":"+event.StepID)
				}
			})
			want := "workflow_start:,step_complete:gate,step_complete:finish,workflow_complete:"
			if err != nil || strings.Join(kinds, ",") != want {
				t.Fatalf("detached progress was lost or fabricated: %v %v", kinds, err)
			}
		})
	}
}

func TestRESTBackgroundPipelineFreshServerCancelsActualWorker(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := launchAPIDetachedFixture(t, root, "inline")
	srv := &Server{projectDir: root}
	rec := httptest.NewRecorder()
	srv.handleCancelPipeline(rec, apiDetachedRequest(http.MethodPost, id))
	var response struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusAccepted || response.Status != "cancellation_requested" {
		t.Fatalf("fresh-server cancellation was not acknowledged by the worker: %d %s %v", rec.Code, rec.Body.String(), err)
	}
	awaitAPIDetachedState(t, root, id, pipeline.StatusCancelled)
	if _, err := os.Stat(filepath.Join(root, "result")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancellation allowed dependent dispatch: %v", err)
	}
	var terminal []pipeline.ProgressEvent
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pipeline.FollowBackgroundProgress(ctx, root, id, func(event pipeline.ProgressEvent) {
		if event.Type == "workflow_error" || event.Type == "workflow_complete" {
			terminal = append(terminal, event)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(terminal) != 1 || terminal[0].Type != "workflow_error" {
		t.Fatalf("cancelled worker published a successful or missing terminal event: %+v", terminal)
	}
}

func TestRESTBackgroundPipelineRejectsBeforeAcceptingWork(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"cancelled", "storage", "variables"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			srv := &Server{projectDir: root}
			workflow := &pipeline.Workflow{SchemaVersion: "2.0", Name: "reject", Steps: []pipeline.Step{
				{ID: "work", Command: fmt.Sprintf("printf dispatched > %q", filepath.Join(root, "marker"))},
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var vars map[string]interface{}
			switch mode {
			case "cancelled":
				cancel()
			case "storage":
				parent := filepath.Join(root, ".ntm", "pipelines")
				if err := os.MkdirAll(parent, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(parent, "background"), []byte("retain evidence"), 0600); err != nil {
					t.Fatal(err)
				}
			case "variables":
				vars = map[string]interface{}{"unserializable": make(chan int)}
			}
			out := srv.execPipelineInline(ctx, workflow, "rejected", vars, true)
			if out.Success || out.Error == "" || out.Status == "running" || out.Status == "pending" {
				t.Fatalf("unaccepted work reported success: %+v", out)
			}
			if _, err := os.Stat(filepath.Join(root, "marker")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rejected request dispatched work: %v", err)
			}
			if _, err := pipeline.LoadState(root, out.RunID); err == nil {
				t.Fatal("rejected request published execution state")
			}
			if mode == "cancelled" {
				if _, err := os.Stat(filepath.Join(root, ".ntm")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("pre-cancelled request created background artifacts")
				}
			}
		})
	}
}

func TestRESTPipelineListUsesConfiguredProjectAndReportsUnreadableStates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	srv := &Server{projectDir: root}
	when := time.Now().Add(-time.Hour)
	for _, id := range []string{"run-b", "run-a"} {
		if err := pipeline.SaveState(root, &pipeline.ExecutionState{
			RunID: id, WorkflowID: "scoped", Status: pipeline.StatusCompleted, StartedAt: when,
		}); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, ".ntm", "pipelines", "run-broken.json")
	if err := os.WriteFile(path, []byte("broken; do not hide me"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.handleListPipelines(rec, httptest.NewRequest(http.MethodGet, "/api/v1/pipelines", nil))
	var response struct {
		Pipelines []pipeline.PipelineSummary `json:"pipelines"`
		Warnings  []string                   `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusOK || len(response.Pipelines) != 2 {
		t.Fatalf("scoped listing: %v %d %s", err, rec.Code, rec.Body.String())
	}
	if response.Pipelines[0].RunID != "run-a" || response.Pipelines[1].RunID != "run-b" {
		t.Fatalf("nondeterministic tie ordering: %+v", response.Pipelines)
	}
	if len(response.Warnings) != 1 || !strings.Contains(response.Warnings[0], "run-broken") {
		t.Fatalf("unreadable checkpoint silently omitted: %+v", response.Warnings)
	}
	empty := &Server{projectDir: t.TempDir()}
	if empty.pipelineSnapshot("run-a") != nil {
		t.Fatal("pipeline inspection crossed project boundaries")
	}
}

func apiDetachedRequest(method, id string) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/pipelines/"+id, nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("id", id)
	return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
}

func launchAPIDetachedFixture(t *testing.T, root, mode string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAPIDetachedPipelineProcess$", "--", "launcher", root, mode)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output() // Returns only once the launching server is gone.
	if err != nil {
		t.Fatalf("launching HTTP server: %v\n%s\n%s", err, data, stderr.String())
	}
	var out pipeline.PipelineRunOutput
	if err := json.Unmarshal(data, &out); err != nil || !out.Success || out.RunID == "" {
		t.Fatalf("background HTTP response: %v %s\n%s", err, data, stderr.String())
	}
	registerAPIDetachedCleanup(t, root, out.RunID)
	return out.RunID
}

func registerAPIDetachedCleanup(t *testing.T, root, runID string) {
	t.Helper()
	// Registered AFTER t.TempDir() so LIFO runs this cleanup BEFORE TempDir's RemoveAll.
	// Fencing on AcquireRunControl guarantees the detached worker process has finished
	// RunControl.Close() (including its atomic .owner write and lock release) before
	// TempDir removes .ntm/pipelines/control (GH #376).
	t.Cleanup(func() {
		controlDir := filepath.Join(root, ".ntm", "pipelines", "control")
		if _, err := os.Stat(controlDir); errors.Is(err, os.ErrNotExist) {
			t.Logf("detached run control cleanup: run_id=%s control_dir=%s state=absent", runID, controlDir)
			return
		}

		// Allow enough headroom for a detached worker's SIGTERM grace period plus
		// final progress/owner fsyncs under Linux disk I/O contention before
		// TempDir runs RemoveAll.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var (
			wg              sync.WaitGroup
			lockReleasedAt  string
			controlClosedAt string
			lastCancelErr   error
			fenceErr        error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()

			if st, err := pipeline.LoadState(root, runID); err == nil && (st.Status == pipeline.StatusRunning || st.Status == pipeline.StatusPending) {
				if cancelErr := pipeline.RequestRunCancellation(ctx, root, runID); cancelErr != nil && !errors.Is(cancelErr, pipeline.ErrRunControlUnavailable) {
					lastCancelErr = cancelErr
				}
			}
			for {
				fence, err := pipeline.AcquireRunControl(ctx, root, runID)
				if err == nil {
					lockReleasedAt = time.Now().UTC().Format(time.RFC3339Nano)
					fence.Close()
					controlClosedAt = time.Now().UTC().Format(time.RFC3339Nano)
					return
				}
				if ctx.Err() != nil {
					fenceErr = err
					return
				}
				if errors.Is(err, pipeline.ErrRunAlreadyOwned) {
					if st, loadErr := pipeline.LoadState(root, runID); loadErr == nil && (st.Status == pipeline.StatusRunning || st.Status == pipeline.StatusPending) {
						if cancelErr := pipeline.RequestRunCancellation(ctx, root, runID); cancelErr != nil && !errors.Is(cancelErr, pipeline.ErrRunControlUnavailable) {
							lastCancelErr = cancelErr
						}
					}
					continue
				}
				select {
				case <-ctx.Done():
					fenceErr = ctx.Err()
					return
				case <-ticker.C:
				}
			}
		}()

		wg.Wait()
		goroutineJoinedAt := time.Now().UTC().Format(time.RFC3339Nano)
		t.Logf("detached run control cleanup: run_id=%s control_dir=%s lock_released_at=%s control_closed_at=%s goroutine_joined_at=%s cancel_err=%v err=%v",
			runID, controlDir, lockReleasedAt, controlClosedAt, goroutineJoinedAt, lastCancelErr, fenceErr)
		if fenceErr != nil {
			t.Errorf("detached worker for run %s did not release run control before TempDir cleanup: %v", runID, fenceErr)
		}
	})
}

func awaitAPIDetachedState(t *testing.T, root, id string, want pipeline.ExecutionStatus) *pipeline.ExecutionState {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	var last *pipeline.ExecutionState
	for time.Now().Before(deadline) {
		state, err := pipeline.LoadState(root, id)
		if err == nil {
			last = state
			if state.Status == want {
				return state
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	log, _ := os.ReadFile(filepath.Join(root, ".ntm", "pipelines", "background", id+".log"))
	t.Fatalf("worker did not reach %s: %+v\n%s", want, last, log)
	return nil
}

func TestAPIDetachedPipelineProcess(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "__pipeline-worker" && len(os.Args) == i+4 && os.Args[i+1] == "--" {
			if err := pipeline.RunBackgroundWorker(context.Background(), os.Args[i+2], os.Args[i+3], os.Stdin); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	for i, arg := range os.Args {
		if arg != "launcher" || len(os.Args) != i+3 {
			continue
		}
		root, mode := os.Args[i+1], os.Args[i+2]
		pipeline.BackgroundWorkerFlags = func() ([]string, error) {
			return []string{"-test.run=^TestAPIDetachedPipelineProcess$", "--"}, nil
		}
		if mode == "resume" {
			srv := NewHermeticServer("test")
			srv.projectDir = root
			httpServer := httptest.NewServer(srv.Router())
			defer httpServer.Close()
			client := &http.Client{Timeout: 5 * time.Second}
			response, err := client.Post(httpServer.URL+"/api/v1/pipelines/"+apiDetachedResumeRunID+"/resume",
				"application/json", strings.NewReader(`{"background":true}`))
			if err != nil {
				t.Fatal(err)
			}
			result, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != http.StatusAccepted {
				t.Fatalf("POST background resume: %v %d %s", err, response.StatusCode, result)
			}
			awaitAPIDetachedState(t, root, apiDetachedResumeRunID, pipeline.StatusRunning)
			fmt.Fprint(os.Stdout, string(result))
			// The worker must continue after the entire HTTP server exits.
			os.Exit(0)
		}
		gate := fmt.Sprintf("printf ready > %q; n=0; while [ ! -f %q ]; do n=$((n+1)); [ \"$n\" -ge 200 ] && exit 9; sleep 0.05; done", filepath.Join(root, "started"), filepath.Join(root, "release"))
		workflow := map[string]interface{}{
			"schema_version": "2.0", "name": "detached-http",
			"steps": []interface{}{
				map[string]interface{}{"id": "gate", "command": gate},
				map[string]interface{}{"id": "finish", "depends_on": []string{"gate"}, "command": fmt.Sprintf("printf completed > %q", filepath.Join(root, "result"))},
			},
		}
		body := map[string]interface{}{"session": "detachedhttp", "background": true}
		srv := &Server{projectDir: root}
		handler := srv.handleExecPipeline
		if mode == "file" {
			// JSON maps are valid YAML and do not bypass native schema scalar
			// hooks by serializing zero-valued PaneSpec or Duration structs.
			data, _ := json.Marshal(workflow)
			path := filepath.Join(root, "flow.yaml")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			body["workflow_file"] = path
			handler = srv.handleRunPipeline
		} else {
			body["workflow"] = workflow
		}
		httpServer := httptest.NewServer(http.HandlerFunc(handler))
		defer httpServer.Close()
		data, _ := json.Marshal(body)
		client := &http.Client{Timeout: 15 * time.Second}
		response, err := client.Post(httpServer.URL, "application/json", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		result, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("POST background: %v %d %s", err, response.StatusCode, result)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(root, "started")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("accepted request did not start the real command")
			}
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprint(os.Stdout, string(result))
		// Terminate the entire launching server, not just its HTTP handler.
		os.Exit(0)
	}
}

func TestRESTPipelineCancellationUsesProjectOwnerNotCollidingRegistry(t *testing.T) {
	t.Parallel()
	for _, hasOwner := range []bool{true, false} {
		t.Run(fmt.Sprintf("owner=%v", hasOwner), func(t *testing.T) {
			root, foreignRoot := t.TempDir(), t.TempDir()
			id := pipeline.GenerateRunID()
			state := &pipeline.ExecutionState{RunID: id, WorkflowID: "local", Session: "local", Status: pipeline.StatusRunning}
			if err := pipeline.SaveState(root, state); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(root, ".ntm", "pipelines", id+".json"))
			if err != nil {
				t.Fatal(err)
			}
			foreignCtx, cancelForeign := context.WithCancel(context.Background())
			defer cancelForeign()
			foreignConfig := pipeline.DefaultExecutorConfig("foreign")
			foreignConfig.ProjectDir = foreignRoot
			pipeline.RegisterPipeline(pipeline.NewTrackedExecution(id, "foreign", "foreign", 1, pipeline.NewExecutor(foreignConfig), cancelForeign))
			t.Cleanup(func() {
				pipeline.UpdatePipelineFromState(id, &pipeline.ExecutionState{RunID: id, Status: pipeline.StatusCompleted})
			})
			var owner *pipeline.RunControl
			if hasOwner {
				owner, err = pipeline.AcquireRunControl(context.Background(), root, id)
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
			}
			srv := &Server{projectDir: root}
			rec := httptest.NewRecorder()
			srv.handleCancelPipeline(rec, apiDetachedRequest(http.MethodDelete, id))
			if foreignCtx.Err() != nil {
				t.Fatal("cancellation selected another project's colliding registry entry")
			}
			if hasOwner {
				if rec.Code != http.StatusAccepted || owner.Context().Err() == nil || !strings.Contains(rec.Body.String(), `"cancellation_requested"`) {
					t.Fatalf("configured owner did not acknowledge cancellation: %d %s", rec.Code, rec.Body.String())
				}
			} else if rec.Code != http.StatusConflict {
				t.Fatalf("unowned state cancelled a registry handle: %d %s", rec.Code, rec.Body.String())
			}
			after, err := os.ReadFile(filepath.Join(root, ".ntm", "pipelines", id+".json"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("controller forged terminal state before executor cleanup")
			}
		})
	}
}

func TestRESTPipelineCancellationHonorsPreCanceledRequests(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := pipeline.GenerateRunID()
	if err := pipeline.SaveState(root, &pipeline.ExecutionState{RunID: id, Status: pipeline.StatusRunning}); err != nil {
		t.Fatal(err)
	}
	owner, err := pipeline.AcquireRunControl(context.Background(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	registeredCtx, cancelRegistered := context.WithCancel(context.Background())
	defer cancelRegistered()
	pipeline.RegisterPipeline(pipeline.NewTrackedExecution(id, "local", "local", 1, pipeline.NewExecutor(pipeline.DefaultExecutorConfig("local")), cancelRegistered))
	t.Cleanup(func() {
		pipeline.UpdatePipelineFromState(id, &pipeline.ExecutionState{RunID: id, Status: pipeline.StatusCompleted})
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	req := apiDetachedRequest(http.MethodPost, id)
	// Preserve the route context while replacing its cancellation parent.
	route := chi.NewRouteContext()
	route.URLParams.Add("id", id)
	req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, route))
	(&Server{projectDir: root}).handleCancelPipeline(rec, req)
	if rec.Code != http.StatusConflict || owner.Context().Err() != nil || registeredCtx.Err() != nil {
		t.Fatalf("pre-canceled request changed a live execution: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRESTPipelineInspectionNeverFallsBackToForeignRegistry(t *testing.T) {
	t.Parallel()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	id := pipeline.GenerateRunID()
	foreignConfig := pipeline.DefaultExecutorConfig("foreign")
	foreignConfig.ProjectDir = t.TempDir()
	foreignCtx, cancelForeign := context.WithCancel(context.Background())
	defer cancelForeign()
	pipeline.RegisterPipeline(pipeline.NewTrackedExecution(id, "foreign-secret", "foreign", 1, pipeline.NewExecutor(foreignConfig), cancelForeign))
	t.Cleanup(func() {
		pipeline.UpdatePipelineFromState(id, &pipeline.ExecutionState{RunID: id, Status: pipeline.StatusCompleted})
	})
	srv := &Server{projectDir: cwd}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec := httptest.NewRecorder()
		if method == http.MethodGet {
			srv.handleGetPipeline(rec, apiDetachedRequest(method, id))
		} else {
			srv.handleCancelPipeline(rec, apiDetachedRequest(method, id))
		}
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "foreign-secret") || foreignCtx.Err() != nil {
			t.Fatalf("cwd-scoped request used a foreign registry entry: %d %s", rec.Code, rec.Body.String())
		}
	}
}

const apiDetachedResumeRunID = "run-http-detached-resume"

// The canonical executor completes a prefix and then stops during a loop's
// delay. No workflow command is dispatched: the authored conditions are false.
// This exercises real worker ownership and persistence without requiring tmux
// or native process-group supervision on the test host.
func interruptedAPIDetachedResume(t *testing.T, root string) *pipeline.ExecutionState {
	t.Helper()
	workflow := &pipeline.Workflow{
		SchemaVersion: pipeline.SchemaVersion, Name: "http-detached-resume",
		Settings: pipeline.WorkflowSettings{OnError: pipeline.ErrorActionFail}, Steps: []pipeline.Step{
			{ID: "once", Loop: &pipeline.LoopConfig{Times: 1, Steps: []pipeline.Step{
				{ID: "once_body", When: "false", Command: "exit 91"},
			}}},
			{ID: "delay", DependsOn: []string{"once"}, Loop: &pipeline.LoopConfig{
				Items: `[0,1,2]`, Delay: pipeline.Duration{Duration: time.Second},
				Steps: []pipeline.Step{{ID: "tick", When: "false", Command: "exit 92"}},
			}},
			{ID: "finish", DependsOn: []string{"delay"}, Loop: &pipeline.LoopConfig{Times: 1, Steps: []pipeline.Step{
				{ID: "finish_body", When: "false", Command: "exit 93"},
			}}},
		},
	}
	cfg := pipeline.DefaultExecutorConfig("saved-resume-session")
	cfg.ProjectDir, cfg.RunID = root, apiDetachedResumeRunID
	cfg.GlobalTimeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	progress := make(chan pipeline.ProgressEvent, 32)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		for event := range progress {
			if event.Type == "loop_start" && event.StepID == "delay" {
				cancel()
			}
		}
	}()
	state, err := pipeline.RunControlledPipeline(ctx, workflow, map[string]interface{}{"saved": "keep"}, cfg, progress)
	close(progress)
	<-watchDone
	if !errors.Is(err, context.Canceled) || state == nil || state.Status != pipeline.StatusCancelled || state.Steps["once"].Status != pipeline.StatusCompleted {
		t.Fatalf("fixture did not persist a completed prefix before interruption: state=%+v error=%v", state, err)
	}
	prior, err := pipeline.LoadState(root, cfg.RunID)
	if err != nil || prior.Steps["once"].Status != pipeline.StatusCompleted || prior.Steps["finish"].Status == pipeline.StatusCompleted || len(prior.CommandExecutions) != 0 {
		t.Fatalf("interrupted checkpoint lost its prefix or dispatched a skipped command: state=%+v error=%v", prior, err)
	}
	registerAPIDetachedCleanup(t, root, cfg.RunID)
	return prior
}

func useAPIDetachedResumeWorker(t *testing.T) {
	t.Helper()
	previous := pipeline.BackgroundWorkerFlags
	pipeline.BackgroundWorkerFlags = func() ([]string, error) {
		return []string{"-test.run=^TestAPIDetachedPipelineProcess$", "--"}, nil
	}
	t.Cleanup(func() { pipeline.BackgroundWorkerFlags = previous })
}

func TestRESTBackgroundResumeSurvivesServerExit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	prior := interruptedAPIDetachedResume(t, root)
	id := launchAPIDetachedFixture(t, root, "resume")
	if id != prior.RunID {
		t.Fatalf("resume replaced its saved run ID: got %q want %q", id, prior.RunID)
	}
	state := awaitAPIDetachedState(t, root, id, pipeline.StatusCompleted)
	if !reflect.DeepEqual(state.Steps["once"], prior.Steps["once"]) || state.Steps["delay"].Status != pipeline.StatusCompleted || state.Steps["finish"].Status != pipeline.StatusCompleted {
		t.Fatalf("detached continuation repeated its prefix or lost downstream work: %+v", state.Steps)
	}
	if state.Session != prior.Session || state.Variables["saved"] != "keep" || len(state.CommandExecutions) != 0 {
		t.Fatalf("detached continuation changed saved inputs or ran an excluded command: %+v", state)
	}
	// A new server has no in-process registry entry for the resumed worker.
	srv := &Server{projectDir: root}
	rec := httptest.NewRecorder()
	srv.handleGetPipeline(rec, apiDetachedRequest(http.MethodGet, id))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"completed"`) {
		t.Fatalf("fresh server cannot inspect detached resume: %d %s", rec.Code, rec.Body)
	}
}

func TestRESTBackgroundResumeOwnsLifetimeAfterRequestCancellation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	prior := interruptedAPIDetachedResume(t, root)
	srv := NewHermeticServer("test")
	defer srv.Stop()
	srv.projectDir = root
	ctx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	path := "/api/v1/pipelines/" + prior.RunID + "/resume"
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"background":true,"variables":{},"mode":"force-iter","step_id":"delay","iteration":0,"max_resume_age":"1w","on_roster_change":"abort","max_selector_output_bytes_total":12345,"max_step_count_total":40,"max_materialized_step_nodes":50}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	var accepted struct {
		Success    bool   `json:"success"`
		RunID      string `json:"run_id"`
		Session    string `json:"session"`
		Status     string `json:"status"`
		Background bool   `json:"background"`
		Resumed    bool   `json:"resumed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil || rec.Code != http.StatusAccepted || !accepted.Success || !accepted.Background || !accepted.Resumed || accepted.RunID != prior.RunID || accepted.Session != prior.Session || accepted.Status != "pending" {
		t.Fatalf("detached startup did not acknowledge the original run: %d %s error=%v", rec.Code, rec.Body, err)
	}
	cancelRequest()
	awaitAPIDetachedState(t, root, prior.RunID, pipeline.StatusRunning)
	// Inspect the actual immutable worker request: the HTTP overrides must
	// reach child preparation, while omission of session retains its default.
	requests, err := filepath.Glob(filepath.Join(root, ".ntm", "pipelines", "background", "resume-*.json"))
	if err != nil || len(requests) != 1 {
		t.Fatalf("resume did not create one private attempt: %v %v", requests, err)
	}
	data, err := os.ReadFile(requests[0])
	if err != nil {
		t.Fatal(err)
	}
	var launch struct {
		Resume    bool                   `json:"resume"`
		Variables map[string]interface{} `json:"variables"`
		Config    struct {
			RunID         string                 `json:"run_id"`
			Session       string                 `json:"session"`
			ResumeOptions pipeline.ResumeOptions `json:"resume_options"`
		} `json:"config"`
	}
	if err := json.Unmarshal(data, &launch); err != nil || !launch.Resume || launch.Config.RunID != prior.RunID || launch.Config.Session != "" || len(launch.Variables) != 0 || launch.Config.ResumeOptions.MaxSelectorOutputBytesTotal != 12345 || launch.Config.ResumeOptions.MaxStepCountTotal != 40 || launch.Config.ResumeOptions.MaxMaterializedStepNodes != 50 {
		t.Fatalf("HTTP resume changed the detached worker inputs: %s error=%v", data, err)
	}
	opts := launch.Config.ResumeOptions
	if opts.Mode != pipeline.ResumeModeForceIter || opts.StepID != "delay" || opts.Iteration != 0 ||
		opts.MaxResumeAge != 7*24*time.Hour || opts.OnRosterChange != pipeline.ResumeRosterAbort ||
		!opts.KeepState || opts.Reset {
		t.Fatalf("detached resume discarded recovery controls or reset completed work: %+v", opts)
	}
	// Cancellation is addressed to the same run through a fresh server,
	// not to the already-ended request or a process-local registry handle.
	fresh := &Server{projectDir: root}
	cancelled := httptest.NewRecorder()
	fresh.handleCancelPipeline(cancelled, apiDetachedRequest(http.MethodPost, prior.RunID))
	if cancelled.Code != http.StatusAccepted || !strings.Contains(cancelled.Body.String(), "cancellation_requested") {
		t.Fatalf("fresh server could not cancel the resumed worker: %d %s", cancelled.Code, cancelled.Body)
	}
	final := awaitAPIDetachedState(t, root, prior.RunID, pipeline.StatusCancelled)
	if !reflect.DeepEqual(final.Steps["once"], prior.Steps["once"]) || final.Steps["finish"].Status == pipeline.StatusCompleted || len(final.CommandExecutions) != 0 {
		t.Fatalf("cancellation repeated the prefix or dispatched downstream work: %+v", final)
	}
}

func TestRESTBackgroundResumeResetReexecutesCompletedPrefix(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	prior := interruptedAPIDetachedResume(t, root)
	prefix := prior.Steps["once"]
	if prefix.StartedAt.IsZero() || prefix.FinishedAt.IsZero() {
		t.Fatalf("completed prefix has no execution timestamps: %+v", prefix)
	}
	frozen, err := os.ReadFile(prior.WorkflowFile)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewHermeticServer("test")
	defer srv.Stop()
	srv.projectDir = root
	req := httptest.NewRequest(http.MethodPost, "/api/v1/pipelines/"+prior.RunID+"/resume", strings.NewReader(`{"background":true,"reset":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("detached reset was not accepted: %d %s", rec.Code, rec.Body)
	}

	state := awaitAPIDetachedState(t, root, prior.RunID, pipeline.StatusCompleted)
	replayed := state.Steps["once"]
	// A new timestamp from the actual worker proves that reset reached the
	// engine and replayed the already-completed prefix, not just its envelope.
	if replayed.Status != pipeline.StatusCompleted || !replayed.StartedAt.After(prefix.FinishedAt) {
		t.Fatalf("detached reset retained completed work: before=%+v after=%+v", prefix, replayed)
	}
	if state.Steps["delay"].Status != pipeline.StatusCompleted || state.Steps["finish"].Status != pipeline.StatusCompleted {
		t.Fatalf("detached reset did not finish the replayed workflow: %+v", state.Steps)
	}
	if state.RunID != prior.RunID || state.Session != prior.Session || state.Variables["saved"] != "keep" || len(state.CommandExecutions) != 0 {
		t.Fatalf("detached reset lost saved inputs or ran an excluded command: %+v", state)
	}
	if after, err := os.ReadFile(prior.WorkflowFile); err != nil || !bytes.Equal(frozen, after) {
		t.Fatalf("detached reset changed the frozen workflow: %v", err)
	}
}

func TestRESTBackgroundResumeCompletedReplayAndRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, wantError      string
		wantPrefix, wantIterations string
		consumer                   bool
	}{
		{
			name: "reset", body: `{"background":true,"reset":true}`,
			wantPrefix: "once\nonce\n", wantIterations: "0\n1\n2\n0\n1\n2\n",
		},
		{
			name: "forced suffix", body: `{"background":true,"mode":"force-iter","step_id":"batch","iteration":1}`,
			wantPrefix: "once\n", wantIterations: "0\n1\n2\n1\n2\n",
		},
		{name: "default", body: `{"background":true}`, wantError: "already completed"},
		{name: "continue", body: `{"background":true,"mode":"continue"}`, wantError: "already completed"},
		{name: "restart failed", body: `{"background":true,"mode":"restart-failed"}`, wantError: "already completed"},
		{
			name: "consumed loop", body: `{"background":true,"mode":"force-iter","step_id":"batch","iteration":1}`,
			consumer: true, wantError: "downstream recovery evidence",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			workflow := &pipeline.Workflow{
				SchemaVersion: pipeline.SchemaVersion, Name: "completed-detached-replay",
				Settings: pipeline.WorkflowSettings{OnError: pipeline.ErrorActionFail},
				Steps: []pipeline.Step{
					{ID: "prefix", Command: "printf 'once\\n' >> prefix-effects"},
					{ID: "batch", DependsOn: []string{"prefix"}, Loop: &pipeline.LoopConfig{
						Items: "${vars.items}", Steps: []pipeline.Step{
							{ID: "work", Command: "printf '%s\\n' '${loop.index}' >> iteration-effects"},
						},
					}},
				},
			}
			if tc.consumer {
				workflow.Steps = append(workflow.Steps, pipeline.Step{
					ID: "consumer", DependsOn: []string{"batch"}, Command: "printf 'consumed\\n' >> consumer-effects",
				})
			}
			cfg := pipeline.DefaultExecutorConfig("detached-replay-session")
			cfg.ProjectDir = root
			cfg.DefaultTimeout, cfg.GlobalTimeout = 5*time.Second, 10*time.Second
			first, err := pipeline.RunControlledPipeline(context.Background(), workflow,
				map[string]interface{}{"items": []interface{}{"a", "b", "c"}}, cfg, nil)
			if err != nil || first == nil || first.Status != pipeline.StatusCompleted {
				t.Fatalf("initial native workflow did not complete: state=%+v error=%v", first, err)
			}
			registerAPIDetachedCleanup(t, root, first.RunID)
			prior, err := pipeline.LoadState(root, first.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if prior.LastCheckpointAt.IsZero() || prior.FinishedAt.IsZero() {
				t.Fatalf("completed fixture has no durable completion timestamps: %+v", prior)
			}
			for _, id := range []string{"prefix", "batch_iter0_work", "batch_iter1_work", "batch_iter2_work"} {
				receipt, ok := prior.CommandExecutions[id]
				if !ok || receipt.Status != "settled" || receipt.Result.Status != pipeline.StatusCompleted {
					t.Fatalf("fixture has no settled native command receipt for %s: %+v", id, receipt)
				}
			}
			assertEffects := func(prefix, iterations string) {
				t.Helper()
				for name, want := range map[string]string{"prefix-effects": prefix, "iteration-effects": iterations} {
					if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != want {
						t.Fatalf("%s = %q, want %q (read error: %v)", name, got, want, err)
					}
				}
				if tc.consumer {
					if got, err := os.ReadFile(filepath.Join(root, "consumer-effects")); err != nil || string(got) != "consumed\n" {
						t.Fatalf("consumer effects changed: %q (%v)", got, err)
					}
				}
			}
			assertEffects("once\n", "0\n1\n2\n")
			before := pipelineRecoveryHTTPJournal(t, root, prior.RunID)
			frozen, err := os.ReadFile(prior.WorkflowFile)
			if err != nil {
				t.Fatal(err)
			}
			srv := NewHermeticServer("completed-detached-replay")
			defer srv.Stop()
			srv.projectDir = root
			req := httptest.NewRequest(http.MethodPost, "/api/v1/pipelines/"+prior.RunID+"/resume", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			var response struct {
				pipeline.PipelineRunOutput
				Background bool `json:"background"`
				Resumed    bool `json:"resumed"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode detached resume response: %v; %d %s", err, rec.Code, rec.Body)
			}
			if tc.wantError != "" {
				if rec.Code != http.StatusBadRequest || response.Success || !strings.Contains(response.Error, tc.wantError) {
					t.Fatalf("unsafe completed resume was not refused: %d %s", rec.Code, rec.Body)
				}
			} else if rec.Code != http.StatusAccepted || !response.Success || !response.Background || !response.Resumed ||
				response.RunID != prior.RunID || response.Session != prior.Session || response.Status != "pending" {
				t.Fatalf("explicit completed replay was not accepted: %d %s", rec.Code, rec.Body)
			}

			// The saved checkpoint is already Completed when startup is
			// acknowledged. Wait for the worker to release its run fence before
			// reading the result, including refusal paths that must never write it.
			waitCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			var state *pipeline.ExecutionState
			for {
				control, err := pipeline.AcquireRunControl(waitCtx, root, prior.RunID)
				if err == nil {
					state, err = pipeline.LoadState(root, prior.RunID)
					control.Close()
					if err != nil {
						t.Fatal(err)
					}
					break
				}
				if !errors.Is(err, pipeline.ErrRunAlreadyOwned) {
					t.Fatalf("wait for completed replay ownership: %v", err)
				}
				select {
				case <-waitCtx.Done():
					t.Fatalf("completed replay did not release ownership: %v", waitCtx.Err())
				case <-tick.C:
				}
			}
			if after, err := os.ReadFile(prior.WorkflowFile); err != nil || !bytes.Equal(frozen, after) {
				t.Fatalf("completed replay changed the frozen workflow: %v", err)
			}
			if tc.wantError != "" {
				if !bytes.Equal(before, pipelineRecoveryHTTPJournal(t, root, prior.RunID)) {
					t.Fatal("refused completed replay rewrote its checkpoint")
				}
				assertEffects("once\n", "0\n1\n2\n")
				return
			}
			if state.Status != pipeline.StatusCompleted || state.RunID != prior.RunID || state.Session != prior.Session ||
				!state.LastCheckpointAt.After(prior.LastCheckpointAt) || !state.FinishedAt.After(prior.FinishedAt) {
				t.Fatalf("worker did not persist a new completed attempt: before=%+v after=%+v", prior, state)
			}
			if !state.Steps["batch_iter1_work"].StartedAt.After(prior.FinishedAt) ||
				!state.Steps["batch_iter2_work"].StartedAt.After(prior.FinishedAt) {
				t.Fatalf("worker retained the requested iteration suffix: %+v", state.Steps)
			}
			if tc.name == "reset" {
				if !state.Steps["prefix"].StartedAt.After(prior.FinishedAt) ||
					!state.Steps["batch_iter0_work"].StartedAt.After(prior.FinishedAt) {
					t.Fatalf("whole reset retained completed prefix work: %+v", state.Steps)
				}
			} else if !reflect.DeepEqual(state.Steps["prefix"], prior.Steps["prefix"]) ||
				!reflect.DeepEqual(state.Steps["batch_iter0_work"], prior.Steps["batch_iter0_work"]) {
				t.Fatal("forced iteration changed completed work before its selected suffix")
			}
			assertEffects(tc.wantPrefix, tc.wantIterations)
		})
	}
}

func TestRESTBackgroundResumeRejectsInvalidInputsBeforeLaunch(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"background":true,"variables":{"saved":"replace"}}`,
		`{"background":true,"session":"bad:session"}`,
		`{"background":true,"max_selector_output_bytes_total":-1}`,
		`{"background":true,"max_step_count_total":-1}`,
		`{"background":true,"max_materialized_step_nodes":-1}`,
		`{"background":true,"mode":"typo"}`,
		`{"background":true,"mode":"force-iter"}`,
		`{"background":true,"mode":"force-iter","step_id":"delay","iteration":-1}`,
		`{"background":true,"on_roster_change":"yes"}`,
		`{"background":true,"max_resume_age":"-1h"}`,
		`{"background":true,"max_resume_age":"106752d"}`,
		`{"background":true,"reset":true,"unknown_control":true}`,
		`{"background":true} {}`,
	} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			prior := interruptedAPIDetachedResume(t, root)
			before := pipelineRecoveryHTTPJournal(t, root, prior.RunID)
			srv := NewHermeticServer("test")
			defer srv.Stop()
			srv.projectDir = root
			req := httptest.NewRequest(http.MethodPost, "/api/v1/pipelines/"+prior.RunID+"/resume", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), ErrCodeBadRequest) {
				t.Fatalf("unsupported background request was accepted: %d %s", rec.Code, rec.Body)
			}
			if !bytes.Equal(before, pipelineRecoveryHTTPJournal(t, root, prior.RunID)) {
				t.Fatal("rejected request rewrote its checkpoint")
			}
			if _, err := os.Stat(filepath.Join(root, ".ntm", "pipelines", "background")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid inputs reached detached launch: %v", err)
			}
		})
	}
}

func TestRESTBackgroundResumeRefusesUnacceptedStartup(t *testing.T) {
	if !isIsolatedServeTestChild() {
		t.Parallel()
	}
	// Run the two process-mutating cases (BackgroundWorkerFlags and Chdir)
	// in isolated parallel subprocesses, while the three clean subtests
	// execute concurrently in-process.
	for _, failure := range []string{"launcher failure", "unconfigured project", "live owner", "cancelled request", "outside workflow"} {
		failure := failure
		t.Run(failure, func(t *testing.T) {
			if failure == "launcher failure" || failure == "unconfigured project" {
				if runIsolatedServeTest(t) {
					return
				}
			} else if !isIsolatedServeTestChild() {
				t.Parallel()
			}
			root := t.TempDir()
			prior := interruptedAPIDetachedResume(t, root)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wantStatus, wantCode := http.StatusBadRequest, ErrCodePipelineFailed
			var owner *pipeline.RunControl
			var err error
			switch failure {
			case "live owner":
				owner, err = pipeline.AcquireRunControl(context.Background(), root, prior.RunID)
				if err != nil {
					t.Fatal(err)
				}
				defer owner.Close()
				wantStatus, wantCode = http.StatusConflict, ErrCodePipelineRunning
			case "cancelled request":
				cancel()
				wantStatus, wantCode = http.StatusGatewayTimeout, ErrCodeTimeout
			case "launcher failure":
				useAPIDetachedResumeWorker(t)
				pipeline.BackgroundWorkerFlags = func() ([]string, error) { return nil, errors.New("worker configuration unavailable") }
			case "outside workflow":
				foreign := filepath.Join(t.TempDir(), "outside.yaml")
				if err := os.WriteFile(foreign, []byte("must not load this outside workflow"), 0600); err != nil {
					t.Fatal(err)
				}
				prior.WorkflowFile = foreign
				if err := pipeline.SaveState(root, prior); err != nil {
					t.Fatal(err)
				}
			}
			before := pipelineRecoveryHTTPJournal(t, root, prior.RunID)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/pipelines/"+prior.RunID+"/resume", strings.NewReader(`{"background":true}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			srv := NewHermeticServer("test")
			defer srv.Stop()
			srv.projectDir = root
			if failure == "unconfigured project" {
				t.Chdir(root)
				srv.projectDir = ""
				wantCode = ErrCodeInvalidWorkflow
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			if rec.Code != wantStatus || !strings.Contains(rec.Body.String(), wantCode) {
				t.Fatalf("unaccepted worker startup reported success or lost its cause: %d %s", rec.Code, rec.Body)
			}
			if !bytes.Equal(before, pipelineRecoveryHTTPJournal(t, root, prior.RunID)) || (owner != nil && owner.Context().Err() != nil) {
				t.Fatal("refused startup changed the checkpoint or cancelled its existing owner")
			}
			if failure == "outside workflow" && strings.Contains(rec.Body.String(), "must not load") {
				t.Fatal("out-of-project workflow was read before confinement")
			}
		})
	}
}

func TestRESTBackgroundResumeKeepsPermissionAndProjectScope(t *testing.T) {
	t.Parallel()
	srv, _ := setupTestServer(t)
	srv.auth = AuthConfig{Mode: AuthModeAPIKey, APIKey: "pipeline-recovery-test-key", Role: RoleViewer}
	projectA, projectB := srv.projectDir, t.TempDir()
	prior := interruptedAPIDetachedResume(t, projectA)
	other := interruptedAPIDetachedResume(t, projectB)
	path := "/api/v1/pipelines/" + prior.RunID + "/resume"
	const body = `{"background":true}`
	beforeA, beforeB := pipelineRecoveryHTTPJournal(t, projectA, prior.RunID), pipelineRecoveryHTTPJournal(t, projectB, other.RunID)
	rec, _ := pipelineRecoveryHTTPServe(t, srv, pipelineRecoveryHTTPRequest(http.MethodPost, path, body))
	if rec.Code != http.StatusForbidden || !bytes.Equal(beforeA, pipelineRecoveryHTTPJournal(t, projectA, prior.RunID)) {
		t.Fatalf("viewer launched or changed a pipeline: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(projectA, ".ntm", "pipelines", "background")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("permission refusal reached detached launch: %v", err)
	}
	srv.auth.Role = RoleAdmin
	owner, err := pipeline.AcquireRunControl(context.Background(), projectB, other.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	const key = "detached-resume-scope"
	rec, accepted := pipelineScopeHTTPSwitchDuringAdmission(t, srv, path, body, key, projectB)
	if rec.Code != http.StatusAccepted || !accepted.Success || accepted.RunID != prior.RunID {
		t.Fatalf("admitted resume followed the new project's owner: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Equal(beforeB, pipelineRecoveryHTTPJournal(t, projectB, other.RunID)) || owner.Context().Err() != nil {
		t.Fatal("project A's resume mutated or cancelled project B")
	}
	pipelineScopeHTTPPatchProject(t, srv, projectA)
	rec, replayed := pipelineScopeHTTPPost(t, srv, path, body, key)
	if rec.Code != http.StatusAccepted || !replayed.Success || rec.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("accepted resume lost its HTTP replay identity: %d %s", rec.Code, rec.Body)
	}
	requests, err := filepath.Glob(filepath.Join(projectA, ".ntm", "pipelines", "background", "resume-*.json"))
	if err != nil || len(requests) != 1 {
		t.Fatalf("HTTP replay launched another resume attempt: %v %v", requests, err)
	}
	final := awaitAPIDetachedState(t, projectA, prior.RunID, pipeline.StatusCompleted)
	if !reflect.DeepEqual(final.Steps["once"], prior.Steps["once"]) || final.Steps["finish"].Status != pipeline.StatusCompleted {
		t.Fatalf("project-scoped continuation lost its completed prefix or tail: %+v", final.Steps)
	}
}

func TestRESTPipelineInspectionDistinguishesSameSecondCompletions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	srv := NewHermeticServer("pipeline-completion-precision")
	defer srv.Stop()
	srv.projectDir = root
	started := time.Date(2026, time.November, 25, 12, 0, 0, 123456789, time.UTC)
	finished := started.Add(400 * time.Millisecond)
	state := &pipeline.ExecutionState{
		RunID: "same-second-replay", WorkflowID: "completion-precision", Session: "saved-session",
		Status: pipeline.StatusCompleted, StartedAt: started, FinishedAt: finished, UpdatedAt: finished,
		Steps: map[string]pipeline.StepResult{"work": {StepID: "work", Status: pipeline.StatusCompleted}},
	}
	previous := make(map[string]pipeline.PipelineSummary)
	for _, completion := range []time.Time{finished, finished.Add(time.Nanosecond)} {
		// These durable outcomes differ only in FinishedAt. Status, progress,
		// run identity and even duration_ms stay the same, as a fast replay can.
		state.FinishedAt = completion
		if err := pipeline.SaveState(root, state); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/api/v1/pipelines", "/api/v1/pipelines/" + state.RunID} {
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			var response struct {
				pipeline.PipelineSummary
				Success    bool                       `json:"success"`
				Pipelines  []pipeline.PipelineSummary `json:"pipelines"`
				DurationMs int64                      `json:"duration_ms"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusOK || !response.Success {
				t.Fatalf("inspect %s: %d %s (decode error: %v)", path, rec.Code, rec.Body, err)
			}
			summary := response.PipelineSummary
			if path == "/api/v1/pipelines" {
				if len(response.Pipelines) != 1 {
					t.Fatalf("list did not return the saved run: %+v", response.Pipelines)
				}
				summary = response.Pipelines[0]
			} else if response.DurationMs != 400 {
				t.Fatalf("same-millisecond completion changed duration_ms: %d", response.DurationMs)
			}
			if summary.RunID != state.RunID || summary.WorkflowID != state.WorkflowID || summary.Session != state.Session ||
				summary.Status != string(pipeline.StatusCompleted) || summary.Progress.Completed != 1 || summary.Progress.Total != 1 {
				t.Fatalf("inspection changed the saved run identity or progress: %+v", summary)
			}
			for _, stamp := range []struct {
				name, wire string
				want       time.Time
			}{
				{name: "started_at", wire: summary.StartedAt, want: started},
				{name: "finished_at", wire: summary.FinishedAt, want: completion},
			} {
				parsed, err := time.Parse(time.RFC3339Nano, stamp.wire)
				if err != nil || !parsed.Equal(stamp.want) {
					t.Fatalf("%s %s lost execution time precision: got %q, want %s (parse error: %v)", path, stamp.name, stamp.wire, stamp.want, err)
				}
			}
			if prior, ok := previous[path]; ok {
				if summary.FinishedAt == prior.FinishedAt {
					t.Fatalf("%s hid a new completion within the same second", path)
				}
				if summary.StartedAt != prior.StartedAt || !reflect.DeepEqual(summary.Progress, prior.Progress) {
					t.Fatalf("%s changed evidence unrelated to the completion time: before=%+v after=%+v", path, prior, summary)
				}
			}
			previous[path] = summary
		}
	}
}

func TestServerStopDrainsBackgroundPipelineObservers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	srv := New(Config{ProjectDir: root})
	srv.wsHub = NewWSHub()

	// Exercise the real shallow per-request execution views (pipelineExecutionServer
	// and jobExecutionServer) so view cloning cannot drop shutdown tracking.
	pipeView, err := srv.pipelineExecutionServer(context.Background())
	if err != nil {
		t.Fatalf("pipelineExecutionServer: %v", err)
	}
	jobView := srv.jobExecutionServer(CreateJobRequest{
		Type:                JobTypePipelineRun,
		executionProjectDir: root,
	})

	bgDir := filepath.Join(root, ".ntm", "pipelines", "background")
	if err := os.MkdirAll(bgDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", bgDir, err)
	}

	runID1 := pipeline.GenerateRunID()
	owner1, err := pipeline.AcquireRunControl(context.Background(), root, runID1)
	if err != nil {
		t.Fatalf("AcquireRunControl 1: %v", err)
	}
	defer owner1.Close()
	if err := os.WriteFile(filepath.Join(bgDir, runID1+".events"), nil, 0o600); err != nil {
		t.Fatalf("create events 1: %v", err)
	}

	runID2 := pipeline.GenerateRunID()
	owner2, err := pipeline.AcquireRunControl(context.Background(), root, runID2)
	if err != nil {
		t.Fatalf("AcquireRunControl 2: %v", err)
	}
	defer owner2.Close()
	if err := os.WriteFile(filepath.Join(bgDir, runID2+".events"), nil, 0o600); err != nil {
		t.Fatalf("create events 2: %v", err)
	}

	pipeView.startBackgroundPipelineObserver(root, runID1, "wf1", "sess1")
	jobView.startBackgroundPipelineObserver(root, runID2, "wf2", "sess2")
	// Give both observers a moment to open their .events FDs and enter the poll loop.
	time.Sleep(50 * time.Millisecond)

	// Race late observer starts against Stop() to prove no WaitGroup Add/Wait panic.
	var lateWG sync.WaitGroup
	lateWG.Add(1)
	go func() {
		defer lateWG.Done()
		for i := 0; i < 20; i++ {
			pipeView.startBackgroundPipelineObserver(root, runID1, "wf1", "sess1")
		}
	}()

	stopDone := make(chan struct{})
	go func() {
		srv.Stop()
		close(stopDone)
	}()

	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Stop() did not cancel and drain background pipeline observers from execution views")
	}
	lateWG.Wait()
	srv.bgObservers.wg.Wait()
}

func TestToJSONMapDoesNotMutateSharedInputUnderConcurrency(t *testing.T) {
	t.Parallel()
	type sharedPayload struct {
		Items []string            `json:"items"`
		Meta  map[string][]string `json:"meta"`
	}
	payload := &sharedPayload{
		Meta: map[string][]string{"k": nil},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				m, err := toJSONMap(payload)
				if err != nil {
					t.Errorf("toJSONMap failed: %v", err)
					return
				}
				if _, ok := m["items"].([]interface{}); !ok {
					t.Errorf("expected normalized empty items slice, got %T", m["items"])
					return
				}
			}
		}()
	}
	wg.Wait()
	if payload.Items != nil || payload.Meta["k"] != nil {
		t.Fatalf("toJSONMap mutated caller-owned payload: %+v", payload)
	}
}

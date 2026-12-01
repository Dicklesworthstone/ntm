package serve

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/pipeline"
)

// bgPipelineObserverGroup coordinates detached pipeline progress observers
// across Server and shallow per-request execution views (pipelineExecutionServer,
// jobExecutionServer) so Stop() atomically blocks late observer starts, cancels
// active observer contexts, and waits for all observers to exit without racing
// sync.WaitGroup.Add against Wait.
type bgPipelineObserverGroup struct {
	mu     sync.Mutex
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newBGPipelineObserverGroup() *bgPipelineObserverGroup {
	ctx, cancel := context.WithCancel(context.Background())
	return &bgPipelineObserverGroup{ctx: ctx, cancel: cancel}
}

func (g *bgPipelineObserverGroup) close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.closed = true
	cancel := g.cancel
	g.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (g *bgPipelineObserverGroup) shutdownAndWait() {
	if g == nil {
		return
	}
	g.close()
	g.wg.Wait()
}

func (g *bgPipelineObserverGroup) start(fn func(ctx context.Context)) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	taskCtx, cancelTask := context.WithCancel(g.ctx)
	g.wg.Add(1)
	g.mu.Unlock()

	go func() {
		defer g.wg.Done()
		defer cancelTask()
		fn(taskCtx)
	}()
	return true
}

// startBackgroundPipeline returns only after a separate worker has acquired
// run ownership and published pending state. No parent registry entry or
// Executor is created: either would shadow durable state after a server restart.
func (s *Server) startBackgroundPipeline(ctx context.Context, workflow *pipeline.Workflow, variables map[string]interface{}, config pipeline.ExecutorConfig) pipeline.PipelineRunOutput {
	output := pipeline.PipelineRunOutput{RunID: config.RunID, Session: config.Session}
	execution, err := pipeline.LaunchBackgroundPipeline(ctx, workflow, variables, config)
	if err != nil {
		output.RobotResponse = pipeline.NewErrorResponse(err, ErrCodePipelineFailed, "background pipeline was not accepted; inspect its worker log before retrying")
		return output
	}
	if execution == nil || execution.Error != "" {
		err := errors.New("background launcher returned no execution")
		if execution != nil {
			err = errors.New(execution.Error)
		}
		output.RobotResponse = pipeline.NewErrorResponse(err, ErrCodePipelineFailed, "inspect the worker startup result")
		return output
	}
	output.RobotResponse = pipeline.NewRobotResponse(true)
	output.RunID = execution.RunID
	output.WorkflowID = execution.WorkflowID
	output.Session = execution.Session
	output.Status = execution.Status
	output.Progress = execution.Progress

	// Progress observation is deliberately independent of the HTTP request,
	// but stops cleanly on server shutdown so Stop() never leaks observer
	// goroutines, tickers, or open .events file descriptors (canceling
	// observerCtx stops observation only, never the detached worker).
	s.startBackgroundPipelineObserver(config.ProjectDir, execution.RunID, execution.WorkflowID, execution.Session)
	return output
}

func (s *Server) startBackgroundPipelineObserver(projectDir, runID, workflowID, session string) {
	if s == nil || s.wsHub == nil {
		return
	}
	s.bgObservers.start(func(observerCtx context.Context) {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("background pipeline observer panicked", "run_id", runID, "panic", recovered)
			}
		}()
		err := pipeline.FollowBackgroundProgress(observerCtx, projectDir, runID, func(event pipeline.ProgressEvent) {
			s.publishPipelineProgress(runID, workflowID, session, event)
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("background pipeline event relay stopped", "run_id", runID, "error", err)
		}
	})
}

func (s *Server) publishPipelineProgress(runID, workflowID, session string, event pipeline.ProgressEvent) {
	eventType, ok := pipelineEventTypeFromProgressType(event.Type)
	if !ok {
		return
	}
	payload := map[string]interface{}{
		"run_id": runID, "workflow_id": workflowID, "session": session,
		"step_id": event.StepID, "message": event.Message, "progress": event.Progress,
		"timestamp": event.Timestamp.UTC().Format(time.RFC3339Nano),
	}
	if event.Type == "workflow_error" {
		payload["success"] = false
	}
	if event.Type == "workflow_complete" {
		payload["success"] = true
	}
	s.publishPipelineEvent(session, eventType, payload)
}

// consumePipelineProgress joins the consumer before the executor's run lock is
// released. Foreground, resumed and detached events use the same wire mapping.
func (s *Server) consumePipelineProgress(runID, workflowID, session string) (chan<- pipeline.ProgressEvent, func()) {
	progress := make(chan pipeline.ProgressEvent, 256)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("pipeline event consumer panicked", "run_id", runID, "panic", recovered)
			}
		}()
		for event := range progress {
			s.publishPipelineProgress(runID, workflowID, session, event)
		}
	}()
	var once sync.Once
	return progress, func() { once.Do(func() { close(progress) }); <-done }
}

func (s *Server) projectPipelineSnapshots() ([]*pipeline.PipelineExecution, []string, error) {
	return pipeline.ListPipelineSnapshots(s.pipelineProjectDir())
}

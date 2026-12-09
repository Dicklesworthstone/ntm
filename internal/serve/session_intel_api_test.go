package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/hooks"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

func TestSessionIntelOpenAPISchemaContracts(t *testing.T) {
	t.Parallel()
	spec, err := GenerateOpenAPISpecFromRouter("1.39.0-wave14", "http://127.0.0.1:7337")
	if err != nil {
		t.Fatalf("GenerateOpenAPISpecFromRouter: %v", err)
	}

	checks := []struct {
		method  string
		path    string
		wantRef string
		wantReq string
	}{
		{http.MethodPost, "/api/v1/sessions/{id}/adopt", "#/components/schemas/SessionAdoptEnvelopeResponse", "#/components/schemas/SessionAdoptRequest"},
		{http.MethodGet, "/api/v1/sessions/{id}/context", "#/components/schemas/SessionContextEnvelopeResponse", ""},
		{http.MethodGet, "/api/v1/sessions/{id}/diff", "#/components/schemas/SessionDiffEnvelopeResponse", ""},
		{http.MethodGet, "/api/v1/sessions/{id}/files", "#/components/schemas/SessionFilesEnvelopeResponse", ""},
		{http.MethodGet, "/api/v1/personas", "#/components/schemas/PersonasEnvelopeResponse", ""},
		{http.MethodGet, "/api/v1/recipes", "#/components/schemas/RecipesEnvelopeResponse", ""},
		{http.MethodGet, "/api/v1/hooks", "#/components/schemas/HooksEnvelopeResponse", ""},
		{http.MethodPost, "/api/v1/hooks/run", "#/components/schemas/HooksEnvelopeResponse", "#/components/schemas/HooksRunRequest"},
		{http.MethodPost, "/api/v1/redact/preview", "#/components/schemas/RedactPreviewEnvelopeResponse", "#/components/schemas/RedactPreviewRequest"},
	}

	for _, tc := range checks {
		item, ok := spec.Paths[tc.path]
		if !ok {
			t.Fatalf("OpenAPI spec missing path %s", tc.path)
		}
		var op *Operation
		switch tc.method {
		case http.MethodGet:
			op = item.Get
		case http.MethodPost:
			op = item.Post
		}
		if op == nil {
			t.Fatalf("OpenAPI spec missing %s operation on %s", tc.method, tc.path)
		}
		resp200, ok := op.Responses["200"]
		if !ok {
			t.Fatalf("%s %s missing 200 response", tc.method, tc.path)
		}
		gotRef := resp200.Content["application/json"].Schema.Ref
		if strings.Compare(gotRef, tc.wantRef) != 0 {
			t.Fatalf("%s %s 200 schema ref = %q, want %q", tc.method, tc.path, gotRef, tc.wantRef)
		}
		if strings.Compare(tc.wantReq, "") != 0 {
			if op.RequestBody == nil {
				t.Fatalf("%s %s missing requestBody", tc.method, tc.path)
			}
			gotReq := op.RequestBody.Content["application/json"].Schema.Ref
			if strings.Compare(gotReq, tc.wantReq) != 0 {
				t.Fatalf("%s %s requestBody schema ref = %q, want %q", tc.method, tc.path, gotReq, tc.wantReq)
			}
		}
	}
}

func TestSessionIntelRESTEndpointsEndToEnd(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	gitInit := exec.Command("git", "init", repoDir)
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, string(out))
	}
	gitCfg := exec.Command("git", "-C", repoDir, "config", "core.hooksPath", ".git/hooks")
	if out, err := gitCfg.CombinedOutput(); err != nil {
		t.Fatalf("git config core.hooksPath: %v (%s)", err, string(out))
	}

	hookMgr, err := hooks.NewManager(repoDir)
	if err != nil {
		t.Fatalf("hooks.NewManager: %v", err)
	}
	if err := hookMgr.Install(hooks.HookPreCommit, true); err != nil {
		t.Fatalf("Install(pre-commit): %v", err)
	}

	if err := os.MkdirAll(filepath.Join(repoDir, ".ntm"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.ntm): %v", err)
	}
	personasToml := `
[[personas]]
name = "wave14-rest-grok"
agent_type = "xai-grok-build"
description = "Grok Build REST persona"
tags = ["wave14-rest"]
`
	if err := os.WriteFile(filepath.Join(repoDir, ".ntm", "personas.toml"), []byte(personasToml), 0o644); err != nil {
		t.Fatalf("WriteFile(personas.toml): %v", err)
	}

	srv := NewHermeticServer("1.39.0-wave14")
	t.Cleanup(func() { srv.Stop() })
	router := srv.Router()

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if strings.Compare(body, "") != 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	statusOf := func(rec *httptest.ResponseRecorder) int {
		return rec.Result().StatusCode
	}

	// 1. POST /api/v1/redact/preview: redacts secret without leaking synthetic credential; rejects empty body.
	syntheticCred := "sk" + "-live-" + strings.Repeat("c3", 16)
	redactRec := doReq(http.MethodPost, "/api/v1/redact/preview", `{"text":"Authorization: Bearer `+syntheticCred+`"}`)
	if statusOf(redactRec) != http.StatusOK {
		t.Fatalf("POST /api/v1/redact/preview status = %d, body = %s", statusOf(redactRec), redactRec.Body.String())
	}
	if strings.Contains(redactRec.Body.String(), syntheticCred) {
		t.Fatalf("redact preview leaked synthetic credential: %s", redactRec.Body.String())
	}
	var redactResp RedactPreviewEnvelopeResponse
	if err := json.Unmarshal(redactRec.Body.Bytes(), &redactResp); err != nil {
		t.Fatalf("decode redact response: %v", err)
	}
	if !redactResp.Success || redactResp.FindingCount == 0 || len(redactResp.Findings) == 0 {
		t.Fatalf("expected >=1 redact finding, got %+v", redactResp)
	}
	if emptyRedact := doReq(http.MethodPost, "/api/v1/redact/preview", `{}`); statusOf(emptyRedact) != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty redact preview body, got %d", statusOf(emptyRedact))
	}

	// 2. GET /api/v1/personas & GET /api/v1/recipes
	personasRec := doReq(http.MethodGet, "/api/v1/personas?project_dir="+repoDir+"&agent=grok&tag=wave14-rest", "")
	if statusOf(personasRec) != http.StatusOK {
		t.Fatalf("GET /api/v1/personas status = %d, body = %s", statusOf(personasRec), personasRec.Body.String())
	}
	var personasResp PersonasEnvelopeResponse
	if err := json.Unmarshal(personasRec.Body.Bytes(), &personasResp); err != nil {
		t.Fatalf("decode personas response: %v", err)
	}
	if !personasResp.Success || personasResp.Count != 1 || strings.Compare(personasResp.Personas[0].Name, "wave14-rest-grok") != 0 {
		t.Fatalf("unexpected personas response: %+v", personasResp)
	}

	recipesRec := doReq(http.MethodGet, "/api/v1/recipes", "")
	if statusOf(recipesRec) != http.StatusOK {
		t.Fatalf("GET /api/v1/recipes status = %d, body = %s", statusOf(recipesRec), recipesRec.Body.String())
	}
	var recipesResp RecipesEnvelopeResponse
	if err := json.Unmarshal(recipesRec.Body.Bytes(), &recipesResp); err != nil {
		t.Fatalf("decode recipes response: %v", err)
	}
	if !recipesResp.Success || recipesResp.Recipes == nil {
		t.Fatalf("unexpected recipes response: %+v", recipesResp)
	}

	// 3. GET /api/v1/hooks & POST /api/v1/hooks/run
	hooksStatusRec := doReq(http.MethodGet, "/api/v1/hooks?project_dir="+repoDir, "")
	if statusOf(hooksStatusRec) != http.StatusOK {
		t.Fatalf("GET /api/v1/hooks status = %d, body = %s", statusOf(hooksStatusRec), hooksStatusRec.Body.String())
	}
	var hooksStatusResp HooksEnvelopeResponse
	if err := json.Unmarshal(hooksStatusRec.Body.Bytes(), &hooksStatusResp); err != nil {
		t.Fatalf("decode hooks status response: %v", err)
	}
	if !hooksStatusResp.Success || hooksStatusResp.InstalledCount == nil || *hooksStatusResp.InstalledCount != 1 || len(hooksStatusResp.Hooks) != 5 {
		t.Fatalf("unexpected hooks status response: %+v", hooksStatusResp)
	}

	hooksRunRec := doReq(http.MethodPost, "/api/v1/hooks/run", `{"hook_type":"post-commit","project_dir":"`+repoDir+`"}`)
	if statusOf(hooksRunRec) != http.StatusOK {
		t.Fatalf("POST /api/v1/hooks/run status = %d, body = %s", statusOf(hooksRunRec), hooksRunRec.Body.String())
	}
	var hooksRunResp HooksEnvelopeResponse
	if err := json.Unmarshal(hooksRunRec.Body.Bytes(), &hooksRunResp); err != nil {
		t.Fatalf("decode hooks run response: %v", err)
	}
	if hooksRunResp.Passed == nil || !*hooksRunResp.Passed {
		t.Fatalf("expected post-commit hook check to pass, got %+v", hooksRunResp)
	}

	badHookRec := doReq(http.MethodPost, "/api/v1/hooks/run", `{"hook_type":"bogus-hook","project_dir":"`+repoDir+`"}`)
	if statusOf(badHookRec) != http.StatusBadRequest {
		t.Fatalf("expected 400 for bogus hook_type, got %d (%s)", statusOf(badHookRec), badHookRec.Body.String())
	}

	// 4. Session files, context, diff, and adopt validation
	filesRec := doReq(http.MethodGet, "/api/v1/sessions/demo_wave14/files?window=15m&limit=25", "")
	if statusOf(filesRec) != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions/demo_wave14/files status = %d, body = %s", statusOf(filesRec), filesRec.Body.String())
	}
	var filesResp SessionFilesEnvelopeResponse
	if err := json.Unmarshal(filesRec.Body.Bytes(), &filesResp); err != nil {
		t.Fatalf("decode files response: %v", err)
	}
	if !filesResp.Success || filesResp.Changes == nil || !strings.EqualFold(filesResp.TimeWindow, "15m") {
		t.Fatalf("unexpected files response: %+v", filesResp)
	}
	if badWin := doReq(http.MethodGet, "/api/v1/sessions/demo_wave14/files?window=invalid_win", ""); statusOf(badWin) != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid files window, got %d", statusOf(badWin))
	}

	if ctxRec := doReq(http.MethodGet, "/api/v1/sessions/nonexistent_wave14_999/context", ""); statusOf(ctxRec) != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent session context, got %d (%s)", statusOf(ctxRec), ctxRec.Body.String())
	}
	if badLines := doReq(http.MethodGet, "/api/v1/sessions/demo_wave14/context?lines=0", ""); statusOf(badLines) != http.StatusBadRequest {
		t.Fatalf("expected 400 for lines=0, got %d", statusOf(badLines))
	}

	if diffRec := doReq(http.MethodGet, "/api/v1/sessions/nonexistent_wave14_999/diff", ""); statusOf(diffRec) != http.StatusNotFound {
		t.Fatalf("expected 404 for nonexistent session diff, got %d (%s)", statusOf(diffRec), diffRec.Body.String())
	}
	if badSince := doReq(http.MethodGet, "/api/v1/sessions/demo_wave14/diff?since=not_a_duration", ""); statusOf(badSince) != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid diff since, got %d", statusOf(badSince))
	}

	if emptyAdopt := doReq(http.MethodPost, "/api/v1/sessions/demo_wave14/adopt", `{}`); statusOf(emptyAdopt) != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty adopt body, got %d", statusOf(emptyAdopt))
	}
}

// sessionDiffTestRepo returns a new git repository whose one committed file,
// changedFile, has since been modified in the working tree.
func sessionDiffTestRepo(t *testing.T, changedFile string) string {
	t.Helper()
	return sessionDiffTestRepoAt(t, t.TempDir(), changedFile)
}

// sessionDiffTestRepoAt makes dir (created if missing) such a repository.
func sessionDiffTestRepoAt(t *testing.T, dir, changedFile string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create repository directory: %v", err)
	}
	git := func(args ...string) {
		t.Helper()
		base := []string{"-C", dir, "-c", "user.name=ntm-test", "-c", "user.email=ntm-test@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}
		if out, err := exec.Command("git", append(base, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v (%s)", strings.Join(args, " "), err, out)
		}
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, changedFile), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", changedFile, err)
		}
	}
	git("init", "-q")
	write("base\n")
	git("add", changedFile)
	git("commit", "-q", "--no-verify", "-m", "base")
	write("changed\n")
	return dir
}

// sessionDiffTestSession starts a real tmux session (on the package's
// isolated socket, see TestMain) with one pane working in each of dirs.
func sessionDiffTestSession(t *testing.T, dirs ...string) string {
	t.Helper()
	testutil.RequireTmuxThrottled(t)
	session := fmt.Sprintf("ntm-serve-diff-%d", time.Now().UnixNano())
	if err := tmux.CreateSession(session, dirs[0]); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	t.Cleanup(func() { _ = tmux.DefaultClient.KillSession(session) })
	panes, err := tmux.GetPanes(session)
	if err != nil || len(panes) != 1 {
		t.Fatalf("first pane of %s: %v, %v", session, panes, err)
	}
	paneDirs := map[string]string{panes[0].ID: dirs[0]}
	for _, dir := range dirs[1:] {
		paneID, err := tmux.SplitWindow(session, dir)
		if err != nil {
			t.Fatalf("split tmux window into %s: %v", dir, err)
		}
		paneDirs[strings.TrimSpace(paneID)] = dir
	}
	// tmux reads a pane's directory from its foreground process, and while a
	// login shell runs its startup files that process can exit under the
	// lookup, which reads as an empty path. Each pane runs one long-lived
	// process in its directory instead, and the request waits until every
	// pane reports a directory.
	for paneID, dir := range paneDirs {
		if _, err := tmux.DefaultClient.RunContext(t.Context(), "respawn-pane", "-k", "-t", paneID, "-c", dir, "/bin/sleep", "3600"); err != nil {
			t.Fatalf("run a process in pane %s: %v", paneID, err)
		}
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := tmux.DefaultClient.RunContext(t.Context(), "list-panes", "-s", "-t", tmux.TargetSession(session), "-F", "#{pane_current_path}")
		paths := strings.Split(strings.TrimSpace(out), "\n")
		if err == nil && len(paths) == len(dirs) && !slices.Contains(paths, "") {
			return session
		}
		if time.Now().After(deadline) {
			t.Fatalf("panes of %s never reported their directories: %q, %v", session, out, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sessionDiffTestGet serves GET /api/v1/sessions/{session}/diff through the
// router of a server whose project is serverProject. Its ntm configuration
// records no session projects (projects_base is a new empty directory).
func sessionDiffTestGet(t *testing.T, serverProject, session string) *httptest.ResponseRecorder {
	t.Helper()
	return sessionDiffTestGetWithProjectsBase(t, serverProject, t.TempDir(), session)
}

// sessionDiffTestGetWithProjectsBase is sessionDiffTestGet for a server whose
// ntm configuration sets projects_base to projectsBase, so a session's
// configured project is projectsBase/<session>.
func sessionDiffTestGetWithProjectsBase(t *testing.T, serverProject, projectsBase, session string) *httptest.ResponseRecorder {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf("projects_base = %q\n", projectsBase)), 0o600); err != nil {
		t.Fatalf("write ntm configuration: %v", err)
	}
	srv := New(Config{Port: 0, Version: "test-session-diff", EventBus: events.NewEventBus(16), ProjectDir: serverProject})
	t.Cleanup(srv.Stop)
	srv.mainConfigPath = configPath
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+session+"/diff", nil))
	return rec
}

// sessionDiffTestBudget sets the project-resolution budget for one test. A
// test that calls it must not be parallel: the budget is package state.
// bd-rr3a5: with the 5s production budget a loaded host turned the
// project-refusal test into a 504; a generous budget keeps these tests about
// the outcome, not about host load.
func sessionDiffTestBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	previous := sessionProjectResolveTimeout
	sessionProjectResolveTimeout = budget
	t.Cleanup(func() { sessionProjectResolveTimeout = previous })
	// The configured project comes from the configuration file alone.
	t.Setenv("NTM_PROJECTS_BASE", "")
}

// sessionDiffTestError decodes an error response.
func sessionDiffTestError(t *testing.T, rec *httptest.ResponseRecorder) APIError {
	t.Helper()
	var resp APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode diff error response: %v (%s)", err, rec.Body.String())
	}
	return resp
}

// bd-7in20: the diff endpoint reports the git state of the session's own
// project, not that of the project the server was started in.
func TestSessionDiffAPIReportsTheSessionsProjectNotTheServers(t *testing.T) {
	sessionDiffTestBudget(t, 10*time.Minute)
	serverRepo := sessionDiffTestRepo(t, "server-repo-change.txt")
	sessionRepo := sessionDiffTestRepo(t, "session-repo-change.txt")
	session := sessionDiffTestSession(t, sessionRepo)

	rec := sessionDiffTestGet(t, serverRepo, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET diff status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp SessionDiffEnvelopeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode diff response: %v (%s)", err, rec.Body.String())
	}
	if !resp.Success || resp.Session != session {
		t.Fatalf("unexpected diff envelope: %s", rec.Body.String())
	}
	if !slices.Contains(resp.Files.Modified, "session-repo-change.txt") {
		t.Fatalf("diff omitted the session repository's modified file; modified = %q", resp.Files.Modified)
	}
	if slices.Contains(resp.Files.Modified, "server-repo-change.txt") {
		t.Fatalf("diff reported the server repository's modified file as the session's; modified = %q", resp.Files.Modified)
	}

	// A missing session is still SESSION_NOT_FOUND, not a project error.
	missing := sessionDiffTestGet(t, serverRepo, session+"-absent")
	var missingResp APIError
	if err := json.Unmarshal(missing.Body.Bytes(), &missingResp); err != nil {
		t.Fatalf("decode missing-session response: %v (%s)", err, missing.Body.String())
	}
	if missing.Code != http.StatusNotFound || missingResp.ErrorCode != robot.ErrCodeSessionNotFound {
		t.Fatalf("missing session: status %d code %q, want 404 %s (%s)", missing.Code, missingResp.ErrorCode, robot.ErrCodeSessionNotFound, missing.Body.String())
	}
}

// bd-7in20: a session whose panes work in two repositories has no single
// project to diff; the endpoint refuses rather than diffing the server's.
// A recorded project does not override the live panes' disagreement.
func TestSessionDiffAPIRefusesASessionWithoutOneProject(t *testing.T) {
	sessionDiffTestBudget(t, 10*time.Minute)
	serverRepo := sessionDiffTestRepo(t, "server-repo-change.txt")
	firstRepo := sessionDiffTestRepo(t, "first-repo-change.txt")
	secondRepo := sessionDiffTestRepo(t, "second-repo-change.txt")
	session := sessionDiffTestSession(t, firstRepo, secondRepo)
	projectsBase := t.TempDir()
	sessionDiffTestRepoAt(t, filepath.Join(projectsBase, session), "recorded-repo-change.txt")

	rec := sessionDiffTestGetWithProjectsBase(t, serverRepo, projectsBase, session)
	resp := sessionDiffTestError(t, rec)
	if rec.Code != http.StatusConflict || resp.ErrorCode != ErrCodeConflict {
		t.Fatalf("GET diff status %d code %q, want 409 %s (%s)", rec.Code, resp.ErrorCode, ErrCodeConflict, rec.Body.String())
	}
	if !strings.Contains(resp.Error, "cannot determine the project of session") || !strings.Contains(resp.Error, "multiple project roots") {
		t.Fatalf("error does not name the undetermined project: %q", resp.Error)
	}
	if !strings.Contains(resp.Hint, "same repository") {
		t.Fatalf("refusal hint = %q, want the one-repository requirement", resp.Hint)
	}
	for _, other := range []string{"server-repo-change.txt", "recorded-repo-change.txt"} {
		if strings.Contains(rec.Body.String(), other) {
			t.Fatalf("refusal still reported another repository's changes (%s): %s", other, rec.Body.String())
		}
	}
}

// sessionDiffTestKillPanes leaves every pane of session dead but retained
// (remain-on-exit), as when each agent's process has exited.
func sessionDiffTestKillPanes(t *testing.T, session string) {
	t.Helper()
	ctx := t.Context()
	if _, err := tmux.DefaultClient.RunContext(ctx, "set-option", "-w", "-t", tmux.SessionOptionTarget(session), "remain-on-exit", "on"); err != nil {
		t.Fatalf("keep exited panes: %v", err)
	}
	panes, err := tmux.GetPanesContext(ctx, session)
	if err != nil {
		t.Fatalf("list panes: %v", err)
	}
	for _, pane := range panes {
		if _, err := tmux.DefaultClient.RunContext(ctx, "respawn-pane", "-k", "-t", pane.ID, "/usr/bin/true"); err != nil {
			t.Fatalf("end the process of pane %s: %v", pane.ID, err)
		}
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := tmux.DefaultClient.RunContext(ctx, "list-panes", "-s", "-t", tmux.TargetSession(session), "-F", "#{pane_dead}")
		if err == nil && strings.Trim(strings.ReplaceAll(out, "\n", ""), "1") == "" && out != "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("panes of %s never all died: %q, %v", session, out, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// bd-rr3a5 / S1-F1: when every pane of a session is dead, nothing live names
// its project, and the endpoint answered 409 while the CLI's --robot-diff
// diffed the project NTM recorded for the session. Both now share one
// resolver: the recorded project is diffed, and only a session with no
// recorded project is refused, with the dead-pane reason.
func TestSessionDiffAPIUsesTheRecordedProjectWhenEveryPaneIsDead(t *testing.T) {
	sessionDiffTestBudget(t, 10*time.Minute)
	serverRepo := sessionDiffTestRepo(t, "server-repo-change.txt")
	paneRepo := sessionDiffTestRepo(t, "pane-repo-change.txt")
	session := sessionDiffTestSession(t, paneRepo, paneRepo)
	sessionDiffTestKillPanes(t, session)

	t.Run("a recorded project is diffed", func(t *testing.T) {
		projectsBase := t.TempDir()
		sessionDiffTestRepoAt(t, filepath.Join(projectsBase, session), "recorded-repo-change.txt")
		rec := sessionDiffTestGetWithProjectsBase(t, serverRepo, projectsBase, session)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET diff of an all-dead session with a recorded project: status %d, body %s", rec.Code, rec.Body.String())
		}
		var resp SessionDiffEnvelopeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode diff response: %v (%s)", err, rec.Body.String())
		}
		if !resp.Success || resp.Session != session || !slices.Contains(resp.Files.Modified, "recorded-repo-change.txt") {
			t.Fatalf("diff did not report the recorded project's change; modified = %q (%s)", resp.Files.Modified, rec.Body.String())
		}
		for _, other := range []string{"server-repo-change.txt", "pane-repo-change.txt"} {
			if slices.Contains(resp.Files.Modified, other) {
				t.Fatalf("diff reported another repository's change %s; modified = %q", other, resp.Files.Modified)
			}
		}
	})

	t.Run("no recorded project is refused with the reason", func(t *testing.T) {
		rec := sessionDiffTestGet(t, serverRepo, session)
		resp := sessionDiffTestError(t, rec)
		if rec.Code != http.StatusConflict || resp.ErrorCode != ErrCodeConflict {
			t.Fatalf("GET diff status %d code %q, want 409 %s (%s)", rec.Code, resp.ErrorCode, ErrCodeConflict, rec.Body.String())
		}
		if !strings.Contains(resp.Error, "all 2 panes are dead") || strings.Contains(resp.Error, "multiple project roots") {
			t.Fatalf("refusal of an all-dead session = %q, want the dead-pane reason", resp.Error)
		}
		if !strings.Contains(resp.Hint, "dead") {
			t.Fatalf("refusal hint = %q, want the dead-pane advice", resp.Hint)
		}
	})
}

// S1-F1: every failure to resolve the session's project was a 409 "panes
// must work in the same repository", including the session or a pane ending
// mid-lookup and tmux failing. Each failure now has its own status. A pane
// that ended used to read as an empty directory (display-message answers a
// missing pane with an empty line), so it is now looked up with list-panes,
// which fails for it. tmux is a passthrough to the package's isolated server;
// a hook runs just before the first pane-directory lookup.
func TestSessionDiffAPIStatusWhenProjectResolutionFails(t *testing.T) {
	for _, tc := range []struct {
		name       string
		panes      int    // panes in the session's project; 1 when 0
		hook       string // /bin/sh; $REAL_TMUX is the real binary, $SESSION the session
		budget     time.Duration
		wantStatus int
		wantCode   string
		wantKind   tmux.CommandErrorKind // details.tmux_error, for a 500
	}{
		{name: "the session ended", hook: `"$REAL_TMUX" kill-session -t "=$SESSION"`,
			wantStatus: http.StatusNotFound, wantCode: robot.ErrCodeSessionNotFound},
		// The resolver asks the panes in list-panes order; the first one is
		// gone when it is asked, while the session lives on.
		{name: "a pane ended", panes: 2,
			hook:       `"$REAL_TMUX" kill-pane -t "$("$REAL_TMUX" list-panes -s -t "=$SESSION" -F '#{pane_id}' | head -n 1)"`,
			wantStatus: http.StatusNotFound, wantCode: robot.ErrCodeSessionNotFound},
		{name: "tmux failed", hook: `echo 'tmux failed by test' >&2; exit 1`,
			wantStatus: http.StatusInternalServerError, wantCode: ErrCodeInternalError, wantKind: tmux.CommandErrorCommandFailed},
		{name: "the budget ran out", budget: time.Nanosecond,
			wantStatus: http.StatusGatewayTimeout, wantCode: ErrCodeTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := tc.budget
			if budget == 0 {
				budget = 10 * time.Minute
			}
			sessionDiffTestBudget(t, budget)
			serverRepo := sessionDiffTestRepo(t, "server-repo-change.txt")
			paneRepo := sessionDiffTestRepo(t, "pane-repo-change.txt")
			paneDirs := []string{paneRepo}
			for len(paneDirs) < tc.panes {
				paneDirs = append(paneDirs, paneRepo)
			}
			session := sessionDiffTestSession(t, paneDirs...)

			realTmux := tmux.BinaryPath()
			trigger, hook := "", ""
			if tc.hook != "" {
				trigger = "pane_current_path"
				hook = fmt.Sprintf("REAL_TMUX=%s\nSESSION=%s\n%s\n", tmux.ShellQuote(realTmux), tmux.ShellQuote(session), tc.hook)
			}
			race := testutil.NewTmuxRace(t, t.TempDir(), realTmux, trigger, 1, hook)
			t.Setenv("NTM_TMUX_BINARY", race.Binary)

			rec := sessionDiffTestGet(t, serverRepo, session)
			resp := sessionDiffTestError(t, rec)
			if rec.Code != tc.wantStatus || resp.ErrorCode != tc.wantCode {
				t.Fatalf("GET diff status %d code %q, want %d %s (%s)\ntmux calls:\n%s", rec.Code, resp.ErrorCode, tc.wantStatus, tc.wantCode, rec.Body.String(), race.CallLog(t))
			}
			if tc.panes > 1 {
				if exists, err := tmux.SessionExistsContext(t.Context(), session); err != nil || !exists {
					t.Fatalf("the session itself ended (exists %v, %v); the case is one pane ending", exists, err)
				}
			}
			if tc.hook != "" {
				// The failure is the hooked lookup's: the hook ran (a failing
				// hook leaves only its log) before a pane-directory lookup.
				ran, hookLog := race.HookRan()
				if !strings.Contains(race.CallLog(t), "pane_current_path") || (!ran && !strings.Contains(hookLog, "tmux failed by test")) {
					t.Fatalf("the hook did not run before a pane-directory lookup (ran %v, hook log %q):\n%s", ran, hookLog, race.CallLog(t))
				}
			}
			if tc.wantKind != "" {
				if kind, _ := resp.Details["tmux_error"].(string); kind != string(tc.wantKind) {
					t.Fatalf("details.tmux_error = %q, want %q (%s)", kind, tc.wantKind, rec.Body.String())
				}
			}
			if strings.Contains(resp.Error, "same repository") || strings.Contains(resp.Hint, "same repository") {
				t.Fatalf("a %s failure was reported as a project disagreement: %s", tc.name, rec.Body.String())
			}
		})
	}
}

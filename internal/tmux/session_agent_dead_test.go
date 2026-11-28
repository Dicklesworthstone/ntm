package tmux

import (
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/process"
)

// A shell whose foreground is the pane's process-group leader but which is
// running the real agent as a child (a non-exec'ing wrapper script, a `a && b`
// command list) is alive. An interactive shell needs a foreground job, not
// merely a live background child, to remain an agent input target.
func TestAgentCLIDeadLooksUnderWrapperShells(t *testing.T) {
	// A command list keeps the shell as sleep's parent; bash and zsh exec a
	// lone -c command in place.
	wrapper := exec.Command("sh", "-c", "sleep 30; :")
	process.DetachControllingTerminal(wrapper)
	if err := wrapper.Start(); err != nil {
		t.Fatalf("start wrapper: %v", err)
	}
	t.Cleanup(func() { _ = wrapper.Process.Kill(); _, _ = wrapper.Process.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for !shellHasLiveDescendant(wrapper.Process.Pid, 4, 0) {
		if time.Now().After(deadline) {
			t.Fatalf("shellHasLiveDescendant(%d) stayed false; sleep child never observed", wrapper.Process.Pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	live := Pane{ID: "%1", Type: AgentClaude, Command: "sh", PID: wrapper.Process.Pid}
	if live.AgentCLIDead() {
		t.Fatalf("AgentCLIDead() = true for a wrapper shell with a live child")
	}

	// A shell executing a -c command (like the wrapper above, or a script path)
	// is running something even while it waits on stdin: not dead.
	waiting := Pane{ID: "%w", Type: AgentClaude, Command: "sh", PID: wrapper.Process.Pid}
	if waiting.AgentCLIDead() {
		t.Fatalf("AgentCLIDead() = true for a shell started with -c")
	}

	bare := exec.Command("sh", "-i")
	process.DetachControllingTerminal(bare)
	stdin, err := bare.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := bare.Start(); err != nil {
		t.Fatalf("start bare shell: %v", err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = bare.Process.Kill(); _, _ = bare.Process.Wait() })
	time.Sleep(50 * time.Millisecond)
	dead := Pane{ID: "%2", Type: AgentClaude, Command: "sh", PID: bare.Process.Pid}
	if !dead.AgentCLIDead() {
		t.Fatalf("AgentCLIDead() = false for a bare shell with no children")
	}
	if (Pane{ID: "%3", Type: AgentClaude, Command: "zsh"}).AgentCLIDead() != true {
		t.Fatalf("AgentCLIDead() must fall back to the command when no pid is known")
	}
	if (Pane{ID: "%4", Type: AgentUser, Command: "zsh", PID: bare.Process.Pid}).AgentCLIDead() {
		t.Fatalf("user panes are never dead")
	}
}

func TestPaneProcessStartedCommandOnlySemantics(t *testing.T) {
	cases := []struct {
		name string
		pane Pane
		want bool
	}{
		{"empty", Pane{ID: "%1"}, false},
		{"still starting", Pane{ID: "%1", Command: "tmux"}, false},
		{"idle shell, no pid", Pane{ID: "%1", Command: "zsh"}, false},
		{"agent", Pane{ID: "%1", Command: "node"}, true},
		{"agent path", Pane{ID: "%1", Command: "/opt/bin/claude"}, true},
	}
	for _, tc := range cases {
		if got := paneProcessStarted(tc.pane); got != tc.want {
			t.Fatalf("%s: paneProcessStarted(%+v) = %v, want %v", tc.name, tc.pane, got, tc.want)
		}
	}
}

func TestPaneProcessStartedRecognizesNonInteractiveShellAndRejectsIdleShell(t *testing.T) {
	// Positive: non-interactive `sh -c` running a child (such as dash under
	// `tmux respawn-pane`) keeps tpgid == pgrp, so paneProcessStarted must
	// still recognize the live non-interactive shell root as started.
	wrapper := exec.Command("sh", "-c", "sleep 30; :")
	process.DetachControllingTerminal(wrapper)
	if err := wrapper.Start(); err != nil {
		t.Fatalf("start wrapper: %v", err)
	}
	t.Cleanup(func() { _ = wrapper.Process.Kill(); _, _ = wrapper.Process.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for !shellHasLiveDescendant(wrapper.Process.Pid, 4, 0) {
		if time.Now().After(deadline) {
			t.Fatalf("wrapper child never started for pid %d", wrapper.Process.Pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	live := Pane{ID: "%10", Command: "sh", PID: wrapper.Process.Pid}
	if !paneProcessStarted(live) {
		t.Fatalf("paneProcessStarted(%+v) = false, want true for live non-interactive sh -c", live)
	}

	// Planted negative 1: dead non-interactive shell must not be treated as started.
	dead := Pane{ID: "%11", Command: "sh", PID: wrapper.Process.Pid, Dead: true}
	if paneProcessStarted(dead) {
		t.Fatalf("paneProcessStarted(%+v) = true, want false for dead shell", dead)
	}

	// Planted negative 2: bare interactive shell with no foreground job must stay false.
	bare := exec.Command("sh", "-i")
	process.DetachControllingTerminal(bare)
	stdin, err := bare.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := bare.Start(); err != nil {
		t.Fatalf("start bare shell: %v", err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = bare.Process.Kill(); _, _ = bare.Process.Wait() })
	time.Sleep(50 * time.Millisecond)
	idle := Pane{ID: "%12", Command: "sh", PID: bare.Process.Pid}
	if paneProcessStarted(idle) {
		t.Fatalf("paneProcessStarted(%+v) = true, want false for idle interactive shell", idle)
	}
}

// A shell with a surviving child but no observable terminal owner must never
// be authorized as an agent input target. Otherwise a transient /proc or
// native process-table failure can turn a --robot-send into shell commands.
// IdleShell retains its conservative shell-launch semantics: the same unknown
// observation is still busy rather than an invitation to start another agent.
func TestAgentCLIDeadRefusesUnobservableInteractiveShellWithLiveChild(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires Unix shell process observations")
	}
	shell := exec.Command("sh", "-i")
	process.DetachControllingTerminal(shell)
	stdin, err := shell.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := shell.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, pid := range process.GetChildPIDs(shell.Process.Pid, 16) {
			if child, findErr := os.FindProcess(pid); findErr == nil {
				_ = child.Kill()
				_ = child.Release()
			}
		}
		_ = stdin.Close()
		_ = shell.Process.Kill()
		_, _ = shell.Process.Wait()
	})
	if _, err := stdin.Write([]byte("sleep 30 &\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !shellHasLiveDescendant(shell.Process.Pid, 4, 0) {
		if time.Now().After(deadline) {
			t.Fatal("interactive shell did not start the background job")
		}
		time.Sleep(10 * time.Millisecond)
	}
	tpgid, _, _, observed := process.SessionTerminalForeground(shell.Process.Pid)
	if observed && tpgid > 0 {
		t.Skip("fixture unexpectedly acquired a controlling terminal")
	}
	pane := Pane{ID: "%unknown-tty", Type: AgentCodex, Command: "sh", PID: shell.Process.Pid}
	if pane.IdleShell() {
		t.Fatal("shell readiness must still be conservative while a child runs")
	}
	if !pane.AgentCLIDead() {
		t.Fatal("unobservable terminal owner granted agent input despite a live background job")
	}
	pane.Type = AgentUser
	if pane.AgentCLIDead() {
		t.Fatal("an explicitly user-typed shell must remain available for shell input")
	}
}

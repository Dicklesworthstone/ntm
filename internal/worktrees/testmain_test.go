package worktrees

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

var (
	worktreesTemplateRoot string

	baseRepoTemplateOnce sync.Once
	baseRepoTemplateDir  string
	baseRepoTemplateErr  error

	mergeRepoTemplateOnce sync.Once
	mergeRepoTemplateDir  string
	mergeRepoTemplateErr  error
)

func TestMain(m *testing.M) {
	if os.Getenv("NTM_WORKTREES_TEST_ISOLATED") == "1" {
		os.Exit(m.Run())
	}

	cleanupGit, err := testutil.IsolateGitConfigProcess()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate worktrees git config: %v\n", err)
		os.Exit(1)
	}
	for k, v := range map[string]string{
		"GIT_CONFIG_NOSYSTEM":         "1",
		"GIT_CONFIG_COUNT":            "0",
		"GIT_AUTHOR_NAME":             "NTM Worktrees Test",
		"GIT_AUTHOR_EMAIL":            "ntm-test@example.invalid",
		"GIT_COMMITTER_NAME":          "NTM Worktrees Test",
		"GIT_COMMITTER_EMAIL":         "ntm-test@example.invalid",
		"NTM_WORKTREES_TEST_ISOLATED": "1",
	} {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintf(os.Stderr, "set worktrees test env %s: %v\n", k, err)
			cleanupGit()
			os.Exit(1)
		}
	}

	root, err := os.MkdirTemp("", "ntm-worktrees-templates-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create worktrees template root: %v\n", err)
		cleanupGit()
		os.Exit(1)
	}
	worktreesTemplateRoot = root

	code := m.Run()

	_ = os.RemoveAll(root)
	_ = os.Unsetenv("NTM_WORKTREES_TEST_ISOLATED")
	cleanupGit()
	os.Exit(code)
}

func runTemplateGit(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v in %s: %w\n%s", args, dir, err, out)
	}
	return nil
}

func ensureBaseGitRepoTemplate() (string, error) {
	baseRepoTemplateOnce.Do(func() {
		dir := filepath.Join(worktreesTemplateRoot, "base")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			baseRepoTemplateErr = err
			return
		}
		for _, args := range [][]string{
			{"init", "-b", "main"},
			{"config", "user.name", "NTM Test"},
			{"config", "user.email", "ntm@example.invalid"},
			{"config", "commit.gpgsign", "false"},
			{"commit", "--allow-empty", "-m", "initial"},
		} {
			if err := runTemplateGit(dir, args...); err != nil {
				baseRepoTemplateErr = err
				return
			}
		}
		baseRepoTemplateDir = dir
	})
	return baseRepoTemplateDir, baseRepoTemplateErr
}

func ensureMergeGitRepoTemplate() (string, error) {
	mergeRepoTemplateOnce.Do(func() {
		dir := filepath.Join(worktreesTemplateRoot, "merge")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			mergeRepoTemplateErr = err
			return
		}
		if err := runTemplateGit(dir, "init", "-b", "main"); err != nil {
			mergeRepoTemplateErr = err
			return
		}
		if err := runTemplateGit(dir, "config", "commit.gpgsign", "false"); err != nil {
			mergeRepoTemplateErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".ntm/\n"), 0o600); err != nil {
			mergeRepoTemplateErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("base\n"), 0o600); err != nil {
			mergeRepoTemplateErr = err
			return
		}
		if err := runTemplateGit(dir, "add", ".gitignore", "shared.txt"); err != nil {
			mergeRepoTemplateErr = err
			return
		}
		if err := runTemplateGit(dir, "commit", "-m", "base"); err != nil {
			mergeRepoTemplateErr = err
			return
		}
		mergeRepoTemplateDir = dir
	})
	return mergeRepoTemplateDir, mergeRepoTemplateErr
}

func copyDirTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

func cloneBaseGitRepoTemplate(t *testing.T, dst string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	src, err := ensureBaseGitRepoTemplate()
	if err != nil {
		t.Fatalf("build base git template: %v", err)
	}
	if err := copyDirTree(src, dst); err != nil {
		t.Fatalf("copy base git template to %s: %v", dst, err)
	}
}

func cloneMergeGitRepoTemplate(t *testing.T, dst string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	src, err := ensureMergeGitRepoTemplate()
	if err != nil {
		t.Fatalf("build merge git template: %v", err)
	}
	if err := copyDirTree(src, dst); err != nil {
		t.Fatalf("copy merge git template to %s: %v", dst, err)
	}
}

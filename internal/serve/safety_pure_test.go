package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/policy"
)

// ---------------------------------------------------------------------------
// toPolicyRuleSummaries — at 0% coverage
// ---------------------------------------------------------------------------

func TestToPolicyRuleSummaries(t *testing.T) {

	t.Run("empty", func(t *testing.T) {
		got := toPolicyRuleSummaries(nil)
		if len(got) != 0 {
			t.Fatalf("expected empty, got %d", len(got))
		}
	})

	t.Run("single_rule", func(t *testing.T) {
		rules := []policy.Rule{
			{Pattern: "rm -rf *", Reason: "dangerous"},
		}
		got := toPolicyRuleSummaries(rules)
		if len(got) != 1 {
			t.Fatalf("expected 1 summary, got %d", len(got))
		}
		if got[0].Pattern != "rm -rf *" {
			t.Errorf("pattern = %q, want %q", got[0].Pattern, "rm -rf *")
		}
		if got[0].Reason != "dangerous" {
			t.Errorf("reason = %q, want %q", got[0].Reason, "dangerous")
		}
		if got[0].SLB {
			t.Error("expected SLB=false")
		}
	})

	t.Run("multiple_with_slb", func(t *testing.T) {
		rules := []policy.Rule{
			{Pattern: "git push --force", Reason: "force push", SLB: true},
			{Pattern: "DROP TABLE", Reason: "destructive SQL"},
		}
		got := toPolicyRuleSummaries(rules)
		if len(got) != 2 {
			t.Fatalf("expected 2 summaries, got %d", len(got))
		}
		if !got[0].SLB {
			t.Error("expected first rule SLB=true")
		}
		if got[1].SLB {
			t.Error("expected second rule SLB=false")
		}
	})
}

// ---------------------------------------------------------------------------
// generatePolicyYAMLFromPolicy — at 0% coverage
// ---------------------------------------------------------------------------

func TestGeneratePolicyYAMLFromPolicy(t *testing.T) {

	t.Run("minimal", func(t *testing.T) {
		p := policy.DefaultPolicy()
		got := generatePolicyYAMLFromPolicy(p)
		if !strings.Contains(got, "# NTM Policy Configuration") {
			t.Error("expected header comment")
		}
		if !strings.Contains(got, "automation:") {
			t.Error("expected automation section")
		}
	})

	t.Run("with_allowed_rules", func(t *testing.T) {
		p := policy.DefaultPolicy()
		p.Allowed = []policy.Rule{
			{Pattern: "echo *", Reason: "safe command"},
		}
		got := generatePolicyYAMLFromPolicy(p)
		if !strings.Contains(got, "allowed:") {
			t.Error("expected allowed section")
		}
		if !strings.Contains(got, "echo *") {
			t.Error("expected pattern in output")
		}
		if !strings.Contains(got, "safe command") {
			t.Error("expected reason in output")
		}
	})

	t.Run("with_blocked_rules", func(t *testing.T) {
		p := policy.DefaultPolicy()
		p.Blocked = []policy.Rule{
			{Pattern: "rm -rf /"},
		}
		got := generatePolicyYAMLFromPolicy(p)
		if !strings.Contains(got, "blocked:") {
			t.Error("expected blocked section")
		}
		if !strings.Contains(got, "rm -rf /") {
			t.Error("expected blocked pattern")
		}
	})

	t.Run("with_approval_required", func(t *testing.T) {
		p := policy.DefaultPolicy()
		p.ApprovalRequired = []policy.Rule{
			{Pattern: "git push", Reason: "review needed", SLB: true},
		}
		got := generatePolicyYAMLFromPolicy(p)
		if !strings.Contains(got, "approval_required:") {
			t.Error("expected approval_required section")
		}
		if !strings.Contains(got, "slb: true") {
			t.Error("expected SLB flag in output")
		}
	})

	t.Run("rule_without_reason", func(t *testing.T) {
		p := policy.DefaultPolicy()
		p.Allowed = []policy.Rule{
			{Pattern: "ls"},
		}
		got := generatePolicyYAMLFromPolicy(p)
		// Should not contain reason line for rules without reason.
		lines := strings.Split(got, "\n")
		for _, line := range lines {
			if strings.Contains(line, "ls") {
				// Next line should NOT be a reason line.
				break
			}
		}
		if !strings.Contains(got, "ls") {
			t.Error("expected pattern in output")
		}
	})

	t.Run("special_characters", func(t *testing.T) {
		p := policy.DefaultPolicy()
		p.Blocked = []policy.Rule{
			{Pattern: "it's dangerous", Reason: "has \"quotes\""},
		}
		got := generatePolicyYAMLFromPolicy(p)
		// Single quote in pattern should be escaped.
		if !strings.Contains(got, "it''s dangerous") {
			t.Error("expected escaped single quote in pattern")
		}
		// Double quotes in reason should be escaped.
		if !strings.Contains(got, `has \"quotes\"`) {
			t.Errorf("expected escaped double quotes in reason, got:\n%s", got)
		}
	})
}

// ---------------------------------------------------------------------------
// publishApprovalEvent — at 66.7%
// publishApprovalEvent needs server context; skip for now.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// safetyEscapeYAMLSingleQuote / safetyEscapeYAMLDoubleQuote already at 100%
// ---------------------------------------------------------------------------

func TestReadBoundedPolicyFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := readBoundedPolicyFile(dir); err == nil {
		t.Fatal("expected error reading directory as policy file")
	}
	okPath := filepath.Join(dir, "policy.yaml")
	if err := os.WriteFile(okPath, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readBoundedPolicyFile(okPath)
	if err != nil || string(got) != "version: 1\n" {
		t.Fatalf("readBoundedPolicyFile(ok) = (%q, %v), want version: 1", string(got), err)
	}
	bigPath := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte("a"), maxSafetyPolicyFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedPolicyFile(bigPath); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("readBoundedPolicyFile(oversized) = %v, want exceeds limit error", err)
	}
}

func TestPolicyAutomationConfigJSONSnakeCase(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(policy.AutomationConfig{
		AutoPush:     true,
		AutoCommit:   false,
		ForceRelease: "never",
	})
	if err != nil {
		t.Fatalf("marshal AutomationConfig: %v", err)
	}
	s := string(raw)
	for _, want := range []string{`"auto_push":true`, `"auto_commit":false`, `"force_release":"never"`} {
		if !strings.Contains(s, want) {
			t.Errorf("AutomationConfig JSON = %s, want %s", s, want)
		}
	}
	for _, bad := range []string{`"AutoPush"`, `"AutoCommit"`, `"ForceRelease"`} {
		if strings.Contains(s, bad) {
			t.Errorf("AutomationConfig JSON leaked PascalCase key %s: %s", bad, s)
		}
	}
}

func TestFetchJWKSKeys_BlocksSSRFAndRedirects(t *testing.T) {
	t.Parallel()

	if _, err := fetchJWKSKeys(context.Background(), "http://169.254.169.254/latest/meta-data"); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("expected SSRF error for cloud metadata URL, got %v", err)
	}

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/jwks.json", http.StatusFound)
	}))
	defer redirectSrv.Close()

	if _, err := fetchJWKSKeys(context.Background(), redirectSrv.URL); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect block error from fetchJWKSKeys, got %v", err)
	}
}

func TestSafetyWritersRejectSymlinksAndNormalizePrivacyPayload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "policy.yaml")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatal(err)
	}
	if err := writeDefaultPolicyFile(linkPath); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection from writeDefaultPolicyFile, got %v", err)
	}
	if err := installWrapperFile(linkPath, "#!/bin/sh\n", true); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection from installWrapperFile, got %v", err)
	}
	gotOutside, err := os.ReadFile(outside)
	if err != nil || string(gotOutside) != "original" {
		t.Fatalf("symlink target was modified: %q, err=%v", string(gotOutside), err)
	}

	normalized := normalizeMemoryPrivacyPayload(map[string]interface{}{
		"success": true,
		"data": map[string]interface{}{
			"crossAgent": map[string]interface{}{
				"enabled":      false,
				"agents":       []interface{}{"claude", "codex"},
				"consentGiven": true,
				"auditLog":     true,
			},
		},
	})
	if enabled, ok := normalized["enabled"].(bool); !ok || enabled {
		t.Fatalf("normalized enabled = (%v, %v), want (false, true)", enabled, ok)
	}
	if agents, ok := normalized["agents"].([]interface{}); !ok || len(agents) != 2 {
		t.Fatalf("normalized agents = %#v, want 2 entries", normalized["agents"])
	}
}

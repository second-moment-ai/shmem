package ignore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRedact(t *testing.T) {
	m, err := Parse([]string{`sk-ant-api03-[A-Za-z0-9_-]+`})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != 1 || m.Rules[0].Kind != RuleRedact {
		t.Fatalf("expected 1 redact rule, got %d", len(m.Rules))
	}

	result, err := m.Apply("my key is sk-ant-api03-abc123XYZ and more text")
	if err != nil {
		t.Fatal(err)
	}
	expected := "my key is  and more text"
	if result != expected {
		t.Errorf("got %q, want %q", result, expected)
	}
}

func TestParseSubstitute(t *testing.T) {
	m, err := Parse([]string{`s/Bearer [A-Za-z0-9_.-]+/Bearer [REDACTED]/g`})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != 1 || m.Rules[0].Kind != RuleSubstitute {
		t.Fatalf("expected 1 substitute rule, got %v", m.Rules)
	}

	result, err := m.Apply("Authorization: Bearer eyJhbGci.abc123.xyz")
	if err != nil {
		t.Fatal(err)
	}
	expected := "Authorization: Bearer [REDACTED]"
	if result != expected {
		t.Errorf("got %q, want %q", result, expected)
	}
}

func TestParseDrop(t *testing.T) {
	m, err := Parse([]string{`d/BEGIN.*PRIVATE KEY/`})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != 1 || m.Rules[0].Kind != RuleDrop {
		t.Fatalf("expected 1 drop rule, got %v", m.Rules)
	}

	_, err = m.Apply("-----BEGIN RSA PRIVATE KEY-----\nMIIEpA...")
	if err != ErrFactDropped {
		t.Errorf("expected ErrFactDropped, got %v", err)
	}

	// Non-matching content should pass through
	result, err := m.Apply("just some normal text")
	if err != nil {
		t.Fatal(err)
	}
	if result != "just some normal text" {
		t.Errorf("got %q", result)
	}
}

func TestCommentsAndBlankLines(t *testing.T) {
	m, err := Parse([]string{
		"# This is a comment",
		"",
		"  ",
		"secret-[0-9]+",
		"# Another comment",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(m.Rules))
	}
}

func TestMultipleRulesAppliedInOrder(t *testing.T) {
	m, err := Parse([]string{
		`d/DROP_ME/`,
		`s/password=\S+/password=[REDACTED]/g`,
		`AKIA[A-Z0-9]{16}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Drop rule triggers
	_, err = m.Apply("this has DROP_ME in it")
	if err != ErrFactDropped {
		t.Errorf("expected drop, got %v", err)
	}

	// Substitute + redact
	result, err := m.Apply("password=hunter2 key=AKIAIOSFODNN7EXAMPLE")
	if err != nil {
		t.Fatal(err)
	}
	expected := "password=[REDACTED] key="
	if result != expected {
		t.Errorf("got %q, want %q", result, expected)
	}
}

func TestInvalidRegex(t *testing.T) {
	_, err := Parse([]string{`[invalid`})
	if err == nil {
		t.Error("expected error for invalid regex")
	}
}

func TestInvalidSubstitution(t *testing.T) {
	_, err := Parse([]string{`s/missing-end`})
	if err == nil {
		t.Error("expected error for invalid substitution syntax")
	}
}

func TestEmptyMatcher(t *testing.T) {
	m := &Matcher{}
	result, err := m.Apply("anything")
	if err != nil || result != "anything" {
		t.Errorf("empty matcher should pass through: got %q, err=%v", result, err)
	}
}

func TestNilMatcher(t *testing.T) {
	var m *Matcher
	result, err := m.Apply("anything")
	if err != nil || result != "anything" {
		t.Errorf("nil matcher should pass through: got %q, err=%v", result, err)
	}
}

func TestLoadNonexistent(t *testing.T) {
	m, err := Load("/nonexistent/.shmemignore")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != 0 {
		t.Errorf("expected empty rules, got %d", len(m.Rules))
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".shmemignore")
	err := os.WriteFile(path, []byte("# comment\nsecret-[0-9]+\nd/DROP/\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	m, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(m.Rules))
	}
}

func TestLoadForProject(t *testing.T) {
	// Set up a temp shmem root
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	// Global .shmemignore
	err := os.WriteFile(filepath.Join(root, ".shmemignore"), []byte("GLOBAL_SECRET_[0-9]+\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	// Project dir with its own .shmemignore
	projectDir := filepath.Join(root, "projects", "test-proj")
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(projectDir, ".shmemignore"), []byte("PROJECT_KEY_[A-Z]+\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}

	m, err := LoadForProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}

	// Should have 2 rules: project first, then global
	if len(m.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(m.Rules))
	}
	if m.Rules[0].Raw != "PROJECT_KEY_[A-Z]+" {
		t.Errorf("first rule should be project rule, got %q", m.Rules[0].Raw)
	}
	if m.Rules[1].Raw != "GLOBAL_SECRET_[0-9]+" {
		t.Errorf("second rule should be global rule, got %q", m.Rules[1].Raw)
	}

	// Both rules should work
	result, err := m.Apply("keys: PROJECT_KEY_ABC and GLOBAL_SECRET_123")
	if err != nil {
		t.Fatal(err)
	}
	expected := "keys:  and "
	if result != expected {
		t.Errorf("got %q, want %q", result, expected)
	}
}

func TestSedEscapedSlash(t *testing.T) {
	m, err := Parse([]string{`s/path\/to\/secret/[REDACTED]/g`})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Apply("found at path/to/secret here")
	if err != nil {
		t.Fatal(err)
	}
	expected := "found at [REDACTED] here"
	if result != expected {
		t.Errorf("got %q, want %q", result, expected)
	}
}

// --- LoadForProjectTag (unified-memory model) ---

func TestLoadForProjectTag_PerTagAndGlobalMerge(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	// Per-tag rules: redact "alpha-secret"
	tagDir := root + "/projects/alpha"
	if err := os.MkdirAll(tagDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tagDir+"/.shmemignore", []byte("alpha-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Global rules: redact "global-secret"
	if err := os.WriteFile(root+"/.shmemignore", []byte("global-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}

	matcher, err := LoadForProjectTag("alpha")
	if err != nil {
		t.Fatalf("LoadForProjectTag: %v", err)
	}

	// Both rules should apply.
	got, err := matcher.Apply("contains alpha-secret and global-secret here")
	if err != nil {
		t.Fatal(err)
	}
	if got != "contains  and  here" {
		t.Errorf("merged rules: got %q", got)
	}
}

func TestLoadForProjectTag_DifferentTagsHaveDifferentRules(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	os.MkdirAll(root+"/projects/work", 0700)
	os.MkdirAll(root+"/projects/personal", 0700)
	os.WriteFile(root+"/projects/work/.shmemignore", []byte("client-name\n"), 0600)
	os.WriteFile(root+"/projects/personal/.shmemignore", []byte("home-address\n"), 0600)

	work, _ := LoadForProjectTag("work")
	personal, _ := LoadForProjectTag("personal")

	// work matcher redacts client-name but not home-address
	got, _ := work.Apply("met client-name today, address home-address")
	if got != "met  today, address home-address" {
		t.Errorf("work matcher: got %q", got)
	}

	// personal matcher redacts home-address but not client-name
	got, _ = personal.Apply("met client-name today, address home-address")
	if got != "met client-name today, address " {
		t.Errorf("personal matcher: got %q", got)
	}
}

func TestLoadForProjectTag_EmptyTagOnlyGlobal(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	os.WriteFile(root+"/.shmemignore", []byte("global-only\n"), 0600)

	matcher, err := LoadForProjectTag("")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := matcher.Apply("contains global-only stuff")
	if got != "contains  stuff" {
		t.Errorf("got %q", got)
	}
}

func TestLoadForProjectTag_MissingPerTagFileIsNoOp(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	matcher, err := LoadForProjectTag("nonexistent-project")
	if err != nil {
		t.Fatalf("missing per-tag file should not error: %v", err)
	}
	if matcher == nil || len(matcher.Rules) != len(Builtin().Rules) {
		t.Errorf("expected only the built-in rules, got %v rules", len(matcher.Rules))
	}
}

// A root with no .shmemignore at all (a server account root, a store
// whose file was deleted) still gets the built-in credential rules.
func TestLoadForProjectTagIn_NoFilesStillAppliesBuiltin(t *testing.T) {
	root := t.TempDir()
	m, err := LoadForProjectTagIn(root, "billing")
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Apply("deploy key AKIAIOSFODNN7EXAMPLE")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("built-in rules didn't apply: %q", got)
	}
}

// A stale or hand-written global file doesn't lose patterns added to the
// defaults later: user rules run first, then the built-in set.
func TestLoadForProjectTagIn_UserRulesThenBuiltin(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".shmemignore"), []byte("s/INTERNAL-[0-9]+/[HOST]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := LoadForProjectTagIn(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if m.Rules[0].Raw != "s/INTERNAL-[0-9]+/[HOST]/g" {
		t.Errorf("user rule should come first, got %q", m.Rules[0].Raw)
	}
	pat := "github_pat_" + strings.Repeat("A1b2", 16)
	got, _ := m.Apply("INTERNAL-42 uses " + pat)
	if strings.Contains(got, "INTERNAL-42") || strings.Contains(got, pat) {
		t.Errorf("want both user and built-in rules applied, got %q", got)
	}
}

func TestLoadForTagsIn_MergesEveryTag(t *testing.T) {
	root := t.TempDir()
	for tag, rule := range map[string]string{"billing": "BILLING_[0-9]+", "team": "TEAM_[0-9]+"} {
		dir := filepath.Join(root, "projects", tag)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".shmemignore"), []byte(rule+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := LoadForTagsIn(root, "billing", "", "team", "billing")
	if err != nil {
		t.Fatal(err)
	}
	if want := 2 + len(Builtin().Rules); len(m.Rules) != want {
		t.Fatalf("got %d rules, want %d", len(m.Rules), want)
	}
	got, _ := m.Apply("BILLING_1 TEAM_2")
	if got != " " {
		t.Errorf("got %q", got)
	}
}

// --- EnsureGlobalDefault ---

func TestEnsureGlobalDefault_CreatesWhenMissing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	created, path, err := EnsureGlobalDefault()
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if !created {
		t.Error("first call should report created=true")
	}
	if path != root+"/.shmemignore" {
		t.Errorf("path = %q, want %s/.shmemignore", path, root)
	}
	body, _ := os.ReadFile(path)
	if string(body) != StubRules {
		t.Errorf("a fresh file should be the stub, got %q", body)
	}
	info, _ := os.Stat(path)
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("file perm = %o, want 0600", perm)
	}
}

func TestEnsureGlobalDefault_NoopWhenPresent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	// User-written content stays put — shmem must not clobber.
	custom := "# my custom rules\nsk-ant-stay/[KEEP]/g\n"
	if err := os.WriteFile(root+"/.shmemignore", []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}

	created, _, err := EnsureGlobalDefault()
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if created {
		t.Error("with existing file, created should be false")
	}
	got, _ := os.ReadFile(root + "/.shmemignore")
	if string(got) != custom {
		t.Errorf("ensure clobbered user content; got %q", string(got))
	}
}

// Defaults actually do what they advertise — paranoia check that the
// rules parse and redact a known-shape key.
func TestDefaultGlobalRules_RedactsAnthropicKey(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if _, _, err := EnsureGlobalDefault(); err != nil {
		t.Fatal(err)
	}

	matcher, err := LoadForProjectTag("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	in := "leaked: sk-ant-api03-" + strings.Repeat("a", 90) + " end"
	out, _ := matcher.Apply(in)
	if !strings.Contains(out, "[REDACTED-ANTHROPIC]") {
		t.Errorf("expected redaction marker in %q", out)
	}
	if strings.Contains(out, strings.Repeat("a", 90)) {
		t.Error("raw key body should not survive Apply")
	}
}

// Each default rule redacts an invented token of its shape and leaves a
// look-alike alone. Look-alikes are things that turn up in real captures:
// prose, identifiers, and docs that name a key format without holding one.
func TestDefaultGlobalRules_SecretShapes(t *testing.T) {
	m, err := Parse(strings.Split(DefaultGlobalRules, "\n"))
	if err != nil {
		t.Fatalf("parse defaults: %v", err)
	}
	hex := func(n int) string { return strings.Repeat("0123456789abcdef", n/16+1)[:n] }
	alnum := func(n int) string { return strings.Repeat("Ab3dEf7hIj", n/10+1)[:n] }
	pemBody := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7" + alnum(64)

	redact := []struct {
		name, in, marker, secret string
	}{
		{"openrouter", "OPENROUTER_API_KEY=sk-or-v1-" + hex(64) + " in .env", "[REDACTED-OPENROUTER]", hex(64)},
		{"github fine-grained", "token github_pat_11ABCDEFG0" + alnum(72) + " expired", "[REDACTED-GITHUB]", alnum(72)},
		{"aws temporary", "AWS_ACCESS_KEY_ID=ASIAQ3EXAMPLE7KEYID9 ok", "[REDACTED-AWS-KEY-ID]", "ASIAQ3EXAMPLE7KEYID9"},
		{"aws long-term", "key AKIAIOSFODNN7EXAMPLE here", "[REDACTED-AWS-KEY-ID]", "AKIAIOSFODNN7EXAMPLE"},
		{"slack bot", "SLACK_BOT_TOKEN=xoxb-1234567890-0987654321-" + alnum(24), "[REDACTED-SLACK]", alnum(24)},
		{"slack user", "xoxp-1234567890-0987654321-1122334455-" + hex(32), "[REDACTED-SLACK]", hex(32)},
		{"pem block", "cat id_rsa\n-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "\n" + pemBody + "\n-----END RSA PRIVATE KEY-----\nthen ssh", "[REDACTED-PRIVATE-KEY]", pemBody},
		{"openssh block", "-----BEGIN OPENSSH PRIVATE KEY-----\n" + pemBody + "\n-----END OPENSSH PRIVATE KEY-----", "[REDACTED-PRIVATE-KEY]", pemBody},
		{"pgp block", "-----BEGIN PGP PRIVATE KEY BLOCK-----\n\n" + pemBody + "\n-----END PGP PRIVATE KEY BLOCK-----", "[REDACTED-PRIVATE-KEY]", pemBody},
		{"pem in escaped json", `{"output":"-----BEGIN PRIVATE KEY-----\n` + pemBody + `\n-----END PRIVATE KEY-----\n"}`, "[REDACTED-PRIVATE-KEY]", pemBody},
		{"pem cut off before END", "-----BEGIN PRIVATE KEY-----\n" + pemBody + "\n" + pemBody, "[REDACTED-PRIVATE-KEY]", pemBody},
		{"shmem bearer", "Authorization: Bearer sk-dan-" + hex(32), "[REDACTED-SHMEM-BEARER]", hex(32)},
		{"unknown provider sk- key", "export FOO_KEY=sk-foo-" + alnum(48), "[REDACTED-API-KEY]", alnum(48)},
		{"sk- key with a long hex body", "key sk-xyz-" + hex(64) + " set", "[REDACTED-API-KEY]", hex(64)[32:]},
		{"aws temporary after escaped newline", `{"out":"id\nASIAQ3EXAMPLE7KEYID9\n"}`, "[REDACTED-AWS-KEY-ID]", "ASIAQ3EXAMPLE7KEYID9"},
		{"sk- key after escaped newline", `{"out":"env\nsk-foo-` + alnum(48) + `"}`, "[REDACTED-API-KEY]", alnum(48)},
		{"slack app-level", "SLACK_APP_TOKEN=xapp-1-A0123456789-" + hex(40), "[REDACTED-SLACK]", hex(40)},
		{"slack rotation refresh", "xoxe-1-" + alnum(40), "[REDACTED-SLACK]", alnum(40)},
		{"stripe live secret", "STRIPE_SECRET_KEY=sk_live_" + alnum(48), "[REDACTED-STRIPE]", alnum(48)},
		{"stripe test restricted", `{"key":"rk_test_` + alnum(32) + `"}`, "[REDACTED-STRIPE]", alnum(32)},
		{"url password", "DATABASE_URL=postgres://app:Hunter2pass@db.example.com:5432/app", "postgres://app:[REDACTED-PASSWORD]@db.example.com", "Hunter2pass"},
		{"url password, empty user", "redis://:s3cretPw@cache.example.com:6379", "redis://:[REDACTED-PASSWORD]@cache", "s3cretPw"},
		{"aws secret in credentials file", "[default]\naws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n", "aws_secret_access_key = [REDACTED-AWS-SECRET]", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
		{"aws secret env var", "export AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "[REDACTED-AWS-SECRET]", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
		{"aws secret in sts json", `"SecretAccessKey": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",`, "[REDACTED-AWS-SECRET]", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
		{"aws secret in escaped json", `{"out":"{\"SecretAccessKey\": \"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\"}"}`, "[REDACTED-AWS-SECRET]", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"},
		{"bearer header", `curl -H "Authorization: Bearer ` + alnum(40) + `" https://api.example.com`, "Authorization: Bearer [REDACTED-BEARER]", alnum(40)},
		{"jwt", "token=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9." + alnum(43), "[REDACTED-JWT]", "eyJzdWIiOiJhbGljZSJ9"},
		{"json refresh token", `{"refresh_token": "` + alnum(48) + `", "expiry": "2026-01-01"}`, `"refresh_token": "[REDACTED-TOKEN]"`, alnum(48)},
		{"escaped json access token", `{"out":"{\"access_token\":\"` + alnum(48) + `\"}"}`, "[REDACTED-TOKEN]", alnum(48)},
		{"hugging face", "HF_TOKEN=hf_" + alnum(34), "[REDACTED-HUGGINGFACE]", alnum(34)},
		{"npm", "//registry.npmjs.org/:_authToken=npm_" + alnum(36), "[REDACTED-NPM]", alnum(36)},
		{"gitlab", "GITLAB_TOKEN=glpat-" + alnum(20), "[REDACTED-GITLAB]", alnum(20)},
	}
	for _, tc := range redact {
		t.Run("redacts "+tc.name, func(t *testing.T) {
			out, err := m.Apply(tc.in)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if !strings.Contains(out, tc.marker) {
				t.Errorf("want %s in %q", tc.marker, out)
			}
			if strings.Contains(out, tc.secret) {
				t.Errorf("secret survived: %q", out)
			}
		})
	}

	keep := []struct{ name, in string }{
		{"sk- identifier in prose", "the task-scheduler-worker restarts on sk-learn upgrades"},
		{"short sk- label", "see sk-foo-bar for details"},
		{"hyphenated slug after sk-", "sk-docs-how-to-configure-the-retrieval-pipeline-for-large-stores"},
		{"word starting with ASIA", "ASIAPACIFICHEADQUARTERSREGION office"},
		{"Asia in prose", "Asia region ASIA-PACIFIC deploy"},
		{"github_pat_ named in docs", "fine-grained tokens start with github_pat_ followed by the token"},
		{"slack prefix named in docs", "Slack bot tokens start with xoxb- and user tokens with xoxp-"},
		{"private key rule in docs", "a drop rule like d/BEGIN.*PRIVATE KEY/ rejects the fact"},
		{"public key block", "-----BEGIN PUBLIC KEY-----\n" + pemBody + "\n-----END PUBLIC KEY-----"},
		{"openrouter prefix alone", "OpenRouter keys look like sk-or-v1-<64 hex>"},
		{"bearer in prose", "the bearer of this token is trusted; send a Bearer token in the header"},
		{"bearer placeholder", `curl -H "Authorization: Bearer $TOKEN" https://api.example.com`},
		{"refresh_token named", `the "refresh_token" field and access_token are cleared on logout`},
		{"empty refresh_token", `{"refresh_token": "", "access_token": "short"}`},
		{"url with a user, no password", "git clone ssh://git@github.com/example/repo.git and https://alice@example.com/x"},
		{"url with a port", "listening on http://localhost:8080/path and see https://example.com:443/a@b"},
		{"stripe publishable key", "pk_live_" + alnum(24) + " is public"},
		{"stripe key named in docs", "secret keys start with sk_live_ or sk_test_"},
		{"aws secret named in docs", "set aws_secret_access_key = <your secret> in ~/.aws/credentials"},
		{"snake_case identifier", "call my_hf_" + alnum(34) + " and task_live_" + alnum(24)},
		{"jwt prefix in docs", "JWTs start with eyJ because the header is base64 JSON"},
	}
	// Escaped newlines must keep their prefix when a key follows them.
	if out, _ := m.Apply(`a\nASIAQ3EXAMPLE7KEYID9`); out != `a\n[REDACTED-AWS-KEY-ID]` {
		t.Errorf("escaped newline prefix lost: %q", out)
	}
	for _, tc := range keep {
		t.Run("keeps "+tc.name, func(t *testing.T) {
			out, err := m.Apply(tc.in)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if out != tc.in {
				t.Errorf("look-alike changed:\n in: %q\nout: %q", tc.in, out)
			}
		})
	}
}

// A key cut off before its END line loses its base64 lines, not the
// conversation after them.
func TestDefaultGlobalRules_TruncatedPrivateKeyKeepsProse(t *testing.T) {
	m, err := Parse(strings.Split(DefaultGlobalRules, "\n"))
	if err != nil {
		t.Fatalf("parse defaults: %v", err)
	}
	body := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", 2)
	prose := "I see the key got cut off so I will regenerate it"
	for _, nl := range []string{"\n", `\n`} {
		in := "-----BEGIN PRIVATE KEY-----" + nl + body + nl + body + nl + nl + prose + ". Next"
		out, _ := m.Apply(in)
		if strings.Contains(out, body) || !strings.Contains(out, "[REDACTED-PRIVATE-KEY]") {
			t.Errorf("key body survived: %q", out)
		}
		if !strings.Contains(out, prose+". Next") {
			t.Errorf("prose after the key was removed: %q", out)
		}
	}
}

// A drop rule placed above the defaults still drops a fact holding a key;
// below them, the substitution has already removed what it looks for.
func TestDefaultGlobalRules_PrivateKeyDropRuleOrder(t *testing.T) {
	key := "-----BEGIN RSA PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n-----END RSA PRIVATE KEY-----"
	above, err := Parse(append([]string{"d/BEGIN.*PRIVATE KEY/"}, strings.Split(DefaultGlobalRules, "\n")...))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := above.Apply(key); !errors.Is(err, ErrFactDropped) {
		t.Errorf("drop rule above the defaults should drop, got err=%v", err)
	}
	below, err := Parse(append(strings.Split(DefaultGlobalRules, "\n"), "d/BEGIN.*PRIVATE KEY/"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := below.Apply(key); err != nil || out != "[REDACTED-PRIVATE-KEY]" {
		t.Errorf("below the defaults the key is redacted, not dropped: out=%q err=%v", out, err)
	}
}

// An untouched copy of a shipped default holds nothing of the user's, so
// it's replaced with the stub; the built-in rules cover it.
func TestEnsureGlobalDefault_ReplacesShippedDefault(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if err := os.WriteFile(root+"/.shmemignore", []byte(DefaultGlobalRules), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureGlobalDefault(); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(root + "/.shmemignore")
	if string(got) != StubRules {
		t.Errorf("shipped default should become the stub, got %q", got)
	}
}

func TestShippedDefaultsIncludesCurrent(t *testing.T) {
	if !IsShippedDefault(DefaultGlobalRules) {
		t.Fatal("DefaultGlobalRules changed: add sha256(Effective(DefaultGlobalRules)) to shippedDefaults so untouched copies are still recognized")
	}
	if IsShippedDefault(DefaultGlobalRules + "\nMY_RULE\n") {
		t.Error("a default plus a rule of the user's is not a shipped default")
	}
}

func TestWriteRuleFileVersionsAndConflicts(t *testing.T) {
	root := t.TempDir()
	v1, err := WriteRuleFile(root, "billing", "CLIENT-[0-9]+\n", "")
	if err != nil || v1 == "" {
		t.Fatalf("create: %q %v", v1, err)
	}
	if _, err := WriteRuleFile(root, "billing", "OTHER\n", ""); !errors.Is(err, ErrRuleFileConflict) {
		t.Errorf("stale version should conflict, got %v", err)
	}
	if _, err := WriteRuleFile(root, "billing", "s/broken(/x/g\n", v1); err == nil {
		t.Error("a rule that doesn't parse should be rejected")
	}
	if _, err := WriteRuleFile(root, "../escape", "X\n", ""); err == nil {
		t.Error("a path-like tag should be rejected")
	}
	files, err := ReadRuleFiles(root)
	if err != nil || len(files) != 1 || files[0].Tag != "billing" || files[0].Version != v1 {
		t.Fatalf("read: %+v %v", files, err)
	}
	if v, err := WriteRuleFile(root, "billing", "", v1); err != nil || v != "" {
		t.Fatalf("blank content should remove the file: %q %v", v, err)
	}
	if files, _ := ReadRuleFiles(root); len(files) != 0 {
		t.Errorf("file should be gone, got %+v", files)
	}
}

func TestMergeRuleFilesKeepsBothSides(t *testing.T) {
	got := MergeRuleFiles("# mine\nA\nB\n", "B\nC\n")
	if Effective(got) != "A\nB\nC" {
		t.Errorf("merge = %q", got)
	}
	if MergeRuleFiles("A\n", DefaultGlobalRules) != "A\n" {
		t.Error("an untouched default on the other side adds nothing")
	}
}

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// `shmem config show` — one-shot diagnostic for effective shmem
// configuration (issue #128). Surfaces every dimension that could be
// wrong: provider, model, API key presence, caller identity, project
// route, DB path, remote sync state, all with **provenance** (where
// each value came from). The recurring debugging pattern of "wait,
// what is shmem actually doing?" should collapse into one command
// invocation after this lands.
//
// Provenance is the load-bearing piece. Knowing a value is
// "anthropic" isn't enough — knowing it came from env vs .env vs
// auto-detect-from-API-key vs default is what lets you reason about
// config drift.

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect shmem configuration",
	}
	cmd.AddCommand(newConfigShowCmd())
	return cmd
}

func newConfigShowCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Print effective config with provenance for every value",
		Long: `Snapshot of what shmem will actually use on the next call:

  - QA provider + model (and where the value came from)
  - Routing provider + model
  - Share-scan provider + model, which inherit QA's by default
  - API key presence per provider (redacted, never printed in full)
  - Caller identity (the SHMEM_CALLER_* fields stamped on writes)
  - Project route from cwd + active DB path + fact count
  - Remote sync state (URL, redacted token, cursor age, reachability)

Every line shows the value AND the source — env file, shell env,
default, walk-up marker, or auto-detect. Run this when "shmem ask
gives me different answers than expected" — config drift between
machines / sessions is almost always the culprit.

--json emits a machine-readable shape for scripting.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			snap := captureConfig()
			if jsonOut {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(snap)
			}
			snap.PrintHuman(os.Stdout)
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON instead of the human-readable view")
	return cmd
}

// configValue is one "value + provenance" pair. Source is one of
// "shell", "file", "default", "auto-detect", "walk-up", "(unset)".
type configValue struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Source string `json:"source"`
}

type configSnapshot struct {
	QA          []configValue `json:"qa"`
	Routing     []configValue `json:"routing"`
	Scan        []configValue `json:"scan"`
	APIKeys     []configValue `json:"api_keys"`
	Caller      []configValue `json:"caller"`
	Project     []configValue `json:"project"`
	Remote      []configValue `json:"remote"`
	Logs        []configValue `json:"logs"`
	GeneratedAt time.Time     `json:"generated_at"`
}

// captureConfig builds the snapshot. Each section uses the same
// resolver pattern (shell wins over file wins over default) and tags
// the source explicitly.
func captureConfig() configSnapshot {
	snap := configSnapshot{GeneratedAt: time.Now()}

	// --- QA provider/model. Walks llm.QAProviderChain / llm.QAModelChain,
	// the same precedence the runtime resolves through, then API-key
	// auto-detect, then the ollama default. Walking the shared chain rather
	// than restating it is what keeps `config show` honest: this command
	// exists to tell the user what the runtime will do, so a private copy of
	// the ordering is a bug waiting to happen.
	qaProvider, qaProvSrc := resolveEnvChain(llm.QAProviderChain)
	if qaProvider == "" {
		if detected := autodetectProvider(); detected != "" {
			qaProvider = detected
			qaProvSrc = "auto-detect from API key"
		}
	}
	if qaProvider == "" {
		qaProvider = "ollama"
		qaProvSrc = "default"
	}
	qaModel, qaModelSrc := resolveEnvChain(llm.QAModelChain)
	if qaModel == "" {
		qaModel = defaultModelFor(qaProvider, llm.RoleQA)
		qaModelSrc = "default for " + qaProvider
	}
	accountAnswers := qasetup.Who() == qasetup.Account
	var qaHealth modelHealth
	if accountAnswers {
		snap.QA = []configValue{{Key: "provider", Value: "account", Source: "answered by " + qasetup.AccountHost()}}
	} else {
		snap.QA = []configValue{
			{Key: "provider", Value: qaProvider, Source: qaProvSrc},
			{Key: "model", Value: qaModel, Source: qaModelSrc},
		}
		// Verify the model actually exists. Provenance answers "where did
		// this value come from"; it can't answer "is this value still
		// valid", and a model string that was correct when written is
		// exactly what goes stale on the provider's schedule. Same
		// best-effort contract as the remote reachability probe below.
		qaHealth = checkModelHealth(llm.RoleQA, qaProvider, qaModel)
		snap.QA = append(snap.QA, configValue{
			Key: "model_check", Value: qaHealth.Summary, Source: "live provider model list",
		})
		if llm.QAIsLocal() {
			snap.QA = append(snap.QA, configValue{
				Key: "quality", Value: llm.LocalQANote, Source: "add an API key for better answers",
			})
		}
	}

	// --- Scan provider/model: share scans and distillation. Inherits
	// the QA pair unless SHMEM_SCAN_* is set (llm.NewScanLLMFromEnv).
	scanProv, scanProvSrc := resolveEnvChain(llm.ScanProviderChain)
	if scanProv == "" {
		scanProv, scanProvSrc = qaProvider, "inherits QA"
	}
	scanModel, scanModelSrc := qaModel, "inherits QA"
	if accountAnswers { // QA above shows the account, not these
		if scanProvSrc == "inherits QA" {
			scanProvSrc = qaProvSrc
		}
		scanModelSrc = qaModelSrc
	}
	if m, from := llm.ScanModel(); from == "SHMEM_SCAN_MODEL" {
		if m == "" {
			m = defaultModelFor(scanProv, llm.RoleQA)
			scanModelSrc = "default for " + scanProv
		} else {
			_, scanModelSrc = resolveEnv("SHMEM_SCAN_MODEL")
		}
		scanModel = m
	}
	snap.Scan = []configValue{
		{Key: "provider", Value: scanProv, Source: scanProvSrc},
		{Key: "model", Value: scanModel, Source: scanModelSrc},
	}

	// --- Routing provider/model. Mirrors the runtime's resolveProvider
	// chain (explicit → API-key auto-detect → ollama) so the display
	// can't claim ollama while the runtime auto-detected a cloud
	// provider from a key.
	routProv, routProvSrc := resolveEnvChain(llm.RoutingProviderChain)
	if routProv == "" {
		if detected := autodetectProvider(); detected != "" {
			routProv = detected
			routProvSrc = "auto-detect from API key"
		}
	}
	if routProv == "" {
		routProv = "ollama"
		routProvSrc = "default"
	}
	routModel, routModelSrc := resolveEnvChain(llm.RoutingModelChain)
	if routModel == "" {
		routModel = defaultModelFor(routProv, llm.RoleRouting)
		routModelSrc = "default for " + routProv
	}
	snap.Routing = []configValue{
		{Key: "provider", Value: routProv, Source: routProvSrc},
		{Key: "model", Value: routModel, Source: routModelSrc},
	}
	// Routing is usually the same pair as QA; reuse the verdict rather
	// than paying for a second identical probe.
	routHealth := qaHealth
	if accountAnswers || routProv != qaProvider || routModel != qaModel {
		routHealth = checkModelHealth(llm.RoleRouting, routProv, routModel)
	}
	snap.Routing = append(snap.Routing, configValue{
		Key: "model_check", Value: routHealth.Summary, Source: "live provider model list",
	})

	// --- API keys: redact, just show source so user knows it's there.
	for _, kpair := range []struct{ primary, alt string }{
		{"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY"},
		{"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY"},
		{"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY"},
		{"OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY"},
		{"TOGETHER_API_KEY", ""},
	} {
		v, src := resolveEnv(kpair.primary)
		if v == "" && kpair.alt != "" {
			v, src = resolveEnv(kpair.alt)
		}
		if v == "" {
			snap.APIKeys = append(snap.APIKeys, configValue{Key: kpair.primary, Value: "(unset)", Source: "—"})
		} else {
			snap.APIKeys = append(snap.APIKeys, configValue{Key: kpair.primary, Value: redact(v), Source: src})
		}
	}

	// --- Caller identity
	cu, cuSrc := resolveEnv("SHMEM_CALLER_USER")
	if cu == "" {
		cu = "(unset)"
		cuSrc = "—"
	}
	ca, caSrc := resolveEnv("SHMEM_CALLER_AGENT")
	if ca == "" {
		var src caller.Source
		ca, src = caller.Resolve("", os.Getenv)
		caSrc = string(src)
		if src == caller.FromDefault {
			caSrc = "default (no agent detected)"
		}
	}
	if config.LegacyCallerAgentIgnored() {
		caSrc += "; ignoring SHMEM_CALLER_AGENT=" + caller.LegacyEnvDefault + " in ~/.shmem/.env (an old init default)"
	}
	snap.Caller = []configValue{
		{Key: "user", Value: cu, Source: cuSrc},
		{Key: "agent", Value: ca, Source: caSrc},
	}

	// --- Project route from cwd + DB path + fact count
	cwd, _ := os.Getwd()
	projectTag := "(none)"
	projectSrc := "—"
	if tag, ok := projects.FindProjectMarker(); ok {
		projectTag = tag
		projectSrc = "cwd .shmem/project walk-up"
	} else if v := os.Getenv("SHMEM_DEFAULT_PROJECT"); v != "" {
		projectTag = v
		projectSrc = "shell env SHMEM_DEFAULT_PROJECT"
	}
	dbPath := projects.GetActiveDBPath()
	dbSrc := "default (~/.shmem/db)"
	if os.Getenv("SHMEM_DB_PATH") != "" {
		dbSrc = "shell env SHMEM_DB_PATH"
	} else if os.Getenv("SHMEM_TREE_PATH") != "" {
		dbSrc = "shell env SHMEM_TREE_PATH (deprecated — use SHMEM_DB_PATH)"
	}
	factCount := "(unknown)"
	newest := "(unknown)"
	if memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil); err == nil {
		defer memDB.Close()
		if stats, sErr := memDB.Stats(); sErr == nil {
			factCount = fmt.Sprintf("%d", stats.FactCount)
		}
		// Newest timestamp via Store.FactsSince(0); the result is asc-
		// ordered, so the last element is the newest. Bounded to a
		// single row equivalent — practically cheap.
		if all, _ := memDB.Store.All(); len(all) > 0 {
			newest = all[len(all)-1].Timestamp.Format(time.RFC3339)
		}
	}
	snap.Project = []configValue{
		{Key: "cwd", Value: cwd, Source: "process"},
		{Key: "project_tag", Value: projectTag, Source: projectSrc},
		{Key: "db_path", Value: dbPath, Source: dbSrc},
		{Key: "fact_count", Value: factCount, Source: "store.Stats"},
		{Key: "newest_fact", Value: newest, Source: "store.Stats"},
	}

	snap.Logs = logsConfig()

	// --- Remote sync — best-effort, doesn't fail the command if unreachable.
	rs, _ := remotes.Load()
	if rs == nil {
		snap.Remote = []configValue{{Key: "default", Value: "(none configured)", Source: "—"}}
	} else if r, ok := rs.DefaultRemote(); !ok {
		snap.Remote = []configValue{{Key: "default", Value: "(none configured)", Source: "—"}}
	} else {
		snap.Remote = []configValue{
			{Key: "name", Value: r.Name, Source: "~/.shmem/remotes.json"},
			{Key: "url", Value: r.URL, Source: "~/.shmem/remotes.json"},
			{Key: "token", Value: r.RedactedToken(), Source: "~/.shmem/remotes.json"},
			{Key: "added_at", Value: r.AddedAt.Format(time.RFC3339), Source: "~/.shmem/remotes.json"},
		}
		// Sync cursor
		if home, hErr := os.UserHomeDir(); hErr == nil {
			syncDir := filepath.Join(home, ".shmem", ".sync")
			if state, sErr := sync.LoadState(syncDir, r.URL); sErr == nil {
				cur := "(never synced — first pull uses 30d catch-up)"
				if !state.LastSync.IsZero() {
					age := time.Since(state.LastSync).Truncate(time.Second)
					cur = fmt.Sprintf("%s (%s ago)", state.LastSync.Format(time.RFC3339), age)
				}
				snap.Remote = append(snap.Remote, configValue{Key: "cursor", Value: cur, Source: "~/.shmem/.sync/state.json"})
			}
			// The queue lives under the shmem root, which SHMEM_ROOT moves.
			if queue, qErr := pending.OpenAt(projects.ActiveLocation()); qErr == nil {
				defer queue.Close()
				if st, stErr := queue.Stats(); stErr == nil {
					snap.Remote = append(snap.Remote,
						configValue{Key: "pending_writes", Value: fmt.Sprintf("%d", st.Pending), Source: "pending queue"},
					)
					if st.Retried > 0 {
						snap.Remote = append(snap.Remote, configValue{
							Key: "retried", Value: fmt.Sprintf("%d", st.Retried), Source: "pending queue",
						})
					}
				}
			}
		}
		// Reachability probe — 5s budget; this is diagnostic, not a hot path.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if conn, connErr := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()}); connErr == nil {
			_ = conn.Close()
			snap.Remote = append(snap.Remote, configValue{Key: "reachability", Value: "OK", Source: "MCP initialize handshake"})
		} else {
			snap.Remote = append(snap.Remote, configValue{Key: "reachability", Value: "UNREACHABLE: " + connErr.Error(), Source: "MCP initialize handshake"})
		}
	}

	return snap
}

// PrintHuman renders the snapshot for terminal viewing. Sections are
// padded so values line up vertically; provenance follows in brackets.
func (s configSnapshot) PrintHuman(w *os.File) {
	render := func(title string, kvs []configValue) {
		fmt.Fprintln(w, title)
		maxKey := 0
		for _, kv := range kvs {
			if len(kv.Key) > maxKey {
				maxKey = len(kv.Key)
			}
		}
		for _, kv := range kvs {
			fmt.Fprintf(w, "  %-*s = %s  [%s]\n", maxKey, kv.Key, kv.Value, kv.Source)
		}
		fmt.Fprintln(w)
	}
	render("QA pipeline", s.QA)
	render("Routing", s.Routing)
	render("Share scans", s.Scan)
	render("API keys (presence only — values redacted)", s.APIKeys)
	render("Caller identity", s.Caller)
	render("Project + storage", s.Project)
	render("Logs", s.Logs)
	render("Remote sync", s.Remote)
}

// logsConfig is the log settings: how long the store keeps its log rows
// (SHMEM_LOG_RETENTION), and whether usage recording is on.
func logsConfig() []configValue {
	keep, forever, err := usage.LogRetention()
	v, src := resolveEnv(usage.RetentionEnv)
	ret := configValue{Key: "retention", Value: usage.DescribeRetention(keep, forever), Source: src}
	switch {
	case v == "":
		ret.Source = "default"
	case err != nil:
		ret.Source = src + "; " + usage.RetentionEnv + "=" + v + " is invalid, so the default applies"
	}
	rec := configValue{Key: "usage_recording", Value: "on", Source: "default"}
	if uv, usrc := resolveEnv("SHMEM_USAGE"); uv != "" {
		rec.Source = usrc
		if uv == "off" {
			rec.Value = "off"
		}
	}
	return []configValue{ret, rec}
}

// --- helpers ---

// resolveEnv returns (value, source). Source is "shell" when the
// process env has it, "file" when ~/.shmem/.env does (loaded by
// config.LoadShmemEnv at startup, so by this point shell env covers
// both unless someone unset it post-load). Empty value → empty source.
//
// We can't reliably distinguish shell-original from file-loaded
// because both end up in os.Getenv by the time CLI commands run; the
// best heuristic is to re-read the .env file and compare. That extra
// I/O is fine for a diagnostic command but would be expensive on hot
// paths.
// resolveEnvChain walks a precedence chain from internal/llm and returns the
// first value set, with a source string naming where it came from. When the
// value came from a fallback rather than the chain's primary variable, the
// source says which variable supplied it — "SHMEM_QA_PROVIDER is unset and
// SHMEM_PROVIDER is why you are on openai" is the thing a user running
// `config show` is trying to find out.
func resolveEnvChain(chain []string) (value, source string) {
	for i, key := range chain {
		v, src := resolveEnv(key)
		if v == "" {
			continue
		}
		if i > 0 {
			src += " (via " + key + ")"
		}
		return v, src
	}
	return "", ""
}

func resolveEnv(key string) (string, string) {
	v := os.Getenv(key)
	if v == "" {
		return "", ""
	}
	// Check .env to see if the value came from there.
	if fromFile := readEnvFileValue(key); fromFile != "" {
		if fromFile == v {
			return v, "~/.shmem/.env"
		}
		// File and process env disagree → shell overrode the file.
		return v, "shell env (overrides ~/.shmem/.env=" + redact(fromFile) + ")"
	}
	return v, "shell env"
}

// readEnvFileValue reads ~/.shmem/.env directly (not via the
// LoadShmemEnv setup-time loader, which already merged into the
// process env). Returns "" if the file or key is missing.
func readEnvFileValue(key string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".shmem", ".env"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		raw := strings.TrimPrefix(line, "export ")
		if eq := strings.IndexByte(raw, '='); eq >= 0 {
			k := strings.TrimSpace(raw[:eq])
			if k == key {
				return strings.TrimSpace(raw[eq+1:])
			}
		}
	}
	return ""
}

// autodetectProvider mirrors internal/llm/registry.go's runtime auto-
// detect — what would happen on the next `shmem ask` if no provider
// is explicitly set. Kept duplicated rather than imported to keep the
// config command independent of the llm package's heavy deps.
func autodetectProvider() string {
	if os.Getenv("SHMEM_ANTHROPIC_KEY") != "" || os.Getenv("ANTHROPIC_API_KEY") != "" {
		return "anthropic"
	}
	if os.Getenv("SHMEM_OPENAI_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "" {
		return "openai"
	}
	if os.Getenv("SHMEM_GEMINI_API_KEY") != "" || os.Getenv("GEMINI_API_KEY") != "" {
		return "gemini"
	}
	if os.Getenv("SHMEM_OPENROUTER_API_KEY") != "" || os.Getenv("OPENROUTER_API_KEY") != "" {
		return "openrouter"
	}
	return ""
}

// defaultModelFor returns the same per-provider, per-role default
// NewLLM would use when SHMEM_QA_MODEL / SHMEM_LLM_MODEL is unset.
// Delegates to internal/llm so `shmem config show` and the runtime never
// drift apart — the role matters because OpenAI's QA and routing
// defaults differ. Only "mock" is special-cased here, for display.
func defaultModelFor(provider string, role llm.Role) string {
	if strings.EqualFold(provider, "mock") {
		return "—"
	}
	return llm.DefaultModelForRole(provider, role)
}

// redact returns the first 8 + … + last 4 chars for tokens/keys longer
// than 16 chars; shorter values get fully masked. Matches the same
// redaction shmem uses in `remote list` so the UX feels consistent.
func redact(v string) string {
	if len(v) <= 16 {
		return "****"
	}
	return v[:8] + "…" + v[len(v)-4:]
}

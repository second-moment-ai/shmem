package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/llm"
)

// Model health checking for the diagnostic commands.
//
// `shmem admin status` used to answer "is the LLM configured?" with "is
// there an API key?" — and printed "Setup: OK" on the strength of that.
// A user whose pinned OpenAI model had been retired therefore got a
// green status page and a 404 on every read: writes worked, reads
// didn't, and the doctor said everything was fine. Key presence is
// necessary but not sufficient, and the missing half is the half that
// rots on the provider's schedule rather than the user's.
//
// So the check now asks the provider whether it actually serves the
// configured model. Four outcomes, and keeping them distinct is the
// whole point:
//
//	OK          the provider serves this model right now
//	EXPIRING    it works today, but the provider has published a
//	            shutdown date — this is the state the reporting user was
//	            in some weeks before their reads broke, and the one where
//	            a warning is still cheap to act on
//	DEAD        the provider does not serve it — reads will fail, here's
//	            the fix
//	UNVERIFIED  we couldn't ask (offline, no key, provider can't list)
//
// UNVERIFIED must never render as DEAD. A flaky network that accuses a
// working config is worse than no check at all.

// modelProbeTimeout bounds the whole check. Diagnostic commands should
// feel instant; a hanging provider must not hang `shmem admin status`.
const modelProbeTimeout = 6 * time.Second

// modelHealth is the verdict for one configured (provider, model) pair.
type modelHealth struct {
	Provider string
	Model    string
	Status   string // "ok", "expiring", "dead", "unverified", "skipped"
	// Summary is a one-line rendering for status output.
	Summary string
	// Advice holds the multi-line remediation for a dead model, already
	// formatted by ProviderError.
	Advice string
	// ShutdownDate is the provider's published retirement date for this
	// model, when there is one. Set for both "expiring" and "dead".
	ShutdownDate time.Time
}

// Broken reports whether this verdict means reads will fail. Only a
// positive dead verdict counts — "unverified" and "expiring" both still
// work today.
func (h modelHealth) Broken() bool { return h.Status == "dead" }

// checkModelHealth verifies one role's configured model against the
// provider. Never returns an error: an unverifiable model is a reported
// state, not a command failure.
func checkModelHealth(role llm.Role, provider, model string) modelHealth {
	h := modelHealth{Provider: provider, Model: model}

	switch strings.ToLower(provider) {
	case "mock":
		h.Status = "skipped"
		h.Summary = "keyword-only, no synthesis"
		return h
	case "bedrock":
		// Listing Bedrock models needs a separate AWS API and IAM
		// permission most users won't have granted; don't imply we
		// checked something we didn't.
		h.Status = "skipped"
		h.Summary = "not verifiable (Bedrock model listing needs separate AWS permissions)"
		return h
	case llm.ProviderClaudeCLI, llm.ProviderCodexCLI:
		// Answers come through the agent CLI's own sign-in; its status
		// command is the check, and it costs no model call.
		label := llm.AgentCLILabel(provider)
		if llm.AgentCLISignedIn(provider) {
			h.Status = "ok"
			h.Summary = fmt.Sprintf("via your %s sign-in", label)
		} else {
			h.Status = "dead"
			h.Summary = fmt.Sprintf("%s is not installed or not signed in", label)
		}
		return h
	}

	if !llm.HasCredential(provider) {
		h.Status = "unverified"
		h.Summary = fmt.Sprintf("NO API KEY — %s", credentialHint(provider))
		return h
	}

	ctx, cancel := context.WithTimeout(context.Background(), modelProbeTimeout)
	defer cancel()

	info, err := llm.VerifyModel(ctx, llm.ProviderConfig{
		Provider: provider,
		Model:    model,
		Role:     role,
		BaseURL:  llm.OpenAIBaseURLFor(provider),
	})
	h.ShutdownDate = info.ShutdownDate

	switch {
	case err == nil && info.Expiring(time.Now()):
		// Works today, dies on a date the provider has already
		// published. Catching this window is the difference between the
		// user fixing config on a calm afternoon and discovering it
		// when every read starts 404ing.
		h.Status = "expiring"
		days := int(time.Until(info.ShutdownDate).Hours() / 24)
		h.Summary = fmt.Sprintf("OK for now — %s retires this model on %s (%d days); pick a replacement before then",
			provider, info.ShutdownDate.Format("2006-01-02"), days)
	case err == nil:
		h.Status = "ok"
		h.Summary = "OK — provider serves this model"
	case llm.IsModelNotFound(err):
		// The case this whole file exists for.
		h.Status = "dead"
		h.Summary = fmt.Sprintf("MODEL NOT AVAILABLE — %s does not serve %q; reads will fail", provider, model)
		h.Advice = err.Error()
	default:
		h.Status = "unverified"
		h.Summary = fmt.Sprintf("UNVERIFIED — could not reach %s to check (%v)", provider, firstLine(err))
	}
	return h
}

// credentialHint names the env vars for a provider's credential.
func credentialHint(provider string) string {
	switch strings.ToLower(provider) {
	case "anthropic":
		return "set ANTHROPIC_API_KEY (or SHMEM_ANTHROPIC_KEY) in " + config.EnvFileLabel()
	case "openai":
		return "set OPENAI_API_KEY (or SHMEM_OPENAI_API_KEY) in " + config.EnvFileLabel()
	case "gemini":
		return "set GEMINI_API_KEY (or SHMEM_GEMINI_API_KEY) in " + config.EnvFileLabel()
	case "openrouter":
		return "set OPENROUTER_API_KEY (or SHMEM_OPENROUTER_API_KEY) in " + config.EnvFileLabel()
	default:
		return "run 'shmem install'"
	}
}

// firstLine keeps a multi-line provider error to one line for inline
// status rendering; the full text is available via Advice.
func firstLine(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// newModelsCmd implements `shmem admin models [provider]` — print what a
// provider serves right now.
//
// This exists because "which models can I use?" is a question shmem
// forced users to answer somewhere else: the failure mode that prompted
// it ended with a user saying they didn't want to guess at their
// provider's current lineup. The provider already publishes the answer;
// surfacing it here means the fix for a dead model never leaves the
// terminal.
func newModelsCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "models [provider]",
		Short: "List the models a provider currently serves",
		Long: `Asks the provider for its live model list.

With no argument, uses the configured QA provider. Marks the model shmem
would use right now, so a retired or misspelled SHMEM_QA_MODEL is
visible at a glance.

  shmem admin models              # configured QA provider
  shmem admin models openai
  shmem admin models ollama       # what you have pulled locally

Bedrock is not listable here — its model catalog needs separate AWS
permissions.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Always resolve the configured pair so the listing can
			// mark it — including when the user names the provider
			// explicitly, which is exactly what someone debugging a
			// dead model does.
			qaProvider, qaModel := resolveQAProviderModel()
			provider := qaProvider
			if len(args) == 1 {
				provider = args[0]
			}
			configured := ""
			if strings.EqualFold(provider, qaProvider) {
				configured = qaModel
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), modelProbeTimeout)
			defer cancel()

			catalog, err := llm.ListModelsDetailed(ctx, llm.ProviderConfig{
				Provider: provider,
				BaseURL:  llm.OpenAIBaseURLFor(provider),
			})
			if err != nil {
				return fmt.Errorf("list %s models: %w", provider, err)
			}

			now := time.Now()

			if jsonOut {
				type modelRow struct {
					ID           string `json:"id"`
					ShutdownDate string `json:"shutdown_date,omitempty"`
					Retired      bool   `json:"retired,omitempty"`
				}
				rows := make([]modelRow, 0, len(catalog))
				for _, m := range catalog {
					r := modelRow{ID: m.ID, Retired: m.Retired(now)}
					if !m.ShutdownDate.IsZero() {
						r.ShutdownDate = m.ShutdownDate.Format("2006-01-02")
					}
					rows = append(rows, r)
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"provider":   provider,
					"configured": configured,
					"models":     rows,
				})
			}

			// Retirement state is part of the answer, not a footnote:
			// OpenAI keeps retired models in this listing, so an
			// unannotated list would show a user their dead model as if
			// it were a valid choice.
			fmt.Printf("%s lists %d models:\n", provider, len(catalog))
			var configuredEntry *llm.ModelInfo
			for i, m := range catalog {
				var notes []string
				switch {
				case m.Retired(now):
					notes = append(notes, fmt.Sprintf("RETIRED %s — not invokable", m.ShutdownDate.Format("2006-01-02")))
				case m.Expiring(now):
					notes = append(notes, fmt.Sprintf("retires %s", m.ShutdownDate.Format("2006-01-02")))
				}
				if configured != "" && m.ID == configured {
					notes = append(notes, "shmem is configured to use this")
					configuredEntry = &catalog[i]
				}
				if len(notes) == 0 {
					fmt.Printf("  %s\n", m.ID)
					continue
				}
				fmt.Printf("  %s  <- %s\n", m.ID, strings.Join(notes, "; "))
			}

			if configured == "" {
				return nil
			}
			switch {
			case configuredEntry == nil:
				fmt.Printf("\nWARNING: shmem is configured to use %q, which is NOT in this list.\n", configured)
				fmt.Printf("         Reads will fail until you change it. Edit SHMEM_QA_MODEL in %s.\n", config.EnvFileLabel())
			case configuredEntry.Retired(now):
				fmt.Printf("\nWARNING: shmem is configured to use %q, which %s retired on %s.\n",
					configured, provider, configuredEntry.ShutdownDate.Format("2006-01-02"))
				fmt.Printf("         It is still listed but no longer invokable — reads will fail until you change it.\n")
			case configuredEntry.Expiring(now):
				fmt.Printf("\nNOTE: %q works today but %s retires it on %s (%d days).\n",
					configured, provider, configuredEntry.ShutdownDate.Format("2006-01-02"),
					int(time.Until(configuredEntry.ShutdownDate).Hours()/24))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	return cmd
}

// resolveQAProviderModel returns the effective QA provider and model. It
// resolves through llm.QAProviderChain / llm.QAModelChain — the same chains
// NewQALLMFromEnv uses — rather than restating them, so this diagnostic
// cannot drift from the runtime it describes.
func resolveQAProviderModel() (provider, model string) {
	provider, _ = llm.FirstEnv(llm.QAProviderChain...)
	if provider == "" {
		provider = detectProvider()
	}
	model, _ = llm.FirstEnv(llm.QAModelChain...)
	if model == "" {
		model = llm.DefaultModelForRole(provider, llm.RoleQA)
	}
	return provider, model
}

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// `shmem config prompts` — the QA prompt text as data. It prints the
// effective prompt set in the SHMEM_QA_PROMPT_FILE format with every key
// present, so its output is both a record of what `shmem ask` will send and a
// complete seed for an override file.

func newConfigPromptsCmd() *cobra.Command {
	var defaults bool
	var check string
	cmd := &cobra.Command{
		Use:   "prompts",
		Short: "Print the effective QA prompt set (the SHMEM_QA_PROMPT_FILE format)",
		Long: `Print the QA prompt text shmem will use, as JSON in the format
SHMEM_QA_PROMPT_FILE reads. Every component is present, so the output is a
complete starting point for an override file:

  shmem config prompts --defaults > prompts.json
  # edit prompts.json, then:
  shmem config prompts --check prompts.json
  SHMEM_QA_PROMPT_FILE=prompts.json shmem ask "..."

A file may set any subset of the components; the rest keep their compiled
values. Validation refuses unknown keys, templates without {{question}} and
{{context}}, templates missing the markers the answer extractor reads, and
placeholders left unresolved.

--defaults prints the compiled defaults whatever SHMEM_QA_PROMPT_FILE says.
--check FILE validates FILE and prints its name, digest and overridden keys;
it exits non-zero when the file is invalid.`,
		Args: cobra.NoArgs,
		// Replaces the root hook, which would refuse to start while
		// SHMEM_QA_PROMPT_FILE names a broken file: --defaults and --check are
		// how you repair one. Without either flag the env file is loaded below,
		// with the same fail-loudly contract.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error { return nil },
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			switch {
			case check != "":
				ps, err := qa.LoadPromptSetFile(check)
				if err != nil {
					return err
				}
				fmt.Fprintln(out, describePromptSet(ps))
				return nil
			case defaults:
				return writePromptSet(out, qa.DefaultPromptSet())
			default:
				if _, err := qa.LoadPromptOverridesFromEnv(); err != nil {
					return err
				}
				return writePromptSet(out, qa.ActivePromptSet())
			}
		},
	}
	cmd.Flags().BoolVar(&defaults, "defaults", false, "Print the compiled defaults, ignoring "+qa.EnvPromptFile)
	cmd.Flags().StringVar(&check, "check", "", "Validate a prompt file and print its name, digest and overridden keys")
	cmd.MarkFlagsMutuallyExclusive("defaults", "check")
	return cmd
}

func writePromptSet(w io.Writer, ps qa.PromptSet) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(ps)
}

// describePromptSet is one line: name, digest, overridden keys.
func describePromptSet(ps qa.PromptSet) string {
	name := ps.Name
	if name == "" {
		name = "(unnamed)"
	}
	over := "(none)"
	if keys := ps.Overridden(); len(keys) > 0 {
		over = strings.Join(keys, ",")
	}
	return fmt.Sprintf("%s %s %s", name, ps.Digest(), over)
}

// promptFileRow is the `config show` line for SHMEM_QA_PROMPT_FILE. By the
// time it runs, the root hook has already loaded and validated the file.
func promptFileRow() configValue {
	path, src := resolveEnv(qa.EnvPromptFile)
	if path == "" {
		return configValue{Key: "prompt_file", Value: "compiled defaults", Source: "default"}
	}
	ps := qa.ActivePromptSet()
	return configValue{Key: "prompt_file", Value: path + " (" + describePromptSet(ps) + ")", Source: src}
}

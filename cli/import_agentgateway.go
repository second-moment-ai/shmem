package cli

// agentgateway request-log import.
//
// Reference: github.com/agentgateway/agentgateway (Apache-2.0, Rust),
// verified against v1.5.0. Enabling `config.logging.database.url` (and
// `config.database.url`) makes the gateway persist one row per request:
//
//	request_logs(id, started_at, completed_at, duration_ms, trace_id, span_id,
//	             http_status, error, gen_ai_operation_name, gen_ai_provider_name,
//	             gen_ai_request_model, gen_ai_response_model, input_tokens,
//	             output_tokens, total_tokens, cost, agentgateway_user,
//	             agentgateway_group, user_agent_name, has_payload, attributes_json)
//	request_log_payloads(log_id, request_prompt_json, response_completion_json)
//
// Payload content is written only when the access-log policy sets
// `database.llm: full`; on the default tier the payload table stays empty and
// this importer recovers metadata but no conversation text.
//
// IMPORTANT — scope of what is recoverable. The request log is an LLM log.
// Verified empirically on v1.5.0: eight MCP requests produced zero rows while
// one chat completion produced one. Backfill therefore recovers
// conversations, never tool calls. Historical tool calls exist only in the
// access-log stream, so a deployment that was not already exporting them has
// no such history to recover.
//
// Turn deltas. Every agent API call re-sends the whole conversation, so row N
// carries turns 1..N-1 inside request_prompt_json. Rows are replayed oldest
// first and each message is keyed on its content, so a turn is stored once
// with the timestamp of the request that first carried it.

import (
	"fmt"
	"time"

	"github.com/second-moment-ai/shmem/internal/gateway"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/types"
)

func runImportAgentgateway(dbURL string, since time.Time, limit int, dryRun bool, targetProject string, includeSystem bool) error {
	if dbURL == "" {
		return fmt.Errorf("--db is required for --from agentgateway " +
			"(path to the agentgateway request-log SQLite file, e.g. --db ./agw-logs.db)")
	}

	log, err := gateway.OpenLogDB(dbURL)
	if err != nil {
		return err
	}
	defer log.Close()

	rowCount, withPayload, err := log.Count(since)
	if err != nil {
		return fmt.Errorf("count request_logs: %w", err)
	}
	if rowCount == 0 {
		fmt.Printf("No request-log rows found in %s%s.\n", dbURL, sinceSuffix(since))
		fmt.Println("  agentgateway only logs LLM (`ai` backend) traffic here — MCP tool calls never land in this table.")
		return nil
	}
	fmt.Printf("Reading %s: %d request-log rows%s, %d with prompt/completion payloads.\n",
		dbURL, rowCount, sinceSuffix(since), withPayload)
	if withPayload == 0 {
		fmt.Println("  No payloads stored. Set `database.llm: full` on the access-log policy to capture content.")
	}

	sink, sinkPath, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	// Seed the deduper from facts already stored, so re-running an import —
	// or running one after the live receiver has been up — is a no-op rather
	// than a second copy of every turn.
	dedup := gateway.NewDeduper()
	seeded := seedGatewayDeduper(sink, dedup)

	opt := gateway.Options{
		IncludeSystem: includeSystem,
		Project:       targetProject,
	}
	// Ignore rules are per-project, and a backfill without --project spreads
	// facts across whatever projects the gateway asserted, so the matcher has
	// to follow each fact's own tag rather than the run's. Cached because a
	// large import calls this once per fact over a handful of projects.
	matchers := map[string]*ignore.Matcher{}
	matcherFor := func(project string) (*ignore.Matcher, error) {
		if m, ok := matchers[project]; ok {
			return m, nil
		}
		m, err := ignore.LoadForProjectTag(project)
		if err != nil {
			return nil, err
		}
		matchers[project] = m
		return m, nil
	}

	var facts []types.Fact
	var rowsSeen, redacted int
	err = log.Records(since, limit, func(rec gateway.Record) error {
		rowsSeen++
		for _, f := range rec.ToFacts(dedup, opt) {
			matcher, err := matcherFor(f.Project)
			if err != nil {
				return fmt.Errorf("load ignore rules for project %q: %w", f.Project, err)
			}
			content, err := matcher.Apply(f.Content)
			if err != nil || content == "" {
				redacted++
				dedup.Undo(f.DedupKey)
				continue
			}
			f.Content = content
			facts = append(facts, f)
		}
		return nil
	})
	if err != nil {
		return err
	}

	newCount, dupes, err := sink.AddBatch(targetProject, facts, dryRun)
	if err != nil {
		return err
	}

	verb := "Imported"
	if dryRun {
		verb = "Would import"
	}
	fmt.Printf("\n%s %d facts from %d rows (%d turns already stored, %d duplicate, %d redacted).\n",
		verb, newCount, rowsSeen, seeded, dupes, redacted)
	if !dryRun {
		fmt.Printf("Stored in %s\n", sinkPath)
	}
	if newCount == 0 && rowsSeen > 0 && withPayload == 0 {
		fmt.Println("\nNothing to store: the rows carry no conversation content.")
		fmt.Println("Turn on content capture in agentgateway and re-run:")
		fmt.Println("  frontendPolicies:\n    accessLog:\n      database:\n        llm: full")
	}
	return nil
}

// seedGatewayDeduper marks every gateway-sourced fact already in the store as
// seen. Returns how many were seeded.
func seedGatewayDeduper(sink *unifiedImportSink, d *gateway.Deduper) int {
	if sink.memDB == nil {
		return 0 // dry-run against a fresh root
	}
	all, err := sink.memDB.Store.All()
	if err != nil {
		return 0
	}
	n := 0
	for _, f := range all {
		if f.DedupKey != "" {
			d.Seed(f.DedupKey)
			n++
		}
	}
	return n
}

func sinceSuffix(since time.Time) string {
	if since.IsZero() {
		return ""
	}
	// Shown in local time, as the user gave it. A cutoff at local
	// midnight came from a date; anything else (a window, a time of
	// day) needs its time to be read right.
	l := since.In(time.Local)
	if l.Hour() == 0 && l.Minute() == 0 && l.Second() == 0 && l.Nanosecond() == 0 {
		return " since " + l.Format("2006-01-02")
	}
	return " since " + l.Format("2006-01-02 15:04")
}

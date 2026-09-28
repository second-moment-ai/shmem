package gateway

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/otlp"
)

// ---------- OTLP access-log source (live) ----------

// FromOTLP normalizes one decoded OTLP access-log record.
//
// The live path sees whatever the operator's CEL field bundle exports. Tool
// arguments and results arrive only if the bundle asks for them, and prompt
// and completion content only on the `full` content tier — so a record with
// no content is normal and yields no facts rather than an error.
func FromOTLP(r otlp.Record) Record {
	rec := Record{
		Time:     r.Time,
		TraceID:  r.TraceID,
		User:     r.Attr("shmem_identity", "shmem.identity", "agentgateway.user", "user"),
		Group:    r.Attr("shmem_team", "shmem.team", "agentgateway.group", "group"),
		Provider: r.Attr("gen_ai.provider.name", "shmem_llm_prov"),
		Model:    r.Attr("gen_ai.response.model", "gen_ai.request.model", "shmem_llm_model"),
		ToolName: r.Attr("gen_ai.tool.name", "shmem_tool"),
		Attrs:    r.Attrs,
	}
	if rec.Time.IsZero() {
		rec.Time = time.Now().UTC()
	}
	rec.ToolArgs = r.Attr("shmem_tool_args", "shmem.tool_args", "mcp.tool.arguments")
	rec.ToolResult = r.Attr("shmem_tool_res", "shmem.tool_result", "mcp.tool.result")
	if p := r.Attr("shmem_prompt", "shmem.prompt", "llm.prompt"); p != "" {
		rec.Prompt, _ = ParseMessages(p)
		if len(rec.Prompt) == 0 {
			rec.Prompt = []Message{{Role: "user", Text: p}}
		}
	}
	if c := r.Attr("shmem_completion", "shmem.completion", "llm.completion"); c != "" {
		rec.Completion, _ = ParseCompletion(c)
		if len(rec.Completion) == 0 {
			rec.Completion = []Message{{Role: "assistant", Text: c}}
		}
	}
	// A tools/call whose result was not exported still carries the call
	// itself, which is worth keeping. A non-tool MCP method (initialize,
	// tools/list) carries nothing and is dropped by ToFacts.
	return rec
}

// ---------- request-log database source (batch) ----------

// LogDB reads agentgateway's request-log store.
//
// agentgateway writes this table only for LLM traffic; MCP tool calls never
// reach it. Backfill therefore recovers conversations, not tool calls.
type LogDB struct {
	db *sql.DB
}

// OpenLogDB opens an agentgateway request-log database.
//
// agentgateway treats a postgres:// or postgresql:// URL as Postgres and
// anything else as a SQLite path. shmem currently reads only the SQLite
// form; Postgres needs a driver dependency and is reported as unsupported
// rather than silently returning nothing.
func OpenLogDB(url string) (*LogDB, error) {
	if strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://") {
		return nil, fmt.Errorf("postgres request-log stores are not supported yet (got %q); "+
			"point --db at a SQLite file, or export the rows and import those", url)
	}
	db, err := sql.Open("sqlite", url)
	if err != nil {
		return nil, fmt.Errorf("open request-log db %s: %w", url, err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open request-log db %s: %w", url, err)
	}
	var name string
	err = db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='request_logs'`).Scan(&name)
	if err == sql.ErrNoRows {
		db.Close()
		return nil, fmt.Errorf("%s has no request_logs table — is this an agentgateway log store? "+
			"enable it with config.logging.database.url", url)
	} else if err != nil {
		db.Close()
		return nil, fmt.Errorf("inspect %s: %w", url, err)
	}
	return &LogDB{db: db}, nil
}

func (l *LogDB) Close() error { return l.db.Close() }

// Count reports how many rows fall in the window, and how many carry
// prompt/completion payloads. Used by --dry-run to describe the corpus
// before anything is written.
func (l *LogDB) Count(since time.Time) (rows int, withPayload int, err error) {
	q := `SELECT COUNT(*), COALESCE(SUM(has_payload),0) FROM request_logs`
	args := []any{}
	if !since.IsZero() {
		q += ` WHERE completed_at >= ?`
		args = append(args, since.UTC().Format(time.RFC3339Nano))
	}
	err = l.db.QueryRow(q, args...).Scan(&rows, &withPayload)
	return
}

// Records streams rows in chronological order. Chronological order matters:
// the deduper keeps the first timestamp it sees for a message, so replaying
// oldest-first gives each turn the time it was actually said rather than
// the time it was last re-sent.
func (l *LogDB) Records(since time.Time, limit int, fn func(Record) error) error {
	q := `SELECT r.id, r.completed_at, r.trace_id, r.gen_ai_provider_name,
	             r.gen_ai_response_model, r.gen_ai_request_model,
	             r.agentgateway_user, r.agentgateway_group, r.user_agent_name,
	             r.attributes_json, p.request_prompt_json, p.response_completion_json
	      FROM request_logs r
	      LEFT JOIN request_log_payloads p ON p.log_id = r.id`
	args := []any{}
	if !since.IsZero() {
		q += ` WHERE r.completed_at >= ?`
		args = append(args, since.UTC().Format(time.RFC3339Nano))
	}
	q += ` ORDER BY r.completed_at ASC, r.id ASC`
	if limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, limit)
	}
	rows, err := l.db.Query(q, args...)
	if err != nil {
		return fmt.Errorf("query request_logs: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id, completedAt                  string
			traceID, provider, respModel     sql.NullString
			reqModel, user, group, userAgent sql.NullString
			attrsJSON, promptJSON, complJSON sql.NullString
		)
		if err := rows.Scan(&id, &completedAt, &traceID, &provider, &respModel, &reqModel,
			&user, &group, &userAgent, &attrsJSON, &promptJSON, &complJSON); err != nil {
			return fmt.Errorf("scan request_logs row: %w", err)
		}
		rec := Record{
			ID:       id,
			Time:     parseGatewayTime(completedAt),
			TraceID:  traceID.String,
			Provider: provider.String,
			Model:    firstNonEmpty(respModel.String, reqModel.String),
			User:     user.String,
			Group:    group.String,
			Attrs:    map[string]string{},
		}
		if attrsJSON.Valid && attrsJSON.String != "" {
			var raw map[string]any
			if err := json.Unmarshal([]byte(attrsJSON.String), &raw); err == nil {
				for k, v := range raw {
					rec.Attrs[k] = scalarString(v)
				}
			}
		}
		if userAgent.Valid && userAgent.String != "" {
			rec.Attrs["user_agent.name"] = userAgent.String
		}
		if promptJSON.Valid {
			rec.Prompt, _ = ParseMessages(promptJSON.String)
		}
		if complJSON.Valid {
			rec.Completion, _ = ParseCompletion(complJSON.String)
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
	return rows.Err()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func scalarString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%g", t)
	case bool:
		return fmt.Sprintf("%t", t)
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return fmt.Sprintf("%v", t)
		}
		return string(b)
	}
}

// parseGatewayTime accepts the timestamp formats agentgateway writes.
func parseGatewayTime(s string) time.Time {
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

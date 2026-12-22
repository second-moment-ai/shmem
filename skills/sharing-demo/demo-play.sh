#!/usr/bin/env bash
# Screenplay for the sharing demo video (memberships: projects are
# sets of facts; sharing moves memberships, one fact id everywhere).
# FAST=1 runs headless-fast (dry runs); default pacing is for recording.
set -u
# Honor SHMEM_DEMO_DIR like setup.sh/seed.sh/teardown.sh — otherwise a
# sandbox created elsewhere is invisible here and every act fails on
# missing binaries.
DEMO="${SHMEM_DEMO_DIR:-$HOME/.shmem-sharing-demo}"
D="$DEMO/as-dan"; T="$DEMO/as-taylor"
MARKER="$DEMO/demo-done"
rm -f "$MARKER"

# Reap the dashboard subprocess (Act 12) on any exit, including a
# SIGINT/SIGTERM mid-recording — teardown.sh only tracks server.pid.
DASH_PID=""
cleanup() { [ -n "$DASH_PID" ] && kill "$DASH_PID" 2>/dev/null; }
trap cleanup EXIT INT TERM

# need aborts with a clear message when an extracted id is empty (e.g. a
# scan/distill produced nothing because no LLM is configured) rather than
# letting later acts run `shmem share ""` and cascade blank-id failures.
need() {
  if [ -z "${2:-}" ]; then
    echo "demo-play: no $1 to continue with (scan/distill produced nothing — is an LLM configured?)." >&2
    exit 1
  fi
}

GREEN=$'\e[1;32m'; CYAN=$'\e[1;36m'; YELLOW=$'\e[1;33m'; DIM=$'\e[2m'; BOLD=$'\e[1m'; R=$'\e[0m'

if [ "${FAST:-0}" = "1" ]; then TYPE_DELAY=0; SHORT=0.2; MED=0.3; LONG=0.4; EDPAUSE=0.2; else TYPE_DELAY=0.016; SHORT=2.5; MED=4; LONG=7; EDPAUSE=7; fi
export DEMO_EDITOR_PAUSE="$EDPAUSE"
export SHMEM_EDITOR="$DEMO/demo-editor"

pause() { sleep "$1"; }
banner() {
  clear; echo; echo; echo "  ${BOLD}${CYAN}$1${R}"; echo
  [ -n "${2:-}" ] && { echo "  ${DIM}$2${R}"; echo; }
  pause "$MED"
}
caption() { echo "${YELLOW}▸ $1${R}"; pause "$SHORT"; }
type_line() {
  printf "\n${GREEN}%s${R} " "$1"
  local s="$2"
  if [ "$TYPE_DELAY" = "0" ]; then printf '%s' "$s"; else
    local i; for ((i=0;i<${#s};i++)); do printf '%s' "${s:i:1}"; sleep "$TYPE_DELAY"; done
  fi
  printf '\n'; pause 0.4
}
dan()    { type_line 'dan$'    "shmem $*"; "$D" "$@"; pause "$MED"; }
taylor() { type_line 'taylor$' "shmem $*"; "$T" "$@"; pause "$MED"; }

# ══════════════════════════════════════════════════════════════════
banner "shmem · sharing — projects are sets of facts" "A share moves a MEMBERSHIP: same fact, one id everywhere, no copies. Rules nominate. Grants decide who reads."

banner "1 · The rules" "Plain YAML: what to nominate, what NEVER to share, where shares go by default."
"$D" share status >/dev/null 2>&1   # seeds the template on first touch
type_line 'dan$' 'shmem share rules'
"$D" share rules 2>/dev/null | grep -v '^#' | grep -v '^  *#' | grep -v '^$' | sed -e 's/^/  /' | head -24
pause "$LONG"

banner "2 · scan → nominations" "The scan NOMINATES: a span of facts to share verbatim, or a distilled fact it mints. Nothing is shared."
dan share scan
dan share
NOM=$("$D" share status --json 2>/dev/null | python3 -c 'import json,sys; d=json.load(sys.stdin)["nominations"]; print(d[0]["id"] if d else "")')
need "nomination" "$NOM"
caption "the README-typo chore was NOT nominated. Rules propose — you decide."

banner "3 · share — a membership, not a copy" "The fact JOINS the target project under its own id. Who can READ it is a separate, deliberate act."
caption "a typo'd --to fails safe (deliberate aims must name real projects):"
type_line 'dan$' "shmem share $NOM --to team-memoriez"
"$D" share "$NOM" --to team-memoriez 2>&1 | tail -1
pause "$SHORT"
dan share "$NOM"
FACT=$("$D" share log --json 2>/dev/null | python3 -c 'import json,sys; r=json.load(sys.stdin); print(next((x["fact_id"] for x in r if x["event"]=="share"), ""))')
need "shared fact" "$FACT"
caption "same fact, same id — the space is a membership row, not a copy:"
type_line 'dan$' "sqlite3 ~/.shmem/db/facts/shmem.db \"SELECT fact_id, project FROM memberships WHERE fact_id='${FACT:0:8}…'\""
sqlite3 "$DEMO/dan-root/db/facts/shmem.db" "SELECT substr(fact_id,1,8)||'…', project, actor FROM memberships WHERE fact_id='$FACT';"
pause "$MED"
caption "shmem told us nobody can read it yet. Reading is a grant on the project:"
dan project share team-memories -g dan/demo-team -p r
caption "and 'share show' answers: where is this fact visible, right now?"
dan share show "$FACT"

banner "4 · The teammate just… has it" "Granted projects auto-pull like your own root. No pull command."
type_line 'taylor$' 'shmem ask "what did dan figure out about recall latency?"'
"$T" ask "what did dan figure out about recall latency?" 2>/dev/null | head -8
pause "$MED"
taylor share log
caption "and dan's raw project stays private:"
type_line 'taylor$' 'shmem pull --project dan/shmem-perf'
"$T" pull --project dan/shmem-perf 2>&1 | tail -1
pause "$SHORT"

banner "5 · Redaction mints facts" "The boundary only places or refuses: a filter hit mints a cleaned fact — and THAT ships. The true capture stays private."
caption "a session capture holds a key:"
type_line 'dan$' 'shmem add "deploy note: the staging loader uses key AKIA… until the vault migration lands"'
KEYFACT=$(SHMEM_DEFAULT_PROJECT=shmem-perf "$D" add --source user "deploy note: the staging loader uses key AKIAABCDEFGHIJKLMNOP until the vault migration lands" | grep -o 'id=[a-f0-9-]*' | cut -d= -f2)
echo "  Memory stored (id=$KEYFACT)."
caption "a share filter substitutes AWS keys on the way out:"
type_line 'dan$' "echo 's/AKIA[A-Z0-9]{16}/AWS_KEY_REDACTED/g' >> ~/.shmem/.shmemignore"
echo 's/AKIA[A-Z0-9]{16}/AWS_KEY_REDACTED/g' >> "$DEMO/dan-root/.shmemignore"
dan share "$KEYFACT"
caption "the space holds the cleaned fact — byte-identical to a fact in dan's store:"
type_line 'dan$' "sqlite3 ~/.shmem/db/facts/shmem.db \"SELECT content FROM facts JOIN memberships … WHERE project='team-memories' AND content LIKE '%loader%'\""
sqlite3 "$DEMO/dan-root/db/facts/shmem.db" "SELECT substr(f.content,1,80) FROM facts f JOIN memberships m ON f.id=m.fact_id WHERE m.project='team-memories' AND f.content LIKE '%loader%';"
pause "$MED"
rm -f "$DEMO/dan-root/.shmemignore"   # keep later captures unfiltered

banner "6 · Auto-share — a per-rule dial" "Flip one rule to mode: share. Shares to its target without review — loudly, revocably."
type_line 'dan$' 'shmem share rules --edit   # gotchas → mode: share'
# The rules are not a file to overwrite: the edit goes through the
# command, with the new rules standing in for the editor.
cat > "$DEMO/rules-auto-share.yml" <<'RULES'
settings:
  status-window: 7d
  default-target: team-memories
rules:
  - title: gotchas
    criteria: bugs or gotchas that cost real time to figure out
    mode: share
  - title: milestones
    criteria: something was merged, deployed, released, or a milestone completed
    mode: draft
  - title: decisions
    criteria: decisions with lasting consequences
    mode: draft
never:
  - title: credentials
    criteria: secrets, tokens, API keys, passwords
RULES
SHMEM_EDITOR="cp $DEMO/rules-auto-share.yml" "$D" share rules --edit >/dev/null
sed -e 's/^/  /' "$DEMO/rules-auto-share.yml"
pause "$MED"
caption "a new session happens: dan root-causes a flaky test (captured by hooks)…"
SHMEM_DEFAULT_PROJECT=shmem-perf "$D" add --source user "the TestConcurrentWrite flake is back on CI, third time this week — root-cause it" >/dev/null
SHMEM_DEFAULT_PROJECT=shmem-perf "$D" add --source llm "Root cause: two shmem-mcp requests race on the tree page save — the flock only covered the insert, not the save. Fix: extend the flock over the whole load-insert-save cycle. 500 consecutive green runs since (was 1-in-12 flaky)." >/dev/null
SHMEM_DEFAULT_PROJECT=shmem-perf "$D" add --source user "great, ship it and close the CI issue" >/dev/null
caption "…the session-end scan runs (hooks spawn it detached; here by hand):"
dan share scan
caption "auto-shares report once, under shared: — and status keeps them visible for 7 days:"
dan share
AUTOFACT=$("$D" share log --json 2>/dev/null | python3 -c 'import json,sys; rows=json.load(sys.stdin) or []; print(next((r["fact_id"] for r in rows if r["event"]=="share"), ""))')
need "auto-shared fact" "$AUTOFACT"

banner "7 · Amend — retract and replace" "No forked history: --amend unshares the fact everywhere it lives, opens \$EDITOR, and shares the revision. Both acts on the record."
dan share --amend "$AUTOFACT"
dan share log

banner "8 · Unshare — confirmed, visible, no residue" "Retraction removes the membership. Events carry NO content — the log joins to the live fact, so a retracted fact leaves nothing behind."
type_line 'dan$' "shmem unshare $FACT"
echo y | "$D" unshare "$FACT"
pause "$MED"
caption "the shared history keeps the EVENT, but the content is gone — '(retracted)':"
dan share log
caption "taylor's next read applies the tombstone:"
type_line 'taylor$' 'shmem ask "anything new from dan?"'
"$T" ask "anything new from dan?" >/dev/null 2>&1
taylor share log

banner "9 · A co-writable space" "One project, several writers. The owner hosts; -p rw lets the group share into it — and retract, on the record."
caption "dan starts a team wiki space from recent work:"
dan share --since 20m --about "the concurrent write flake fix" --to team-wiki --create
caption "and grants the team write access:"
dan project share team-wiki -g dan/demo-team -p rw
caption "now TAYLOR shares into dan's space:"
SHMEM_DEFAULT_PROJECT=oncall "$T" add --source user "figured out the pager noise: the healthcheck timeout was 1s, p99 startup is 1.4s — bumped to 3s, alerts quiet since" >/dev/null
taylor share --since 10m --about "the pager noise fix" --to dan/team-wiki
caption "dan's next read pulls it in — one space, two authors, every act attributed:"
type_line 'dan$' 'shmem ask "what landed in the team wiki?"'
"$D" ask "what landed in the team wiki?" >/dev/null 2>&1
dan share log --project team-wiki
caption "the grant is exactly as wide as it says — taylor cannot touch dan's private projects:"
type_line 'taylor$' 'shmem share --since 10m --about "anything" --to dan/shmem-perf'
"$T" share --since 20m --about "the pager noise fix" --to dan/shmem-perf 2>&1 | tail -2
pause "$MED"
caption "trusted group, real accountability: anyone with write access can retract — on the record:"
TWFACT=$("$D" share log --project team-wiki --json 2>/dev/null | python3 -c 'import json,sys; rows=json.load(sys.stdin); print(next((r["fact_id"] for r in rows if r["actor"]=="taylor" and r["event"]=="share"), ""))')
need "team-wiki fact" "$TWFACT"
type_line 'dan$' "shmem unshare $TWFACT --from team-wiki"
echo y | "$D" unshare "$TWFACT" --from team-wiki
pause "$MED"

banner "10 · The grant IS the standing share" "No extra mode: grant read on a project and captures into it are visible as they land."
dan admin project create pairing
dan project share pairing -g dan/demo-team -p r
caption "a capture lands in the pairing project (via the auto-save hook):"
type_line 'dan$' 'echo '"'"'{"prompt":"pairing note: rate limiter is a token bucket, burst=50","cwd":"pairing-dir"}'"'"' | shmem hook user-message'
echo '{"prompt":"pairing note: the rate limiter is a token bucket, burst=50, refill=10 per second","cwd":"'$DEMO'/pairing-dir"}' | "$D" hook user-message
caption "capture into a marked directory IS a share-to-self — one membership row:"
sqlite3 "$DEMO/dan-root/db/facts/shmem.db" "SELECT m.project, substr(f.content,1,52) FROM memberships m JOIN facts f ON f.id=m.fact_id WHERE m.project='pairing';"
pause "$MED"
caption "taylor's reads sweep it in automatically:"
type_line 'taylor$' 'shmem query "token bucket" --limit 1'
"$T" ask "noop" >/dev/null 2>&1   # trigger the auto-pull sweep
"$T" query "token bucket" --limit 1 2>/dev/null | head -3
pause "$MED"
caption "status keeps standing streams visible — 'Project grants':"
dan share

banner "11 · Agents share too" "MCP tools: scan_shares, share_facts (the chat is the editor), unshare_facts. See the live-session video."
dan share log --all

banner "12 · The dashboard" "Nominations, shared facts, the space log, and the private audit — same data as the CLI."
"$D" dashboard --port 8719 >/dev/null 2>&1 &
DASH_PID=$!
pause 2
if [ "${FAST:-0}" != "1" ]; then
  open "http://127.0.0.1:8719/#/sharing"
  pause 3
  osascript <<'AS' >/dev/null 2>&1
tell application "System Events"
	set frontApp to name of first application process whose frontmost is true
end tell
tell application frontApp
	activate
	try
		set bounds of front window to {60, 60, 1560, 1000}
	end try
end tell
AS
  pause 13
  osascript -e 'tell application "Terminal" to activate' >/dev/null 2>&1
else
  curl -s "http://127.0.0.1:8719/api/spacelog" | head -c 120; echo
fi
kill "$DASH_PID" 2>/dev/null

banner "Capture is automatic. Sharing is a membership." "One id per fact, everywhere. Grants are the audience. Retraction leaves no residue — always loud, always on the record."
"$D" share log
pause "$LONG"
echo; echo "  ${DIM}github.com/second-moment-ai/shmem · sharing stack${R}"; echo
pause "$MED"

touch "$MARKER"

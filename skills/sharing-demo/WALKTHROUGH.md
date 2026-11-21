# Sharing — walkthrough (projects are sets of facts)

Every sharing feature, end to end. Two personas share one local
server: **dan** (author) and **taylor** (teammate).
`D` = `~/.shmem-sharing-demo/as-dan`, `T` = `…/as-taylor`.

Run `./setup.sh` first (binaries, local multi-tenant server, group
`dan/demo-team` with taylor accepted, seeded corpus, a display-only
`demo-editor` for scripted runs). The scripted version is
`demo-play.sh` (`FAST=1` for a headless dry-run).

The model: **a project is a set of facts, and a share moves a
MEMBERSHIP** — the fact joins the target project under its one global
id. No copies, no origin pointers: the same fact id on every database
it reaches. Your private stream is the facts with no memberships
(absence = default project); capture into a marked directory is a
share-to-self. **Rules** (plain YAML) nominate — a span to share
verbatim, or a redacted or narrated fact the scan mints — and `never:` rules say
what must not leave (global = content policy; per-project = protects
that TARGET). **Targets are projects**: a bare name is yours,
`owner/name` is a co-writable space. **Grants are the audience**:
`shmem project share <p> -g <group> -p r|rw`. **Content changes only by
minting facts**: edits, amends, and redaction hits mint a new private
fact and share that — the boundary only places or refuses.

```
shmem share                        # bare = status (pure read)
shmem share <fact-id|n-id> [...]   # place a fact, a span, or a nomination
shmem share --since/--about        # distill a window into one fact, share it
shmem share --amend <fact-id>      # retract-and-replace, via $EDITOR
shmem share show <fact-id>         # live visibility: memberships + grants
shmem share scan | log | rules | discard
shmem unshare <fact-id> [--from <p>] [--everywhere] [--only]
```

---

## Act 1 — the rules file

```bash
D share rules           # share-rules.yml: milestones/decisions/dead-ends/gotchas, never rules, default-target
```

Every rule carries an explicit `mode: draft`. The full spec (targets,
per-project never rules, resolution order) is in `share rules --help`
and docs/sharing-rules.md.

## Act 2 — scan → nominations

```bash
D share scan            # the ONE nomination verb (hooks spawn it after sessions)
D share                 # pure read: span:/distilled: nominations; footer counts rules
```

The seeded investigation is nominated; the README chore is not. The
evaluator chooses raw, redacted, or narrated per moment, preferring raw. Dedup is overlap-based:
re-scans never duplicate; discarded spans never return.

## Act 3 — share = a membership; grants = the audience

```bash
D share <n-id> --to team-memoriez    # typo → error suggesting --create
D share <n-id>                       # → settings.default-target (auto-created)
sqlite3 …/dan-root/db/facts/shmem.db "SELECT fact_id, project FROM memberships …"
                                     # same fact id — a row, not a copy
D project share team-memories -g dan/demo-team -p r
D share show <fact-id>               # live visibility, computed from memberships
```

Sharing and visibility are separate acts: the share says *where*, the
grant says *who*. Sharing to a grantless project succeeds and says so
out loud. `share show` answers "who can see this fact right now" from
live state — never replayed from history.

## Act 4 — the teammate just has it

```bash
T ask "what did dan figure out about recall latency?"   # auto-pull sweeps granted projects
T share log                                             # the shared history, target shown
T pull --project dan/shmem-perf                         # denied — private projects stay private
```

No pull command: granted projects sync like your own root. Sweeps
cursor on MEMBERSHIP time (sharing an old fact is a new membership) and
fetch only fact bytes the local db lacks; `SHMEM_SWEEP_INTERVAL` tunes
the debounce.

## Act 5 — redaction mints facts

```bash
D add "…uses key AKIA…"                        # the true capture (stays private)
echo 's/AKIA[A-Z0-9]{16}/AWS_KEY_REDACTED/g' >> ~/.shmem/.shmemignore
D share <fact-id>                              # filter hit → a cleaned NEW fact ships
```

`redact`/`substitute` hits mint the cleaned content as a new private
fact and share THAT — every shared fact is byte-identical to a fact in
the author's store. Only `drop` rules block (loudly). `never:` rules
are the LLM-judged layer at nomination time; the filters are the
deterministic backstop at the boundary. A manual single-fact share
bypasses the NL screening (deliberate act) but never the filters.

## Act 6 — auto-share (mode: share)

```bash
D share rules --edit     # flip a rule: mode: share (target: optional — default-target)
# ...new work happens, then:
D share scan             # "shared: … → team-memories" — reported once, under shared:
D share                  # "Auto-shared in the last 7d" (fixed window — an agent can't consume it)
```

Never silent: receipt at scan, status line, log entry, and the next
hook delta announces it in-conversation.

## Act 7 — amend = retract-and-replace

```bash
D share --amend <fact-id>   # unshares it everywhere it lives, $EDITOR opens,
                            # the revision is minted and shared to the same spaces
D share log                 # unshare + share, both attributed
```

No supersedes machinery, no forked history: two plain acts on the
record. (`share <id> --edit` is the same workbench for facts not yet
shared.)

## Act 8 — unshare (confirmed, visible, no residue)

```bash
D unshare <fact-id>          # confirms with the span count (any member id
                             # retracts the whole span; --only for one fact)
D share log                  # the event remains; the content shows "(retracted)"
T ask "anything new?"        # taylor's next read applies the tombstone
```

Events carry ids/counts/actors only — never snippets. The log joins to
the live fact at render time, so retraction leaves no residue in what
the audience can see. Your private ledger keeps the snippets. When a
fact is in several spaces, unshare names them and offers `--from` /
`--everywhere`.

## Act 9 — a co-writable space

```bash
D share --since 20m --about "the flake fix" --to team-wiki --create
D project share team-wiki -g dan/demo-team -p rw             # read + WRITE
T share --since 10m --about "the pager fix" --to dan/team-wiki
D share log --project team-wiki             # one space, two authors, attributed
T share … --to dan/shmem-perf               # DENIED — no grant there
D unshare <taylors-fact> --from team-wiki   # trusted group: anyone with w may retract
```

Two bits are the whole permission model: r reads, rw also writes.
Writes go straight to the owner's root and fail loudly if the server is
unreachable or a concurrent writer got there first — the membership row
either exists or it doesn't, checked under the server's write lock.
Foreign facts are refcounted: retract the last membership that brought a
teammate's fact to a root, and its bytes leave too.

## Act 10 — the grant IS the standing share

```bash
D admin project create pairing
D project share pairing -g dan/demo-team -p r
# a capture into 'pairing' is a share-to-self — one membership row:
sqlite3 …/dan-root/db/facts/shmem.db \
  "SELECT m.project, substr(f.content,1,60) FROM memberships m JOIN facts f ON f.id=m.fact_id WHERE m.project='pairing'"
D share    # status lists it under "Project grants"
```

No raw mode, no stanza, no column: granting read on a project *is* the
standing share — the group sees its fact stream as captured.

## Act 11 — agents

MCP tools mirror the CLI: `scan_shares` (always safe), `distill_facts`
(mints locally, shares nothing; never-rules ride in as strict
omissions), `share_facts` (only after in-chat consent or a share rule;
user edits arrive as `edited_content` — the minted fact is what ships;
nominations carry their rule's pre-aimed target), `unshare_facts`
(whole-span by default; re-share with changes = unshare + share with
edited_content), `discard_nomination`, `share_status`, `share_log`, and
`share_show <fact-id>` (dig into one fact's live visibility) — the whole
loop is MCP-native, no shell needed. Hookless
harnesses still get the pipeline: memory tool results carry a
"[shmem: N nominations pending]" notice and writes trigger a debounced
background scan.

## Act 12 — the dashboard

```bash
D dashboard --port 8719    # http://127.0.0.1:8719/#/sharing
```

Nominations (with the share command to copy), shared facts with their
targets, the space log (titles joined to live facts — retractions show
"(retracted)"), the private audit.

---

## What to react to

1. The memberships model: does "same fact id everywhere, no copies"
   hold up everywhere you poke it (share, sweep, unshare, re-share)?
2. Retract-and-replace as the whole amend story: do you miss
   supersedes anywhere?
3. Content-free events + live-fact joins: is the redaction hole closed
   without making the log useless?
4. Target-scoped `never:` rules: is "protects everything shared INTO
   the project" the right semantics?
5. Trusted-group retraction, loud conflicts, refcounted foreign facts:
   still right?
6. The unshare warning ("still visible in …") instead of cross-root
   cascade: honest enough?

Teardown: `./teardown.sh`

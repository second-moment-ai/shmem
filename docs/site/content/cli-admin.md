# shmem admin

Administrative commands.

**Hosted vs local routing.** When a default remote is configured in `~/.shmem/remotes.json`, every `shmem admin group …` and `shmem admin project …` command transparently routes to the server's authoritative state via the matching MCP tool (`create_group`, `share_project`, etc.) — this machine's own groups and `~/.shmem/projects/` are not touched. Without a configured remote, the same commands run against this machine's own. This is the only correct behavior for a multi-machine team: pre-routing, `shmem admin group create` on a hosted client silently updated only the local file, and the server never saw the group.

## shmem admin status

`shmem status` gives the short version in plain words, and `shmem status -v` the full view below:

```
Setup:   OK · capturing from Claude Code, Codex
Memory:  24,779 memories · since Mar 3
QA LLM:  anthropic (claude-haiku-5-5)
Embeds:  potion/potion-retrieval-32M, default
Account: you@example.com on shmem.secondmoment.ai
         synced 2 min ago
```

```
Project: my-project
Path:    /Users/you/.shmem/projects/my-project
Facts:   247
Sources: llm=98, user=142, tool=7
Last:    2026-02-28 14:30 (5h ago)
Used:    asked or searched in 3 of the last 4 weeks
QA LLM:  anthropic/claude-haiku-5-5 (OK — provider serves this model)
Config:  /Users/you/.shmem/.env

Setup: OK — capturing from Claude Code, Codex
```

The QA line verifies the configured model against the provider's live
catalog — not just that an API key is present. Presence in the catalog
alone isn't enough either: OpenAI keeps retired models in `/v1/models`
with a past `shutdown_date` even though invoking them 404s, so the check
requires the model to be listed *and* not past its retirement date. A
model the provider has retired breaks reads while leaving writes working,
so the summary line reflects it:

```
QA LLM:  openai/gpt-5.3-chat-latest (MODEL NOT AVAILABLE — openai does not serve "gpt-5.3-chat-latest"; reads will fail)

openai rejected model "gpt-5.3-chat-latest": no such model — it does not exist, has been retired, or this API key has no access to it
  fix: SHMEM_QA_MODEL is set to a model openai does not serve — edit SHMEM_QA_MODEL in ~/.shmem/.env, or unset it to use shmem's default (gpt-5.6-terra)
  openai currently serves: gpt-5.6-luna, gpt-5.6-sol, gpt-5.6-terra
  see the full live list: `shmem admin models openai`

Setup: DEGRADED — writes work, reads will fail (QA model unavailable)
```

A model that still works but has a published retirement date is
reported without failing the setup, so there's time to act on it:

```
QA LLM:  openai/gpt-4.1-nano (OK for now — openai retires this model on 2026-10-23 (59 days); pick a replacement before then)

Setup: OK — capturing from Claude Code (hooks and MCP server)
```

| Flag | Description |
|------|-------------|
| `--no-probe` | Skip the live model verification (no network calls) |
| `--json` | Machine-readable probe; adds `qa_model` and `qa_model_status` (`ok` / `expiring` / `dead` / `unverified` / `skipped`) |

## shmem admin embed

Fills the embedding index now: downloads the embedding model if it isn't on
disk (POTION `potion-retrieval-32M`, ~125 MB, once), then embeds every fact
that has no vector.

```
$ shmem admin embed
Downloading the potion/potion-retrieval-32M model (once; ~125 MB)...
Embedded 25712 facts in 1.9s; 25712/25712 facts have vectors (potion/potion-retrieval-32M).
```

You don't need to run it: the model downloads in the background the first
time a recall needs it, and each recall embeds part of the backlog. Run it
after a large import, on a server, or on a machine with
`SHMEM_EMBED_DOWNLOAD=off`. The `Embeds:` line of `shmem admin status` shows
how much of the store is embedded. `SHMEM_EMBED_MODEL=off` turns embeddings
off.

It first finishes the one-time index build, as
[`shmem admin index-build`](#shmem-admin-index-build) does, without asking.

## shmem admin index-build

Runs, now, the one-time index build for facts stored before a version
that added an index: session tracking (which facts belong to which agent
session) and the ranking index (each fact's identifiers and word counts,
which `ask`'s reranker and identifier links read; see
[How it works](how-it-works.md)).

You don't need to run it. shmem builds these in the background on its
own: the first write after an upgrade starts a detached process that
indexes the old facts and exits, so no command or hook waits on it.
`shmem install` and `shmem upgrade` start it too, and a long-running
`shmem-mcp` (stdio or HTTP) builds the stores it holds in place, one at
a time (`SHMEM_RANK_BUILDS` on a server). Until it is done, `ask` ranks
with what is indexed so far. Run this command to have it done now, in
the foreground, with a progress line. Run as another user (`sudo shmem
upgrade`), install and upgrade skip the build and print the command to
run as the store's owner.

It first prints an estimate, timed on your store: about 2 to 3 minutes per
million facts. On a terminal it then builds, however long the estimate.
Without one (an agent, a script), a build estimated at a minute or more is
started in the background instead, and the command says so; `--yes`
builds in the foreground anyway. Ctrl-C stops a build after its current
batch and leaves the rest to the background.

`--never` keeps the old facts out of the ranking index for good: new
facts are still indexed as they arrive, install and upgrade don't start
the ranking build (they print one line saying how to run it), and `ask`
ranks with what is indexed. Running this command without it still builds,
and ends that. With `SHMEM_QA_RERANK=off` and `SHMEM_QA_IDENT_LINKS=off`
nothing reads the ranking index: the background leaves the old facts the
same way, and turning either back on takes effect at once. Neither holds
back session tracking: the background still finishes it for the old
facts, and install and upgrade start it.

```
$ shmem admin index-build
Timing the one-time index build on this store...
This store has a one-time index build left (980,000 facts to scan for session tracking, 975,000 facts to index for ranking): about 3 minutes.
Building now. While it runs, agents' hooks may be slow to save memories. Ctrl-C stops it; the background does the rest.
  session tracking: 980,000 of 980,000 facts
  ranking index: 975,000 of 975,000 facts
✓ Index build done in 2m48s.
```

While it runs, agents' hooks may be slow to save memories: the build
writes up to 25,000 facts at a time, a few seconds each, pausing between
batches so waiting writes get in (the background build keeps its batches
to about a second). Stopping it keeps what it did. When it finishes it
shrinks the store's write-ahead log back to nothing, unless another
process is using the store at that moment.

| Flag | Description |
|------|-------------|
| `--yes` | Build in the foreground even without a terminal |
| `--never` | Keep the old facts out of the background ranking build (session tracking still finishes) |

## shmem admin models

Lists the models a provider serves right now, marking the one shmem is
configured to use. Run this when a model string needs replacing — the
provider's own catalog is the authority, so there's nothing to guess at.

```
$ shmem admin models openai
openai lists 124 models:
  gpt-5.6-sol
  gpt-5.6-terra  <- shmem is configured to use this
  gpt-5.6-luna
  gpt-4.1-nano  <- retires 2026-10-23
  gpt-5.3-chat-latest  <- RETIRED 2026-08-10 — not invokable
  ...
```

Retirement state is part of the listing, not a footnote: OpenAI keeps
retired models in its catalog, so an unannotated list would show a dead
model as if it were a valid choice. When the configured model is retired
or scheduled for retirement, that's called out explicitly at the end.

With no argument it uses the configured QA provider. `--json` emits the
list (with `shutdown_date` and `retired` per entry) for scripting.
Bedrock is not listable here — its catalog needs separate AWS
permissions.

## shmem admin project

| Subcommand | Description |
|------------|-------------|
| `list` | List all projects with fact counts. Signed in, it compares this machine with your account: each project's memories here and on the account, and which are on this machine only, local-only, or only on your other machines |
| `create <name>` | Create a new project (optional `-d` description) |
| `info <name>` | Show project path, fact count, and sharing info |
| `delete <name>` | Delete a project and its facts; each fact is deleted as `shmem delete` would, so shared facts are retracted first (requires confirmation or `-y`) |
| `share <project>` | Share a project with a group (`-g group -p r\|rw`) |
| `unshare <project>` | Remove group access from a project; its readers drop their copies on their next sync |
| `shared` | List projects shared with you via your groups |
| `unsync <name>` | Take a project off your account and keep it on this machine only (requires typing the name, or `-y`) |
| `sync <name>` | Sync a local-only project: upload its memory here to your account, and sync it from now on. Projects you didn't pick at your first sign-in are local-only too |

**Unsyncing a project** makes its memory local to this machine again. On your account, memories only in the project are deleted, and your other machines drop their copies on their next sync. Memories also in another project stay on the account in that one and just leave this one. This machine keeps all of it, marked local-only:
- it stays searchable here;
- new memory saved in the project doesn't sync;
- `shmem push --all` leaves it out unless you name it with `--project`.

A shared project is unshared first, once you confirm; its members lose access. `default` names memory in no project. The mark is this machine's alone: another machine that later saves memory in the project still syncs that. `shmem admin project sync <name>` undoes it.

## shmem admin group

Manage groups for project sharing. Groups use `owner/name` namespacing (e.g. `alice/team-a`); a group you own can be named without the owner. Requires `SHMEM_CALLER_USER` to be set.

| Subcommand | Description |
|------------|-------------|
| `create <name>` | Create a new group (created as `<your-user>/name`) |
| `delete <[owner/]name>` | Delete a group you own |
| `invite <[owner/]name> <user>` | Invite a user |
| `accept <owner/name>` | Accept a pending invitation |
| `list` | List groups you own, belong to, and pending invitations |
| `members <[owner/]name>` | Show members of a group |

## shmem admin migrate

Brings what an older version of shmem left on disk into the database,
now. You don't need to run it: every shmem command does the same work
when it first opens your memory, and `shmem upgrade` runs it for you.

```bash
shmem admin migrate            # migrate this machine's memory
shmem admin migrate --revert   # hand it back to the older version
```

Older versions kept the share log, staged nominations, your share rules,
project list and grants in separate files under `~/.shmem`. This version
keeps them in the database that holds your memory,
`~/.shmem/db/facts/shmem.db`.

What belongs to one machine alone stays in the files it has always been
in: the queue of unsent writes (`pending/queue.db`), sync state
(`.sync/`), and the small records of what this machine has seen or set
up. Groups stay in `groups.json`, which on a server holds every
account's groups. `.env` and `.shmemignore` stay files you edit. The files a migration
replaces are kept in `~/.shmem/legacy/`; once migrated, a file put back
in its old place is ignored.

**Going back.** A migrated store is refused by older versions of shmem,
which say to upgrade. `--revert` undoes the migration: it writes
everything back to the files older versions read and hands the database
back to them. Install the older version afterwards. Until you do, this
version refuses the database rather than migrate it again; running
`shmem admin migrate`, or upgrading to a newer version, brings it
forward again. Nothing written since the migration is lost either way.

**Servers.** `--all` does every account of a server (those under
`users/`, and any whose `keys.json` entry or sign-in names a root of its
own) and the root itself, when it has memory of its own, and lists any
account that failed. `shmem-mcp migrate` is the same sweep in the server binary.
Run it as the user the server runs as; it refuses anyone else, whose
files the server could not open. `SHMEM_ROOT` decides which root is
swept; `--root` applies only when it is unset, and a `--root` that names
another directory is refused. Accounts also migrate when they are
first used, so the sweep only finishes the rest. Stop the server before
`--revert --all`.

**`SHMEM_DB_PATH`.** The variable moves the facts only. The share log,
staging, and your settings stay in the database of your shmem directory
(`db/facts/shmem.db`), so they are not written into the database the
variable names.

## shmem admin migrate-owner-identity

Repoint `owner_user` at your account identity on facts written before that
account was known. Rewrites `owner_user` only — authorship (`caller_user`,
including its device suffix) is left untouched.

Only **locally-authored** facts are eligible. Facts replicated into your store
from other accounts (swept or pulled from shared projects) keep their real
owner and are reported as skipped.

| Flag | Description | Default |
|------|-------------|---------|
| `--to NAME` | Account identity to set as owner | Discovered via `whoami` |
| `--from NAME` | Only rewrite facts with this owner | Every owner that isn't `--to` |
| `--execute` | Actually rewrite (otherwise dry-run) | `false` |

```bash
shmem admin migrate-owner-identity                      # dry-run, target from the server
shmem admin migrate-owner-identity --to alice --execute
```

## shmem admin telemetry

Turn anonymous usage reporting on or off. It is **off by default**. See [Telemetry](../environment/#telemetry) for what is sent once it is on.

| Subcommand | Description |
|------------|-------------|
| *(none)* | Show the current state of both usage reporting and the update check |
| `on` | Turn usage reporting on (writes `on` to `~/.shmem/telemetry`) |
| `off` | Turn it off, and silence the daily update check with it |

You can also set `SHMEM_TELEMETRY=on` or `SHMEM_TELEMETRY=off` in your environment.

# AGENTS.md

This repo's canonical agent guide is [CLAUDE.md](CLAUDE.md). It's named after
Claude Code's convention but the content is agent-neutral and applies equally
to Codex CLI, Gemini CLI, and Cowork sessions working on the shmem codebase
itself.

OpenAI Codex looks for `AGENTS.md` at the project root and walks up from
there; this file exists so Codex sessions on the shmem repo find the
canonical guidance without duplicating it. When updating contributor or
workflow rules, edit `CLAUDE.md`.

(For end users: a fresh `shmem init --for codex-cli` in *your own* project
writes a separate `./AGENTS.md` with shmem-usage memory rules. That's a
different file with a different purpose — your project's read-loop primer,
not this repo's contributor guide.)

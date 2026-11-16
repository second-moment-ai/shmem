import type { Plugin as V1Plugin } from "@opencode-ai/plugin"
import type { Plugin as V2 } from "@opencode/plugin"
import { spawnSync } from "child_process"
import { appendFileSync, mkdirSync, renameSync, statSync } from "fs"
import { homedir } from "os"
import { join } from "path"

// One module serves both plugin APIs. OpenCode 2.x loads `id` and `setup`;
// OpenCode 1.x calls `server`. The plugin packages are imported for types
// only, so neither is needed at runtime.

const ID = "shmem-opencode"
const RESUBSCRIBE_MS = 1_000

// shmemRoot is the data root `shmem install` wrote into shmem's MCP entry
// when it was a custom one: `--root DIR` in its command, or, from older
// installs, SHMEM_ROOT in its environment. OpenCode runs this plugin with
// its own environment, which lacks a SHMEM_ROOT set only for install, so
// the hooks take the root from the config instead. It is passed as an
// environment variable rather than `--root`, which older shmem binaries
// reject.
let shmemRoot: string | undefined

type MCPEntry = { type?: string; command?: string[]; environment?: Record<string, string> }

function rootFrom(entry: MCPEntry | undefined) {
  if (entry?.type === "local") {
    shmemRoot = rootArg(entry.command ?? []) || entry.environment?.SHMEM_ROOT || undefined
  }
}

// rootArg is the value of --root (or --root=) in an MCP command line.
function rootArg(command: string[]): string | undefined {
  for (let i = 1; i < command.length; i++) {
    const a = command[i]
    if (a === "--") return undefined
    if (a.startsWith("--root=")) return a.slice("--root=".length)
    if (a === "--root" && i + 1 < command.length) return command[i + 1]
  }
  return undefined
}

// AGENT labels what this plugin captures. Claude Code and Codex hooks pass
// --caller-agent; it is set in the environment here instead, which every
// shmem binary reads, and which OpenCode's own environment would otherwise
// leave to detection: "cli" from a shell, "claude-code" inside Claude Code.
const AGENT = "opencode"

function hookEnv(): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = { ...process.env, SHMEM_CALLER_AGENT: AGENT }
  if (shmemRoot && !process.env.SHMEM_ROOT) env.SHMEM_ROOT = shmemRoot
  return env
}

// recordFailure appends a capture failure to hook-errors.log in the shmem
// root, which `shmem admin status` reports. It is the one channel both
// plugin APIs have: OpenCode 2.x shows plugins' output nowhere and has no
// log call, and a hook that throws blocks the prompt. Written with fs, not
// shmem, so it works when the binary is what's missing.
const ERRORS_FILE = "hook-errors.log"
const ERRORS_MAX_BYTES = 256 * 1024

function recordFailure(message: string): void {
  try {
    // The same precedence as hookEnv, so the log lands in the root the
    // hooks write to and status reads: the environment's, then install's.
    const root = process.env.SHMEM_ROOT || shmemRoot || join(homedir(), ".shmem")
    const path = join(root, ERRORS_FILE)
    // Private, as SECURITY.md has shmem's data: directories 0700, files 0600.
    mkdirSync(root, { recursive: true, mode: 0o700 })
    try {
      if (statSync(path).size > ERRORS_MAX_BYTES) renameSync(path, `${path}.1`)
    } catch {
      // no file yet
    }
    appendFileSync(path, `${new Date().toISOString()}\t${AGENT}\t${message.replace(/\s+/g, " ")}\n`, { mode: 0o600 })
  } catch {
    // nowhere left to report to
  }
}

// report surfaces a capture failure. Failures never interrupt OpenCode, but
// they must not vanish either: a capture that stops working otherwise looks
// exactly like one that works. The 1.x server adds OpenCode's log and a toast.
let report = (message: string): void => {
  recordFailure(message)
  console.error(`${ID}: ${message}`)
}

// SKIPPED starts the line shmem hook prints when it drops a capture it was
// given (cli/hook.go).
const SKIPPED = "shmem: warning [hook]:"

function shmemHook(subcommand: string, payload: Record<string, unknown>): void {
  const what = `shmem hook ${subcommand}`
  try {
    const run = spawnSync("shmem", ["hook", subcommand], {
      input: JSON.stringify(payload),
      timeout: 10_000,
      stdio: ["pipe", "ignore", "pipe"],
      encoding: "utf8",
      env: hookEnv(),
    })
    const stderr = (run.stderr ?? "").trim()
    if (run.error) report(`${what} failed: ${run.error.message}`)
    else if (run.status !== 0) report(`${what} exited ${run.status ?? run.signal}${stderr ? `: ${stderr}` : ""}`)
    else {
      // shmem hook exits 0 even when it skips a capture, and says why on
      // stderr. Other stderr on success is ordinary notices (a new release,
      // a first-run message), not failures.
      for (const line of stderr.split("\n")) {
        if (line.startsWith(SKIPPED)) report(`${what}: ${line}`)
      }
    }
  } catch (err) {
    report(`${what} failed: ${err instanceof Error ? err.message : String(err)}`)
  }
}

function userMessage(text: string, cwd: string) {
  if (text.length >= 10) shmemHook("user-message", { prompt: text, cwd })
}

function response(text: string, cwd: string) {
  if (text.length >= 20) shmemHook("response", { last_assistant_message: text, cwd })
}

// TOOLS maps OpenCode's tool names (1.x and 2.x) onto the Claude Code names
// `shmem hook tool-use` formats, so a tool fact reads the same from any
// agent, and its input keys onto Claude Code's.
const TOOLS: Record<string, string> = {
  read: "Read",
  edit: "Edit",
  write: "Write",
  bash: "Bash",
  shell: "Bash",
  grep: "Grep",
  glob: "Glob",
  webfetch: "WebFetch",
  websearch: "WebSearch",
  task: "Agent",
  subagent: "Agent",
}

function toolInput(args: Record<string, unknown>): Record<string, unknown> {
  const out: Record<string, unknown> = { ...args }
  const path = args.filePath ?? args.path
  if (path !== undefined) out.file_path = path
  return out
}

// toolUse captures one finished tool call. shmem's own MCP tools are left
// out, as `shmem hook` leaves out shmem's own CLI calls.
function toolUse(
  tool: string,
  args: Record<string, unknown> | undefined,
  output: string,
  callID: string,
  sessionID: string,
  cwd: string,
) {
  if (/shmem/i.test(tool)) return
  shmemHook("tool-use", {
    tool_name: TOOLS[tool] ?? tool,
    tool_input: toolInput(args ?? {}),
    tool_response: output,
    tool_use_id: callID,
    session_id: sessionID,
    cwd,
  })
}

// OpenCode 2.x.
async function setup(ctx: V2.Context): Promise<V2.Cleanup> {
  const cwd = ctx.location.directory
  await ctx.mcp.transform((mcp) => rootFrom(mcp.get("shmem")))
  await ctx.session.hook("prompt", (input) => userMessage(input.prompt.text, cwd))

  // A reply's text arrives whole in session.text.ended, the 2.x counterpart
  // of 1.x's experimental.text.complete. A tool call arrives in three
  // events with one id: its name, then its input, then its result.
  // The stream can error or end while OpenCode keeps running; subscribe again
  // after a pause, so replies don't stop being captured until a restart.
  // Only cleanup (the abort) ends it. Errors never reach OpenCode.
  const controller = new AbortController()
  const { signal } = controller
  const calls = new Map<string, { name?: string; input?: Record<string, unknown> }>()
  const types = [
    "session.text.ended",
    "session.tool.input.started",
    "session.tool.called",
    "session.tool.success",
    "session.tool.failed",
  ] as const
  void (async () => {
    while (!signal.aborted) {
      try {
        for await (const event of ctx.event.subscribe({ types: [...types], signal })) {
          switch (event.type) {
            case "session.text.ended":
              response(event.data.text, cwd)
              break
            case "session.tool.input.started":
              calls.set(event.data.id, { name: event.data.name })
              break
            case "session.tool.called":
              calls.set(event.data.id, { ...calls.get(event.data.id), input: { ...event.data.input } })
              break
            case "session.tool.success": {
              const call = calls.get(event.data.id)
              calls.delete(event.data.id)
              if (!call?.name) break
              const output = event.data.content
                .map((c) => (c.type === "text" ? c.text : `[${c.type}: ${c.name ?? c.uri}]`))
                .join("\n")
              toolUse(call.name, call.input, output, event.data.id, event.data.sessionID, cwd)
              break
            }
            case "session.tool.failed":
              // Claude Code's PostToolUse fires on success only.
              calls.delete(event.data.id)
              break
          }
        }
      } catch {
        // fall through to resubscribe
      }
      if (!signal.aborted) await new Promise((resolve) => setTimeout(resolve, RESUBSCRIBE_MS))
    }
  })()
  return () => controller.abort()
}

// OpenCode 1.x.
const server: V1Plugin = async ({ directory, client }) => {
  let toasted = false
  report = (message) => {
    recordFailure(message)
    console.error(`${ID}: ${message}`)
    void client.app.log({ body: { service: ID, level: "warn", message } }).catch(() => {})
    // One toast per OpenCode run: enough to be noticed, not one per turn.
    if (!toasted) {
      toasted = true
      void client.tui
        .showToast({ body: { title: "shmem", message: `Memory capture failed: ${message}`, variant: "warning" } })
        .catch(() => {})
    }
  }
  return hooksV1(directory)
}

const hooksV1 = (directory: string): Awaited<ReturnType<V1Plugin>> => ({
  config: async (config) => rootFrom(config.mcp?.shmem),

  "chat.message": async (_input, output) => {
    const text = output.parts
      .filter((p): p is Extract<typeof p, { type: "text" }> => p.type === "text")
      .map((p) => p.text)
      .join("")
    userMessage(text, directory)
  },

  "experimental.text.complete": async (_input, output) => {
    response(output.text, directory)
  },

  "tool.execute.after": async (input, output) => {
    toolUse(input.tool, input.args, output.output, input.callID, input.sessionID, directory)
  },
})

export default {
  id: ID,
  setup,
  server,
} satisfies V2.Plugin & { server: V1Plugin }

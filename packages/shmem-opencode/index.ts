import type { Plugin as V1Plugin } from "@opencode-ai/plugin"
import type { Plugin as V2 } from "@opencode/plugin"
import { execFileSync } from "child_process"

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

function shmemHook(subcommand: string, payload: Record<string, string>): void {
  try {
    execFileSync("shmem", ["hook", subcommand], {
      input: JSON.stringify(payload),
      timeout: 10_000,
      stdio: ["pipe", "ignore", "ignore"],
      env: hookEnv(),
    })
  } catch {
    // hook failures must not surface to the user
  }
}

function userMessage(text: string, cwd: string) {
  if (text.length >= 10) shmemHook("user-message", { prompt: text, cwd })
}

function response(text: string, cwd: string) {
  if (text.length >= 20) shmemHook("response", { last_assistant_message: text, cwd })
}

// OpenCode 2.x.
async function setup(ctx: V2.Context): Promise<V2.Cleanup> {
  const cwd = ctx.location.directory
  await ctx.mcp.transform((mcp) => rootFrom(mcp.get("shmem")))
  await ctx.session.hook("prompt", (input) => userMessage(input.prompt.text, cwd))

  // A reply's text arrives whole in session.text.ended, the 2.x counterpart
  // of 1.x's experimental.text.complete.
  // The stream can error or end while OpenCode keeps running; subscribe again
  // after a pause, so replies don't stop being captured until a restart.
  // Only cleanup (the abort) ends it. Errors never reach OpenCode.
  const controller = new AbortController()
  const { signal } = controller
  void (async () => {
    while (!signal.aborted) {
      try {
        for await (const event of ctx.event.subscribe({ types: ["session.text.ended"], signal })) {
          if (event.type === "session.text.ended") response(event.data.text, cwd)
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
const server: V1Plugin = async ({ directory }) => ({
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
})

export default {
  id: ID,
  setup,
  server,
} satisfies V2.Plugin & { server: V1Plugin }

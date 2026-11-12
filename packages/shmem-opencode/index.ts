import type { Plugin, PluginModule } from "@opencode-ai/plugin"
import { execFileSync } from "child_process"

// shmemRoot is the data root `shmem install` wrote into shmem's MCP entry
// when it was a custom one. OpenCode runs this plugin with its own
// environment, which lacks a SHMEM_ROOT set only for install, so the hooks
// take the root from the config instead. It is passed as an environment
// variable rather than `--root`, which older shmem binaries reject.
let shmemRoot: string | undefined

function shmemHook(subcommand: string, payload: Record<string, string>): void {
  try {
    execFileSync("shmem", ["hook", subcommand], {
      input: JSON.stringify(payload),
      timeout: 10_000,
      stdio: ["pipe", "ignore", "ignore"],
      env: shmemRoot && !process.env.SHMEM_ROOT ? { ...process.env, SHMEM_ROOT: shmemRoot } : undefined,
    })
  } catch {
    // hook failures must not surface to the user
  }
}

const plugin: Plugin = async ({ directory }) => ({
  config: async (config) => {
    const entry = config.mcp?.shmem
    if (entry?.type === "local") {
      shmemRoot = entry.environment?.SHMEM_ROOT || undefined
    }
  },

  "chat.message": async (_input, output) => {
    const text = output.parts
      .filter((p): p is Extract<typeof p, { type: "text" }> => p.type === "text")
      .map((p) => p.text)
      .join("")
    if (text.length >= 10) {
      shmemHook("user-message", { prompt: text, cwd: directory })
    }
  },

  "experimental.text.complete": async (_input, output) => {
    if (output.text.length >= 20) {
      shmemHook("response", { last_assistant_message: output.text, cwd: directory })
    }
  },
})

export default {
  server: plugin,
} satisfies PluginModule

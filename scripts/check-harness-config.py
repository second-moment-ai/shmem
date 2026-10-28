#!/usr/bin/env python3
"""Check that each agent harness's config gives the same MCP servers and sandbox.

Claude Code reads .mcp.json and .claude/settings.json; Codex reads
.codex/config.toml. The formats differ, so the settings are written twice,
and this check fails when the copies disagree. See docs/agents.md.

Usage: check-harness-config.py [REPO_ROOT]   (default: the current directory)
"""

import json
import sys
import tomllib
from pathlib import Path

# Set per harness, so it legitimately differs between the copies.
PER_HARNESS_ENV = {"SHMEM_CALLER_AGENT"}


def load_json(path):
    return json.loads(path.read_text()) if path.exists() else {}


def main():
    root = Path(sys.argv[1] if len(sys.argv) > 1 else ".")
    codex_path = root / ".codex" / "config.toml"
    if not codex_path.exists():
        print("no .codex/config.toml; nothing to compare")
        return 0

    claude = load_json(root / ".claude" / "settings.json")
    mcp = load_json(root / ".mcp.json").get("mcpServers", {})
    codex = tomllib.loads(codex_path.read_text())

    profile_name = codex.get("default_permissions")
    profile = codex.get("permissions", {}).get(profile_name, {}) if profile_name else {}
    sandbox = claude.get("sandbox", {})
    errors = []

    def same(what, claude_side, codex_side):
        claude_side, codex_side = set(claude_side), set(codex_side)
        for item in sorted(claude_side - codex_side):
            errors.append(f"{what}: {item!r} is in the Claude Code config but not the Codex one")
        for item in sorted(codex_side - claude_side):
            errors.append(f"{what}: {item!r} is in the Codex config but not the Claude Code one")

    if sandbox.get("enabled"):
        if not profile:
            errors.append("Claude Code's sandbox is on, but .codex/config.toml sets no default_permissions profile")
        network = profile.get("network", {})
        same(
            "network allowlist",
            sandbox.get("network", {}).get("allowedDomains", []),
            [d for d, v in network.get("domains", {}).items() if v == "allow"],
        )
        if bool(sandbox.get("network", {}).get("allowLocalBinding")) != bool(network.get("allow_local_binding")):
            errors.append("localhost binding: allowLocalBinding and allow_local_binding disagree")
        same(
            "writable paths",
            sandbox.get("filesystem", {}).get("allowWrite", []),
            [p for p, v in profile.get("filesystem", {}).items() if v == "write" and not p.startswith(":")],
        )
        # Lists can agree while enforcement is off; check the switches too.
        if codex.get("features", {}).get("network_proxy") is not True:
            errors.append("Codex network allowlist is not enforced: set features.network_proxy = true")
        if network.get("enabled") is not True:
            errors.append(f"Codex profile {profile_name}: network.enabled must be true")
        git = profile.get("filesystem", {}).get(":workspace_roots", {})
        if git.get(".git") == "write":
            for protected in (".git/config", ".git/hooks"):
                if git.get(protected) != "read":
                    errors.append(
                        f"Codex profile {profile_name}: {protected} must stay read-only when .git is "
                        "writable; either could make git run code outside the sandbox"
                    )
        same(
            "extra workspace directories",
            claude.get("permissions", {}).get("additionalDirectories", []),
            [p for p, on in profile.get("workspace_roots", {}).items() if on],
        )

    codex_mcp = codex.get("mcp_servers", {})
    same("MCP servers", mcp, codex_mcp)
    for name in sorted(set(mcp) & set(codex_mcp)):
        a, b = mcp[name], codex_mcp[name]
        for key in ("command", "args", "url"):
            if a.get(key) != b.get(key):
                errors.append(f"MCP server {name}: {key} differs ({a.get(key)!r} vs {b.get(key)!r})")
        env_a = {k: v for k, v in a.get("env", {}).items() if k not in PER_HARNESS_ENV}
        env_b = {k: v for k, v in b.get("env", {}).items() if k not in PER_HARNESS_ENV}
        if env_a != env_b:
            errors.append(f"MCP server {name}: env differs ({env_a} vs {env_b})")

    for e in errors:
        print(f"::error::{e}")
    if errors:
        print("Update .claude/settings.json, .mcp.json and .codex/config.toml together (docs/agents.md).")
        return 1
    print("harness configs agree")
    return 0


if __name__ == "__main__":
    sys.exit(main())

"""Deterministic masker for router input text.

Replaces the entity-like spans of a question with typed placeholders so a
static embedding sees the shape of the question rather than its names:

    <URL> <PATH> <ID> <PROJECT-ID> <SYMBOL> <TIME> <PROJECT> <PERSON> <NUM>

Regexes and cheap heuristics only. Person names are not attempted beyond
"@handle" and "the user / the owner / the author"; first-person words
(I, my, me, we, us, our) are kept as written. Product names are recognised
only from a short list of widely known public tools and services, plus model
names with a version ("Haiku 4.5").

    mask(text) -> (masked_text, spans)   spans: [(start, end, placeholder)]

Used by designs.py; importable on its own.
"""
import re

MONTHS = (r"(?:January|February|March|April|May|June|July|August|September|October|November|December|"
          r"Jan|Feb|Mar|Apr|Jun|Jul|Aug|Sept?|Oct|Nov|Dec)\.?")
WEEKDAYS = r"(?:Mon|Tues?|Wed(?:nes)?|Thu(?:rs)?|Fri|Sat(?:ur)?|Sun)(?:day)?s?"
NUMWORD = r"(?:a|one|two|three|four|five|six|seven|eight|nine|ten|few|several|couple of|\d+)"
UNIT = r"(?:minutes?|hours?|days?|weeks?|months?|years?|weekends?)"

# Widely known public products and services (not names from any private data).
PRODUCTS = [
    "GitHub Actions", "GitHub", "GitLab", "Claude Code", "Claude Desktop", "claude.ai", "Claude",
    "Anthropic", "OpenAI", "ChatGPT", "Google Cloud", "Vertex AI", "Vertex", "BigQuery", "GCP", "gcloud",
    "AWS", "Route53", "Route 53", "CloudFormation", "CloudWatch", "Azure", "Slack", "Notion", "Linear",
    "Stripe", "WorkOS", "AuthKit", "Auth0", "Dependabot", "Caddy", "nginx", "Docker", "Kubernetes",
    "Ollama", "OpenRouter", "Letta", "mem0", "Zep", "LangSmith", "LangChain", "Hugging Face", "HuggingFace",
    "LongMemEval", "LoCoMo", "BEAM", "SQLite", "sqlite", "Postgres", "PostgreSQL", "Redis", "Vite", "vite",
    "Segment", "Cowork", "opencode", "Codex", "Cursor", "Gemini", "Evidence.dev", "Vercel", "Cloudflare",
]
MODEL = (r"\b(?:Claude |GPT-?|gpt-?)?(?:Haiku|Sonnet|Opus|GPT|GLM|Gemini|Llama|Qwen|Kimi|Mistral|DeepSeek)"
         r"[- ]?\d+(?:\.\d+)?(?: ?(?:flash|Flash|mini|pro|Pro|turbo|K\d+))?\b")
# Short codes that are generic technical words, not plan codes.
# Mixed-case words that are ordinary technical vocabulary, not code symbols.
GENERIC_CAMEL = {"macOS", "iOS", "iPhone", "iPad", "OAuth", "JavaScript", "TypeScript", "PyTorch", "NumPy", "SciPy",
                 "YouTube", "LinkedIn", "PowerPoint", "DevOps", "FastAPI", "GraphQL", "WebSocket", "PhD", "McDonald",
                 "eBay", "iCloud", "OpenAPI", "MongoDB", "MySQL", "DynamoDB", "JupyterLab", "LaTeX", "WiFi"}
GENERIC_CODES = {"ec2", "s3", "x86", "x64", "arm64", "amd64", "md5", "sha1", "sha256", "utf8", "utf16", "h1", "h2",
                 "mp3", "mp4", "v1", "ipv4", "ipv6", "k8s", "i18n", "p50", "p90", "p95", "p99", "2fa", "oauth2",
                 "l1", "l2", "b2b", "b2c", "a11y", "e2e", "gpt4", "gpt5", "3d", "2d", "1st", "2nd", "3rd"}
FILE_EXT = r"(?:py|go|md|json|jsonl|npz|npy|config|env|gz|csv|tsv|txt|ya?ml|toml|sh|js|ts|tsx|html|css|sql|db|log|ipynb|pdf|png|svg|lock|mod|sum|cfg|ini)"

RULES = [
    # URLs and bare domains
    ("URL", r"\bhttps?://[^\s)>\]\"']+"),
    ("URL", r"\b(?:[a-z0-9-]+\.)+(?:ai|com|io|org|net|dev|app|co|example)(?:/[^\s)>\]\"',;]*)?(?![\w.])"),
    # paths: something/with/slashes, file.ext, dotfiles, /root-relative
    ("PATH", r"(?<![\w<])(?:~|\.{1,2})?/(?:[\w.*<>-]+/)*[\w.*<>-]*[\w*>](?![\w/])"),
    ("PATH", r"(?<![\w<])(?:[\w.*<>-]+/){2,}[\w.*<>-]*[\w*>](?![\w/])"),
    ("PATH", r"(?<![\w<])(?=[^\s/]*[_.*<\d])[\w.*<>-]+/[\w.*<>-]*[\w*>](?![\w/])|(?<![\w<])[\w.*<>-]+/(?=[^\s/]*[_.*<\d])[\w.*<>-]*[\w*>](?![\w/])"),
    ("PATH", r"(?<![\w/])/[a-z][\w-]*(?=[\s,.;:)?!]|$)"),
    ("PATH", r"\b[\w*-]+(?:\.[\w-]+)*\." + FILE_EXT + r"\b"),
    ("PATH", r"(?<![\w.])\.[a-z][\w-]{3,}\b"),
    # opaque references
    ("ID", r"\b[\w-]*#\d+\b|(?<![\w#])#\d+\b"),
    ("ID", r"\bv?\d+\.\d+\.\d+(?:[-+][\w.]+)?\b"),
    ("ID", r"\bv\d+\.\d+\b"),
    ("ID", r"\b[A-Z]-\d{6,8}-[A-Z0-9]+\b"),
    ("ID", r"\b(?=[0-9a-f]*\d)(?=[0-9a-f]*[a-f])[0-9a-f]{7,40}\b"),
    ("ID", r"\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b"),
    ("ID", r"\bi-[0-9a-f]{8,17}\b"),
    ("ID", r"\b\d{9,}\b"),
    ("ID", r"\b(?:PRs?|prs?|[Ii]ssues?|[Ii]tems?|[Qq]uestions?|[Tt]ickets?|[Dd]ecisions?|[Bb]ox|[Ii]nstance) #?(?P<x>\d+)\b"),
    # code symbols
    ("SYMBOL", r"(?<![\w-])--[a-z][\w-]*\b|(?<![\w-])-[a-zA-Z]\b(?=[\s,.;:)?!]|$)"),
    ("SYMBOL", r"`[^`\s][^`]*`"),
    ("SYMBOL", r"\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b"),
    ("SYMBOL", r"\b[A-Za-z][\w]*_[\w]+\b"),
    ("SYMBOL", r"\b[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)+(?:\(\))?(?=[\s,;:)?!]|\.?$|\.\s)"),
    ("SYMBOL", r"\b\w+\(\)"),
    # model names and well-known products
    ("PROJECT", MODEL),
    ("PROJECT", r"(?<![\w-])(?:" + "|".join(re.escape(p) for p in sorted(PRODUCTS, key=len, reverse=True)) + r")(?![\w-])"),
    ("PROJECT", r"\bshmem(?:-[a-z]+)*\b"),
    ("PROJECT", r"\b(?:Task|Phase|Tranche|Track|Stage|Part|Workstream|Milestone)s? (?:[A-Z]|\([a-z]\))(?=\W|$)"),
    # CamelCase identifiers (after the product list, so known products stay PROJECT)
    ("SYMBOL", r"\b[A-Z]+[a-z0-9]+(?:[A-Z]+[a-z0-9]*)+\b"),
    ("SYMBOL", r"\b[a-z]+(?:[A-Z]+[a-z0-9]*)+\b"),
    # short plan codes: letters + digits (AR3, S8, ar5b, E0), and lone capitals after a plan noun
    ("PROJECT-ID", r"\b[A-Za-z]{1,3}\d{1,3}[a-z]?(?:\.[A-Z0-9])?\b"),
    ("PROJECT-ID", r"\b(?:arms?|variants?|options?|stages?|track|config|set|runs?|batch|condition|cell|branch|split|[Bb]ox) (?P<x>[A-Z]\d?)(?![\w-])"),
    # time phrases
    ("TIME", r"\b\d{4}-\d{2}-\d{2}(?:[ T]\d{1,2}:\d{2})?\b"),
    ("TIME", r"\b(?:" + WEEKDAYS + r",? )?" + MONTHS + r" \d{1,2}(?:st|nd|rd|th)?(?:,? \d{4})?\b"),
    ("TIME", r"\b\d{1,2}(?:st|nd|rd|th)? (?:of )?" + MONTHS + r"(?:,? \d{4})?\b"),
    ("TIME", r"\b(?:early|mid|late|early-mid)?-?" + MONTHS + r"(?:/" + MONTHS + r")?(?: \d{4})?\b"),
    ("TIME", r"\b\d{1,2}(?::\d{2})?(?: ?[ap]\.?m\.?)?\s?[-–]\s?\d{1,2}(?::\d{2})(?: ?[ap]\.?m\.?)?\b"),
    ("TIME", r"\b\d{1,2}(?::\d{2})? ?(?:am|pm|AM|PM)\b|\b\d{1,2}:\d{2}\b"),
    ("TIME", r"\b(?:in |during |over )?(?:the )?(?:last|past|previous|next|coming) (?:" + NUMWORD + r" )?" + UNIT + r"\b"),
    ("TIME", r"\b(?:last|this|next|past) (?:week|month|year|weekend|morning|afternoon|evening|night|time|quarter|sprint)\b"),
    ("TIME", r"\b" + NUMWORD + r" " + UNIT + r" ago\b|\b" + UNIT + r" ago\b"),
    ("TIME", r"\b(?:since |on |last |this |next )?" + WEEKDAYS + r"(?: (?:morning|afternoon|evening|night))?\b"),
    ("TIME", r"\b(?:yesterday|today|tonight|tomorrow|recently|lately|right now|nowadays|earlier today|this morning)\b"),
    ("TIME", r"\bin (?:19|20)\d\d\b"),
    # people: handles and role phrases only
    ("PERSON", r"(?<![\w.])@[A-Za-z][\w.-]*\b"),
    ("PERSON", r"\bthe (?:user|owner|author)\b"),
    # leftover numbers and measures
    ("NUM", r"(?<![\w.<])\d{1,3}(?:,\d{3})+(?:\.\d+)?%?(?![\w>])|(?<![\w.<])\d+(?:\.\d+)?%?(?![\w>])"),
]
COMPILED = [(t, re.compile(p)) for t, p in RULES]

# Optional cheap name heuristic (names=True): a capitalised word in mid-sentence,
# alphabetic, not all capitals and not ordinary capitalised vocabulary, becomes
# <PERSON>; runs of them ("Ann Lee") become one. It also catches unknown
# product and project names, which it mislabels as people.
CAPS = re.compile(r"(?<=[\w,;:)'\"] )[A-Z][a-z]{2,}(?:'s)?(?: [A-Z][a-z]{2,})*")
CAPS_STOP = {"The", "This", "That", "These", "Those", "What", "Which", "When", "Where", "Who", "Why", "How",
             "And", "But", "Or", "For", "With", "From", "Into", "About", "Can", "Could", "Did", "Does", "Do", "Is",
             "Are", "Was", "Were", "Have", "Has", "Had", "Will", "Would", "Should", "English", "American", "British",
             "French", "German", "Spanish", "Chinese", "Japanese", "Italian", "Indian", "Mexican", "Korean",
             "Christmas", "Easter", "Thanksgiving", "Halloween", "New", "Year", "Python", "Go", "Rust", "Java",
             "Markdown", "Mac", "Linux", "Windows", "Android", "Chrome", "Safari", "Firefox", "Unicode", "Also",
             "Then", "Please", "Any", "All", "Some", "Our", "My", "Your", "Their", "His", "Her", "Its", "Not", "Yes",
             "No", "Like", "Note", "Arm", "Arms", "Task", "Phase", "Step", "Stage", "Track", "Cache", "Int", "Mr", "Mrs", "Ms", "Dr", "Prof", "Doctor", "Professor", "Mom", "Dad"}


def mask(text, names=False):
    """Return (masked text, sorted spans). Earlier rules win; spans never overlap.
    names=True adds the capitalised-word name heuristic after every rule but NUM."""
    taken = []
    spans = []

    def free(a, b):
        return all(b <= s or a >= e for s, e in taken)

    rules = COMPILED
    if names:
        rules = COMPILED[:-1] + [("PERSON", CAPS)] + COMPILED[-1:]
    for typ, rx in rules:
        for m in rx.finditer(text):
            a, b = m.span("x") if "x" in rx.groupindex else m.span()
            if a == b:
                continue
            s = text[a:b]
            if typ == "PROJECT-ID" and s.lower() in GENERIC_CODES:
                continue
            if rx is CAPS:
                words = s.replace("'s", "").split()
                if all(w in CAPS_STOP for w in words):
                    continue
                if s.endswith("'s"):
                    b -= 2
                    s = text[a:b]
            if typ == "SYMBOL" and (s in GENERIC_CAMEL or s.lower() in ("e.g", "i.e", "etc.", "vs.")):
                continue
            if typ == "SYMBOL" and s.startswith("`"):
                inner = s.strip("`")
                if re.search(r"/|\." + FILE_EXT + r"$", inner):
                    typ_eff = "PATH"
                else:
                    typ_eff = "SYMBOL"
            else:
                typ_eff = typ
            if free(a, b):
                taken.append((a, b))
                spans.append((a, b, typ_eff))
    spans.sort()
    out, last = [], 0
    for a, b, t in spans:
        out.append(text[last:a])
        out.append(f"<{t}>")
        last = b
    out.append(text[last:])
    return "".join(out), spans


if __name__ == "__main__":
    import sys
    for line in sys.stdin:
        print(mask(line.rstrip("\n"))[0])

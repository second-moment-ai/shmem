// The dashboard's Markdown-lite renderer, and the share preview's fact
// renderer built on it. Loaded by index.html before app.js; also
// require()d by the Node tests in ../jstest.
//
// Fact text is untrusted (captured web pages, tool output), so every
// piece of it is escaped before any markup is added: the only tags in
// the output are the ones written here, and there is no raw HTML. The
// one attribute that carries input is a link's href, and only an
// escaped http or https address becomes one (see linkHTML), so no
// javascript: or data: address can.
//
// The share preview shows what a share would publish, so rendering
// never hides shipped text without saying so: whatever a card leaves
// out of its rendered view (a tool call's arguments, a harness's
// frame) sits under an "Also shared" disclosure beside it.
(function (root, factory) {
  const api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.shmemMarkdown = api;
})(typeof self !== 'undefined' ? self : this, function () {
  'use strict';

  // esc makes s safe as HTML text AND inside a quoted attribute value,
  // so it escapes quotes too (textContent/innerHTML would leave them).
  function esc(s) {
    if (s === null || s === undefined || s === '') return '';
    return String(s).replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]);
  }

  // A web address in escaped text: http or https only, up to a space, a
  // quote, angle bracket or backtick (escaped or not), a citation's ⟦,
  // or a piece inline() has set aside. &amp; stays part of it.
  const urlRe = /https?:\/\/(?:(?!&quot;|&#39;|&lt;|&gt;)[^\s<>"'`\u0000⟦⟧])+/g;

  // trimURL drops punctuation that ends a sentence rather than the
  // address, and a closing paren the address didn't open.
  function trimURL(u) {
    let tail = '';
    for (;;) {
      const last = u[u.length - 1];
      if (/[.,;:!?*_]/.test(last) || (last === ')' && (u.match(/\(/g) || []).length < (u.match(/\)/g) || []).length)) {
        tail = last + tail;
        u = u.slice(0, -1);
      } else return [u, tail];
    }
  }

  // linkHTML makes an anchor of an escaped http(s) address. Nothing else
  // becomes a link, so no javascript: or data: address can.
  function linkHTML(href, text) {
    return `<a class="md-link" href="${href}" target="_blank" rel="noopener noreferrer">${text}</a>`;
  }

  // inline formats one line of text: escaped first, then inline code
  // and links are set aside, so ** and _ inside backticks or an address
  // stay literal, then bold and italic.
  function inline(text) {
    const held = [];
    const hold = html => { held.push(html); return `\u0000${held.length - 1}\u0000`; };
    let s = esc(String(text).replace(/\u0000/g, ''));
    s = s.replace(/`([^`]+)`/g, (_, c) => hold(`<code class="inline-code">${c}</code>`));
    s = s.replace(/\[([^\]\u0000]+)\]\((https?:\/\/[^\s()<>]+)\)/g, (all, t, u) => hold(linkHTML(u, t)));
    s = s.replace(urlRe, m => {
      const [u, tail] = trimURL(m);
      return hold(linkHTML(u, u)) + tail;
    });
    s = s.replace(/\*\*(.+?)\*\*/g, '<strong>$1</strong>');
    s = s.replace(/__(.+?)__/g, '<strong>$1</strong>');
    s = s.replace(/(?<!\w)\*(?!\s)(.+?)(?<!\s)\*(?!\w)/g, '<em>$1</em>');
    s = s.replace(/(?<!\w)_(?!\s)(.+?)(?<!\s)_(?!\w)/g, '<em>$1</em>');
    // Held pieces can nest (a link's text came from escaped text, never
    // from another piece), so one pass restores them.
    return s.replace(/\u0000(\d+)\u0000/g, (_, i) => held[+i]);
  }

  const fenceRe = /^ {0,3}(`{3,}|~{3,})\s*([^`]*)$/;
  const tableSepRe = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/;

  // A table row's cells: outer pipes dropped, split on pipes not escaped
  // with a backslash.
  function cells(line) {
    let s = line.trim();
    if (s.startsWith('|')) s = s.slice(1);
    if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
    return s.split(/(?<!\\)\|/).map(c => c.trim().replace(/\\\|/g, '|'));
  }

  function align(sep) {
    return cells(sep).map(c => {
      const l = c.startsWith(':'), r = c.endsWith(':');
      return l && r ? 'center' : r ? 'right' : l ? 'left' : '';
    });
  }

  // A row with more cells than the header still shows them all: the
  // preview hides nothing that ships.
  function tableHTML(head, sep, rows) {
    const al = align(sep);
    const n = Math.max(al.length, ...rows.map(r => cells(r).length));
    const cell = (tag, c, i) => `<${tag}${al[i] ? ` class="md-al-${al[i]}"` : ''}>${inline(c)}</${tag}>`;
    const row = (tag, cs) => {
      const padded = cs.slice();
      while (padded.length < n) padded.push('');
      return `<tr>${padded.map((c, i) => cell(tag, c, i)).join('')}</tr>`;
    };
    return `<div class="md-table-wrap"><table class="md-table"><thead>${row('th', cells(head))}</thead>` +
      `<tbody>${rows.map(r => row('td', cells(r))).join('')}</tbody></table></div>`;
  }

  function tsvTableHTML(rows) {
    const n = Math.max(...rows.map(r => r.length));
    const row = (tag, r) => {
      const cs = r.slice();
      while (cs.length < n) cs.push('');
      return `<tr>${cs.map(c => `<${tag}>${inline(c)}</${tag}>`).join('')}</tr>`;
    };
    return `<div class="md-table-wrap"><table class="md-table"><thead>${row('th', rows[0])}</thead>` +
      `<tbody>${rows.slice(1).map(r => row('td', r)).join('')}</tbody></table></div>`;
  }

  // renderMarkdown renders raw text as HTML: headings, bullet and
  // numbered lists, tables (pipe or tab-separated), fenced code
  // blocks, blockquotes, links
  // (http and https), bold, italic and inline code, and a comment line
  // as a note. Anything else is a line of text, kept as written.
  function renderMarkdown(raw) {
    const lines = String(raw === null || raw === undefined ? '' : raw).split('\n');
    const out = [];
    let inList = false;
    const closeList = () => { if (inList) { out.push(`</${inList}>`); inList = false; } };

    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];

      // Fenced code: kept exactly, no inline formatting, to the closing
      // fence or the end of the text.
      const fence = line.match(fenceRe);
      if (fence) {
        closeList();
        const mark = fence[1];
        const close = new RegExp(`^ {0,3}${mark[0] === '`' ? '`' : '~'}{${mark.length},}\\s*$`);
        const body = [];
        i++;
        while (i < lines.length && !close.test(lines[i])) body.push(lines[i++]);
        const lang = fence[2].trim().split(/\s+/)[0];
        out.push(`<pre class="md-code">${lang ? `<span class="md-code-lang">${esc(lang)}</span>` : ''}<code>${esc(body.join('\n'))}</code></pre>`);
        continue;
      }

      // Tab-separated rows, as pasted from a spreadsheet or a page: a
      // run of two or more lines with tabs, the first the header. A run
      // where no line has two filled cells is indentation, not a table.
      const quote = l => /^ {0,3}>/.test(l);
      if (line.includes('\t') && !quote(line)) {
        let j = i;
        while (j < lines.length && lines[j].includes('\t') && !quote(lines[j])) j++;
        const rows = lines.slice(i, j).map(l => l.replace(/\s+$/, '').split('\t').map(c => c.trim()));
        if (rows.length >= 2 && rows.some(r => r.filter(Boolean).length >= 2)) {
          closeList();
          out.push(tsvTableHTML(rows));
          i = j - 1;
          continue;
        }
      }

      // Table: a row with a pipe, then a separator row of dashes with
      // one column per header cell (the GFM rule), so a line that merely
      // has a pipe, over a "---" rule, stays text.
      if (line.includes('|') && i + 1 < lines.length && lines[i + 1].includes('-') && tableSepRe.test(lines[i + 1]) &&
          cells(line).length === align(lines[i + 1]).length) {
        closeList();
        const rows = [];
        let j = i + 2;
        while (j < lines.length && lines[j].includes('|') && lines[j].trim() !== '') rows.push(lines[j++]);
        out.push(tableHTML(line, lines[i + 1], rows));
        i = j - 1;
        continue;
      }

      // An HTML comment on a line of its own. "<!-- reply 2 -->" marks a
      // reply to a quoted passage (the "> " lines after it): a label. Any
      // other comment is shown as a note, not hidden, since it ships.
      const note = line.match(/^\s*<!--\s*(.*?)\s*-->\s*$/);
      if (note) {
        closeList();
        const reply = note[1].match(/^reply\b\s*(\S*)$/i);
        out.push(reply ? `<div class="md-note md-reply">Reply${reply[1] ? ' ' + esc(reply[1]) : ''}</div>`
          : `<div class="md-note">${esc(note[1])}</div>`);
        continue;
      }

      // A blockquote: the run of "> " lines, rendered on its own.
      if (/^ {0,3}>/.test(line)) {
        closeList();
        const quoted = [];
        while (i < lines.length && /^ {0,3}>/.test(lines[i])) quoted.push(lines[i++].replace(/^ {0,3}> ?/, ''));
        i--;
        out.push(`<blockquote class="md-quote">${renderMarkdown(quoted.join('\n'))}</blockquote>`);
        continue;
      }

      const h = line.match(/^(#{1,6})\s+(.+)$/);
      if (h) {
        closeList();
        out.push(`<div class="md-h${Math.min(h[1].length, 3)}">${inline(h[2])}</div>`);
        continue;
      }

      const bullet = line.match(/^\s*[-*+]\s+(.+)$/);
      if (bullet) {
        if (inList !== 'ul') { closeList(); out.push('<ul class="md-list">'); inList = 'ul'; }
        out.push(`<li>${inline(bullet[1])}</li>`);
        continue;
      }

      const num = line.match(/^\s*\d+[.)]\s+(.+)$/);
      if (num) {
        if (inList !== 'ol') { closeList(); out.push('<ol class="md-list">'); inList = 'ol'; }
        out.push(`<li>${inline(num[1])}</li>`);
        continue;
      }

      // An empty line inside a list is spacing: it doesn't close the list.
      if (line.trim() === '') {
        if (!inList) out.push('<div class="md-break"></div>');
        continue;
      }

      closeList();
      out.push(`<div class="md-line">${inline(line)}</div>`);
    }
    closeList();
    return out.join('\n');
  }

  // A tool call's first line: "[Bash] go test ./...". Without a source
  // to go on, only a tool's name counts (capitalised, like Bash or
  // Write, or an MCP tool's mcp__…) followed by the call, so a redaction
  // marker ("[omitted]") or a task box ("[x] done") isn't read as one.
  const callRe = /^\[([A-Za-z][\w.:-]+)\] ?(.*)$/;
  const toolNameRe = /^(?:[A-Z][\w.:-]+|mcp__[\w.:-]+)$/;
  const omitted = '[output omitted]';

  // toolCall splits a tool fact into its call and what follows it, or
  // returns null when the text isn't a tool fact. isCall is the server's
  // word on it (sharing's own test: an imported file's paragraph is a
  // tool fact but not a call), and source the fact's source; an older
  // server sends neither, and then the call line alone decides.
  function toolCall(content, source, isCall) {
    if (isCall === false || (source && source !== 'tool')) return null;
    if (isCall === true) source = 'tool';
    const text = String(content || '');
    const nl = text.indexOf('\n');
    const first = nl < 0 ? text : text.slice(0, nl);
    const m = first.match(callRe);
    if (!m) return null;
    if (source !== 'tool' && !(toolNameRe.test(m[1]) && first.startsWith(`[${m[1]}] `))) return null;
    let rest = nl < 0 ? '' : text.slice(nl + 1);
    let isOmitted = false;
    const trimmed = rest.replace(/\s+$/, '');
    // Output left out: collapsed ("[output omitted]") or redacted away
    // whole ("[omitted]").
    const mark = [omitted, '[omitted]'].find(o => trimmed === o || trimmed.endsWith('\n' + o));
    if (mark) {
      isOmitted = true;
      rest = trimmed.slice(0, trimmed.length - mark.length);
    }
    return { tool: m[1], call: m[2], body: rest.replace(/^\n+|\s+$/g, ''), omitted: isOmitted };
  }

  // alsoShared is the disclosure for text a card leaves out of its
  // rendered view though it ships: closed, labelled, the text as is.
  function alsoShared(label, text) {
    const t = String(text || '').replace(/^\n+|\s+$/g, '');
    if (!t) return '';
    return `<details class="md-also"><summary>Also shared: ${label}</summary><pre class="ship-tool-body">${esc(t)}</pre></details>`;
  }

  // prettyJSON indents a body that is one JSON value, else returns it.
  function prettyJSON(s) {
    if (!/^[[{]/.test(s) || s.length < 3) return s;
    try { return JSON.stringify(JSON.parse(s), null, 2); } catch (_) { return s; }
  }

  // --- Claude artifact wrappers ---
  //
  // Claude's harness wraps two things around what a user sends from a
  // Claude artifact (a page or doc), and capture stores them with the
  // turn: the viewer's live state on the page, and a comment sent from
  // the page's thread, quoted between marker lines. Both are mostly
  // instructions to the model; the card shows what a reader needs.

  const shortID = id => esc(String(id || '').slice(0, 8)) + (String(id || '').length > 8 ? '…' : '');

  // An artifact page's live state, as the harness wraps it (an
  // <artifact-view-context> block: see wrappers below).
  function viewContextHTML(id, inner) {
    let ctx = {};
    const json = inner.match(/^\s*(\{.*\})\s*$/m);
    if (json) {
      try { ctx = JSON.parse(json[1]).context || {}; } catch (_) { ctx = {}; }
    }
    const bits = [`artifact <code class="inline-code">${shortID(id)}</code>`];
    if (typeof ctx.mode === 'string') bits.push(`${esc(ctx.mode)} mode`);
    if (Number.isFinite(ctx.rev)) bits.push(`rev ${ctx.rev}`);
    if (Number.isFinite(ctx.edits)) bits.push(`${ctx.edits} edit${ctx.edits === 1 ? '' : 's'}`);
    if (Array.isArray(ctx.selected) && ctx.selected.length) bits.push(`${ctx.selected.length} selected`);
    return `<div class="md-artifact-ctx" title="Sent from a Claude artifact: the viewer's state on the page">Viewing ${bits.join(' · ')}</div>` +
      alsoShared('the page state as sent', inner);
  }

  // A comment sent to Claude from an artifact's thread.
  const commentHeadRe = /^\[Artifact comment sent to Claude\]\n/;
  const commentQuoteRe = /^=== BEGIN ARTIFACT COMMENT (\S+) ===\n([\s\S]*?)\n=== END ARTIFACT COMMENT \1 ===$/m;

  function artifactCommentHTML(content) {
    if (!commentHeadRe.test(content)) return null;
    // The comment is quoted between marker lines. A redacted copy may
    // have lost them and kept only the quote: then the "> " lines are it.
    let quoted;
    const q = content.match(commentQuoteRe);
    if (q) quoted = q[2];
    else if (!/=== (BEGIN|END) ARTIFACT COMMENT/.test(content)) {
      const block = content.match(/^>.*(?:\n>.*)*/m);
      quoted = block && block[0];
    }
    if (!quoted) return null;
    const field = name => {
      const m = content.match(new RegExp(`^${name}: (.+)$`, 'm'));
      return m ? m[1].trim() : '';
    };
    const url = field('Artifact');
    const when = field('Sent to Claude at');
    const id = (url.match(/[0-9a-f-]{36}$/i) || [''])[0];
    const where = /^https?:\/\/\S+$/.test(url) ? linkHTML(esc(url), `artifact <code class="inline-code">${shortID(id || url)}</code>`)
      : url ? esc(url) : 'an artifact';
    const text = quoted.split('\n').map(l => l.replace(/^> ?/, '')).join('\n');
    const anchor = content.match(/<comment-anchor-context[^>]*>\s*([\s\S]*?)\s*<\/comment-anchor-context>/);
    return `<div class="md-comment">` +
      `<div class="md-comment-head">Comment on ${where}${when ? ` · <span class="md-comment-when">${esc(when)}</span>` : ''}</div>` +
      `<div class="md-comment-body">${renderMarkdown(text)}</div>` +
      (anchor ? `<div class="md-comment-anchor">anchored to ${esc(anchor[1].replace(/^Element path: /, '').split('\n')[0])}</div>` : '') +
      `</div>` + alsoShared('the comment as sent, with the harness text around it', content);
  }

  // --- Subagent reports ---
  //
  // A subagent's final report comes back wrapped in <agent-message>,
  // after a frame line telling the model it isn't the user's words, with
  // every line of the report indented two spaces.
  const agentMessageRe = /^\s*<agent-message from="([^"]*)">\n([\s\S]*?)(?:\n<\/agent-message>\s*)?$/;
  const othersTag = '<artifact-content-authored-by-others/>';
  const othersHTML = '<div class="md-others">includes content written by others</div>';

  // dedent strips the indent every non-blank line shares.
  function dedent(lines) {
    const ind = Math.min(...lines.filter(l => l.trim()).map(l => l.match(/^ */)[0].length));
    return Number.isFinite(ind) ? lines.map(l => l.slice(Math.min(ind, l.match(/^ */)[0].length))) : lines;
  }

  function agentCardHTML(head, others, reportHTML) {
    return `<div class="md-agent"><div class="md-agent-head">${head}</div>${others ? othersHTML : ''}` +
      `<div class="md-agent-body">${reportHTML}</div></div>`;
  }

  // A report as a newer server ships it, its wrapping tidied away: the
  // frame's label on a line of its own, then the report.
  const tidiedFrameRe = /^\[Subagent hand-back\]\n([\s\S]+)$/;

  function agentMessageHTML(text) {
    const tidied = text.match(tidiedFrameRe);
    if (tidied) return agentCardHTML('Subagent report', false, renderMarkdown(tidied[1].replace(/\s+$/, '')));
    const m = text.match(agentMessageRe);
    if (!m) return null;
    let lines = m[2].split('\n');
    const frame = lines.findIndex(l => /^\[Subagent hand-back\]/.test(l));
    const preface = frame >= 0 ? lines.slice(0, frame) : [];
    if (frame >= 0) lines = lines.slice(frame + 1);
    // The harness's notes before the frame (the others' content marker
    // and its explanation) become the chip; the report is what's left.
    const others = m[2].includes(othersTag);
    if (frame < 0) lines = lines.filter(l => l.trim() !== othersTag);
    const head = `${frame >= 0 || preface.length ? 'Subagent report' : 'Agent message'} · from <code class="inline-code">${shortID(m[1])}</code>`;
    const harness = frame >= 0 ? m[2].split('\n').slice(0, frame + 1).join('\n') : '';
    return agentCardHTML(head, others, renderMarkdown(dedent(lines).join('\n').replace(/^\n+|\s+$/g, ''))) +
      alsoShared('the harness frame around the report', harness);
  }

  // --- Harness wrappers ---
  //
  // Blocks a harness puts around a turn, each opening and closing on a
  // line of its own. A redacted copy can lose the close; then the block
  // runs to the end. A tag only mentioned in prose, mid-line, is left as
  // written. label names the block; hide shows only the label, with
  // the block's text under an Also shared disclosure.
  const wrappers = {
    'artifact-view-context': {},
    'pasted_content': { label: 'Pasted' },
    'system-reminder': { label: 'System reminder', hide: true },
    'task-notification': { label: 'Task notification' },
    'scheduled-task': { label: 'Scheduled task' },
    'cross-session-message': { label: 'Message from another session' },
    'side-sessions-event': { label: 'Side session event' },
    'ci-monitor-event': { label: 'CI event' },
  };
  const wrapperRe = new RegExp(`^<(${Object.keys(wrappers).join('|')})\\b([^>\\n]*)>[ \\t]*\\n?([\\s\\S]*?)(?:\\n?</\\1\\b[^>\\n]*>[ \\t]*(?:\\n|(?![\\s\\S]))|(?![\\s\\S]))\\n*`, 'gm');

  function wrapperHTML(name, attrs, body) {
    if (name === 'artifact-view-context') {
      const a = attrs.match(/artifact="([^"]*)"/);
      return viewContextHTML(a ? a[1] : '', body);
    }
    const w = wrappers[name];
    if (w.hide) return `<div class="md-others">${w.label}</div>` + alsoShared(`the ${w.label.toLowerCase()}`, body);
    return `<div class="md-wrap"><div class="md-wrap-head">${w.label}</div>${renderMarkdown(body.replace(/\s+$/, ''))}</div>`;
  }

  // renderFactText renders a fact's text: an artifact comment as its
  // comment, a subagent's report as the report, a harness's wrapper
  // blocks as labelled blocks (an artifact's view state as one line),
  // the rest Markdown.
  function renderFactText(content) {
    const text = String(content === null || content === undefined ? '' : content);
    const comment = artifactCommentHTML(text);
    if (comment) return comment;
    const agent = agentMessageHTML(text);
    if (agent) return agent;
    const out = [];
    let at = 0;
    for (const m of text.matchAll(wrapperRe)) {
      if (m.index > at) out.push(renderMarkdown(text.slice(at, m.index)));
      out.push(wrapperHTML(m[1], m[2], m[3]));
      at = m.index + m[0].length;
    }
    if (at < text.length || !out.length) out.push(renderMarkdown(text.slice(at)));
    // The harness's marker that what follows came from other people: the
    // card says so once, rather than showing the tag.
    return out.join('\n').replace(/<div class="md-line">&lt;artifact-content-authored-by-others\/&gt;<\/div>/g, othersHTML);
  }

  // jsonField reads one string field from a tool call's JSON arguments,
  // even when the call was clipped mid-string (a kept call is cut at a
  // few hundred characters, marked " …"). cut says it was.
  function jsonField(call, name) {
    const m = call.match(new RegExp(`"${name}"\\s*:\\s*"((?:[^"\\\\]|\\\\.)*)(")?`));
    if (!m) return null;
    let raw = m[1];
    const cut = !m[2];
    if (cut) raw = raw.replace(/ …$/, '').replace(/\\(u[0-9a-fA-F]{0,3})?$/, '');
    try { return { text: JSON.parse(`"${raw}"`), cut }; } catch (_) { return { text: raw, cut }; }
  }

  // dec decodes the inside of a JSON string, as far as it goes.
  function dec(raw) {
    try { return JSON.parse(`"${raw}"`); } catch (_) { return raw; }
  }
  const str = '((?:[^"\\\\]|\\\\.)*)';
  const leftOut = '<div class="ship-omitted">rest left out</div>';
  const isCut = call => / …$/.test(call);

  function cardHTML(cls, head, bodyHTML, cut) {
    return `<div class="${cls}"><div class="${cls}-head">${head}</div><div class="${cls}-body">${bodyHTML}</div>${cut ? leftOut : ''}</div>`;
  }

  // A few tool calls carry prose a person reads, or a choice they made:
  // shown as that, not as the call's JSON. Each returns null when the
  // call isn't the shape it knows, and the call shows as a command. The
  // call as written (its other arguments, what it returned) ships too,
  // so it follows the card under an Also shared disclosure, unless the
  // handler says it showed all of it ({ html, whole: true }).
  const proseCalls = [
    // A subagent's report, handed back to the session.
    // A newer server ships it tidied: the label alone, the report below.
    [/^SubagentHandback$/, t => {
      if (!t.call.trim() && t.body) return { html: agentCardHTML('Subagent report', false, renderMarkdown(t.body)), whole: true };
      const f = jsonField(t.call, 'message');
      return f && agentCardHTML('Subagent report', false, renderMarkdown(f.text) + (f.cut ? leftOut : ''));
    }],
    // A reply posted in a Claude artifact's comment thread.
    [/^ArtifactComments$/, t => {
      const f = jsonField(t.call, 'text');
      if (!f) return null;
      const action = jsonField(t.call, 'action');
      const what = action && action.text === 'reply' ? 'Reply in an artifact comment thread'
        : action ? `Artifact comment: ${esc(action.text)}` : 'Artifact comment';
      return cardHTML('md-comment', what, renderMarkdown(f.text), f.cut);
    }],
    // A subagent started: its task, and the brief it was given.
    [/^Agent$/, t => {
      const p = jsonField(t.body, 'prompt');
      if (!p) return null;
      return agentCardHTML(`Started a subagent: ${esc(t.call)}`, false,
        `<div class="md-agent-brief">${renderMarkdown(p.text)}</div>` + (p.cut ? leftOut : ''));
    }],
    // Claude Docs, a connector whose tools are named mcp__<install>__<op>.
    // An edit or a new comment carries the Markdown it writes.
    [/^mcp__.+__(update|create)$/, t => {
      if (!/^\{.*"container":\{[^}]*"kind":"project"/.test(t.call)) return null;
      const f = jsonField(t.call, 'content') || jsonField(t.call, 'body');
      const reply = /"object":"utterance"/.test(t.call) || /"answering":/.test(t.call);
      // The kept call was cut before the text it writes.
      if (!f) return `<div class="md-others">${reply ? 'Commented in a doc' : 'Edited a doc'} (the text is past where the kept call was cut)</div>`;
      return cardHTML('md-comment', reply ? 'Comment posted in a doc' : 'Doc edit', renderMarkdown(f.text), f.cut);
    }],
    [/^mcp__.+__query$/, t => /^\{.*"container":\{[^}]*"kind":"project"/.test(t.call)
      ? `<div class="md-others">Read a doc${/"object":"utterance"/.test(t.call) ? '’s comments' : ''}</div>` : null],
    // A question put to the user, with the answer they picked.
    [/^AskUserQuestion$/, t => {
      const at = t.call.indexOf('"answers":{');
      if (at < 0) return null;
      const re = new RegExp(`"${str}":"${str}(")?`, 'y');
      re.lastIndex = at + '"answers":{'.length;
      const items = [];
      let m, cut = false;
      while ((m = re.exec(t.call))) {
        items.push(`<div class="md-qa"><div class="md-q">${inline(dec(m[1]))}</div><div class="md-a">→ ${inline(dec(m[2].replace(/ …$/, '')))}</div></div>`);
        if (!m[3]) { cut = true; break; }
        if (t.call[re.lastIndex] !== ',') break;
        re.lastIndex++;
      }
      return items.length ? cardHTML('md-comment', 'Question to the user, and the answer', items.join(''), cut) : null;
    }],
    // A turn's wrap-up: what was done, and what the user is asked.
    [/^mcp__ccd_turn__wrap_up$/, t => {
      const recap = jsonField(t.call, 'recap'), ask = jsonField(t.call, 'ask');
      if (!recap && !ask) return null;
      const labels = [...t.call.matchAll(new RegExp(`"label":"${str}"`, 'g'))].map(m => `<li>${inline(dec(m[1]))}</li>`);
      return cardHTML('md-comment', 'Turn wrap-up',
        (ask ? `<div class="md-q">${inline(ask.text)}</div>` : '') +
        (labels.length ? `<ul class="md-list">${labels.join('')}</ul>` : '') +
        (recap ? renderMarkdown(recap.text) : ''), (recap || ask).cut || isCut(t.call));
    }],
    // A plan's steps, ticked as they're done.
    [/^mcp__ccd_turn__update_plan$/, t => {
      const steps = [...t.call.matchAll(new RegExp(`\\{"content":"${str}","status":"(\\w+)"`, 'g'))];
      if (!steps.length) return null;
      const mark = { completed: '✓', in_progress: '▸' };
      return cardHTML('md-comment', 'Plan',
        `<ul class="md-plan">${steps.map(m => `<li class="md-plan-${esc(m[2])}"><span class="md-plan-mark">${mark[m[2]] || '○'}</span>${inline(dec(m[1]))}</li>`).join('')}</ul>`,
        isCut(t.call));
    }],
  ];

  // renderShipFact renders one fact of a share preview: a tool call as
  // its command, then what it carried in a monospace box, then the
  // omitted-output marker; any other fact as Markdown. isCall is the
  // server's word on whether it is a tool call (see toolCall).
  function renderShipFact(content, source, isCall) {
    const t = toolCall(content, source, isCall);
    if (!t) return `<div class="md-body">${renderFactText(content)}</div>`;
    const handler = proseCalls.find(([re]) => re.test(t.tool));
    const prose = handler ? handler[1](t) : null;
    if (prose) {
      const whole = typeof prose === 'object';
      return `<div class="md-body">${whole ? prose.html : prose + alsoShared('the call as written', content)}</div>`;
    }
    return `<div class="ship-tool">` +
      `<div class="ship-call"><span class="tool-label">${esc(t.tool)}</span><code class="ship-cmd${t.tool === 'Bash' ? ' ship-cmd-shell' : ''}">${esc(t.call)}</code></div>` +
      (t.body ? `<pre class="ship-tool-body">${esc(prettyJSON(t.body))}</pre>` : '') +
      (t.omitted ? '<div class="ship-omitted">output omitted</div>' : '') +
      `</div>`;
  }

  return { esc, inline, renderMarkdown, renderFactText, toolCall, renderShipFact, alsoShared };
});

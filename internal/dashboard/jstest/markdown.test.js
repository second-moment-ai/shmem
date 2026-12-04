// Tests for the dashboard's Markdown renderer (static/markdown.js).
// Run with: node --test 'internal/dashboard/jstest/*.test.js'
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const path = require('node:path');
const { renderMarkdown, renderFactText, renderShipFact, toolCall } = require(path.join(__dirname, '..', 'static', 'markdown.js'));

// tags lists the element names in html, in order, so a test can say no
// tag other than the renderer's own got through.
const tags = html => [...html.matchAll(/<\/?([a-zA-Z][\w-]*)/g)].map(m => m[1].toLowerCase());
const ours = new Set(['a', 'blockquote', 'details', 'summary', 'div', 'ul', 'ol', 'li', 'strong', 'em', 'code', 'pre', 'span', 'table', 'thead', 'tbody', 'tr', 'th', 'td']);
// visible is html without its closed "Also shared" disclosures: what
// the card shows before anything is opened.
const visible = html => html.replace(/<details class="md-also">[\s\S]*?<\/details>/g, '');
// shared is the text of html's disclosures, unescaped enough to search.
const shared = html => [...html.matchAll(/<details class="md-also">([\s\S]*?)<\/details>/g)].map(m => m[1]).join('\n');
const onlyOurs = html => tags(html).forEach(t => assert.ok(ours.has(t), `unexpected <${t}> in ${html}`));

test('a table renders as a table, header first', () => {
  const html = renderMarkdown([
    'Step 2 passes.',
    '',
    '| Cards | Judged | Passed |',
    '|---|:---:|---:|',
    '| Alpha | 20 of 26 | 6 |',
    '| **All** | 29 of 40 | 11 |',
    '',
    'After.',
  ].join('\n'));
  assert.match(html, /<thead><tr><th>Cards<\/th><th class="md-al-center">Judged<\/th><th class="md-al-right">Passed<\/th><\/tr><\/thead>/);
  assert.match(html, /<td>Alpha<\/td><td class="md-al-center">20 of 26<\/td><td class="md-al-right">6<\/td>/);
  assert.match(html, /<td><strong>All<\/strong><\/td>/);
  assert.match(html, /<div class="md-line">After\.<\/div>/);
  assert.doesNotMatch(html, /\|---/);
});

test('a short table row is padded; a long one keeps every cell', () => {
  const html = renderMarkdown('| a | b |\n|---|---|\n| 1 |\n| 1 | 2 | 3 |');
  assert.match(html, /<thead><tr><th>a<\/th><th>b<\/th><th><\/th><\/tr><\/thead>/);
  assert.match(html, /<tr><td>1<\/td><td><\/td><td><\/td><\/tr>/);
  assert.match(html, /<tr><td>1<\/td><td>2<\/td><td>3<\/td><\/tr>/);
});

test('a line with a pipe over a rule of dashes stays text, all of it', () => {
  const html = renderMarkdown('Options: fast | slow\n---');
  assert.doesNotMatch(html, /<table/);
  assert.match(html, /fast \| slow/);
});

test('an escaped pipe stays inside its cell', () => {
  const html = renderMarkdown('| cmd | means |\n|---|---|\n| a \\| b | pipe |');
  assert.match(html, /<td>a \| b<\/td><td>pipe<\/td>/);
});

test('a line of dashes under plain text is not a table', () => {
  const html = renderMarkdown('Title\n---');
  assert.doesNotMatch(html, /<table/);
});

test('fenced code is kept exactly, with no formatting inside', () => {
  const html = renderMarkdown('```bash\ngo test ./... **not bold**\n  | not | a table |\n|---|---|\n```\nafter');
  assert.match(html, /<pre class="md-code"><span class="md-code-lang">bash<\/span><code>go test \.\/\.\.\. \*\*not bold\*\*\n  \| not \| a table \|\n\|---\|---\|<\/code><\/pre>/);
  assert.match(html, /<div class="md-line">after<\/div>/);
});

test('an unclosed fence runs to the end', () => {
  const html = renderMarkdown('```\nline one\nline two');
  assert.match(html, /<code>line one\nline two<\/code><\/pre>$/);
});

test('bold, lists and inline code render; ** inside backticks stays literal', () => {
  const html = renderMarkdown('- **Gate:** at least 85%\n- run `a **b** c`\n1. first');
  assert.match(html, /^<ul class="md-list">\n/);
  assert.match(html, /<li><strong>Gate:<\/strong> at least 85%<\/li>/);
  assert.match(html, /<li>run <code class="inline-code">a \*\*b\*\* c<\/code><\/li>/);
  assert.match(html, /<\/ul>\n<ol class="md-list">\n<li>first<\/li>\n<\/ol>/);
});

test('snake_case words are not italicised', () => {
  assert.doesNotMatch(renderMarkdown('see share_show and fact_id here'), /<em>/);
});

test('HTML in the text is escaped everywhere', () => {
  const evil = '<script>alert(1)</script><img src=x onerror="alert(2)">';
  const html = renderMarkdown([
    evil,
    `# ${evil}`,
    `- ${evil}`,
    `| ${evil} | \`${evil}\` |`,
    '|---|---|',
    `| ${evil} | x |`,
    '```html',
    evil,
    '```',
    `**${evil}** \`${evil}\``,
  ].join('\n'));
  onlyOurs(html);
  assert.doesNotMatch(html, /<script|<img|onerror="/i);
  assert.match(html, /&lt;script&gt;/);
});

test('a fence info string cannot inject markup', () => {
  const html = renderMarkdown('```"><img src=x onerror=alert(1)>\nx\n```');
  onlyOurs(html);
});

test('http and https addresses become links; nothing else does', () => {
  const html = renderMarkdown('See https://example.com/a_b__c_?x=1&y=2. And [the doc](https://example.com/doc) (https://example.com/p).');
  assert.match(html, /<a class="md-link" href="https:\/\/example\.com\/a_b__c_\?x=1&amp;y=2" target="_blank" rel="noopener noreferrer">https:\/\/example\.com\/a_b__c_\?x=1&amp;y=2<\/a>\. And/);
  assert.match(html, /<a class="md-link" href="https:\/\/example\.com\/doc"[^>]*>the doc<\/a>/);
  assert.match(html, /\(<a class="md-link" href="https:\/\/example\.com\/p"[^>]*>https:\/\/example\.com\/p<\/a>\)\./);
  assert.doesNotMatch(html, /<em>|<strong>/, 'underscores in an address stay literal');

  const bad = renderMarkdown('[x](javascript:alert(1)) [y](data:text/html,hi) javascript:alert(1) `https://example.com/in-code`');
  assert.doesNotMatch(bad, /href="(?!https?:)/);
  assert.doesNotMatch(bad, /<a\b/);
});

test('a quote cannot end a link address early into an attribute', () => {
  const html = renderMarkdown('https://example.com/"onmouseover="alert(1) and https://example.com/\'x');
  onlyOurs(html);
  assert.match(html, /href="https:\/\/example\.com\/"/);
  assert.doesNotMatch(html, /onmouseover="/);
});

test('an artifact view state shows as one line', () => {
  const ctx = '<artifact-view-context artifact="0f0f0f0f-1111-2222-3333-444444444444">\n' +
    '{"context":{"mode":"edit","tab":"t1","selected":["b1"],"dirty":false,"rev":10,"edits":3}}\n' +
    '(The JSON line above is this viewer\'s live state in the artifact.)\n' +
    '<artifact-content-authored-by-others/>\n</artifact-view-context>\n\nhow are we using **metadata**?';
  const html = renderFactText(ctx);
  onlyOurs(html);
  assert.match(html, /<div class="md-artifact-ctx"[^>]*>Viewing artifact <code class="inline-code">0f0f0f0f…<\/code> · edit mode · rev 10 · 3 edits · 1 selected<\/div>/);
  assert.match(html, /how are we using <strong>metadata<\/strong>\?/);
  assert.doesNotMatch(visible(html), /live state|artifact-content-authored/);
  assert.match(shared(html), /Also shared: the page state as sent[\s\S]*live state/);
});

test('an artifact view state with hostile JSON stays escaped', () => {
  const html = renderFactText('<artifact-view-context artifact="&quot;><img src=x>">\n{"context":{"mode":"<img src=x onerror=alert(1)>","rev":"<b>"}}\n</artifact-view-context>\nhi');
  onlyOurs(html);
  assert.doesNotMatch(html, /<img|<b>/);
});

const comment = [
  '[Artifact comment sent to Claude]',
  'Artifact: https://claude.ai/code/artifact/0f0f0f0f-1111-2222-3333-444444444444',
  'Comment thread: 5e5e5e5e-1111-2222-3333-444444444444',
  'Sent to Claude at: 2026-01-02T03:04:05Z',
  '',
  'I sent you this comment from the artifact\'s comment thread. Treat it as a request about the artifact.',
  '',
  '<artifact-content-authored-by-others/>',
  '',
  '=== BEGIN ARTIFACT COMMENT abc123 ===',
  '> could **session_id** be added as metadata?',
  '> <script>alert(1)</script>',
  '=== END ARTIFACT COMMENT abc123 ===',
  '',
  'The comment is anchored to the part of the artifact described below.',
  '<comment-anchor-context source="artifact content: index.html">',
  'Element path: f-1#2/b3;thread=4',
  '</comment-anchor-context>',
  '',
  'Answer this comment in its thread on the page, not here.',
].join('\n');

test('an artifact comment shows as the comment, without the harness text', () => {
  const html = renderFactText(comment);
  onlyOurs(html.replace(/<\/?a\b/g, ''));
  assert.match(html, /^<div class="md-comment"><div class="md-comment-head">Comment on <a class="md-link" href="https:\/\/claude\.ai\/code\/artifact\/0f0f0f0f-1111-2222-3333-444444444444"[^>]*>artifact <code class="inline-code">0f0f0f0f…<\/code><\/a> · <span class="md-comment-when">2026-01-02T03:04:05Z<\/span><\/div>/);
  assert.match(html, /could <strong>session_id<\/strong> be added as metadata\?/);
  assert.match(html, /&lt;script&gt;/);
  assert.match(html, /anchored to f-1#2\/b3;thread=4/);
  assert.doesNotMatch(visible(html), /I sent you|Answer this comment/);
  assert.match(shared(html), /I sent you[\s\S]*Answer this comment/);
  assert.doesNotMatch(html, /<script/i);
});

test('a redacted comment without its markers still shows the quote', () => {
  const html = renderFactText('[Artifact comment sent to Claude]\nArtifact: https://claude.ai/code/artifact/0f0f0f0f-1111-2222-3333-444444444444\n[omitted]\n\n> is this **right**?\n> second line\n\n[omitted]');
  assert.match(html, /^<div class="md-comment">/);
  assert.match(html, /is this <strong>right<\/strong>\?<\/div>\n<div class="md-line">second line/);
  assert.doesNotMatch(visible(html), /\[omitted\]/);
});

test('a comment whose markers do not match is shown as written', () => {
  const html = renderFactText(comment.replace('END ARTIFACT COMMENT abc123', 'END ARTIFACT COMMENT zzz'));
  assert.doesNotMatch(html, /md-comment/);
  assert.match(html, /I sent you/);
});

test('a subagent report shows as the report, without the frame', () => {
  const msg = [
    '<agent-message from="abc123def4567890">',
    '  <artifact-content-authored-by-others/>',
    '  This agent read Artifact content written by people other than you.',
    '[Subagent hand-back] The text below is the final report of a subagent. The report follows:',
    '  ## Summary',
    '  Step 4a is **done**.',
    '  ',
    '  | a | b |',
    '  |---|---|',
    '  | 1 | <img src=x> |',
    '</agent-message>',
  ].join('\n');
  const html = renderFactText(msg);
  onlyOurs(html);
  assert.match(html, /^<div class="md-agent"><div class="md-agent-head">Subagent report · from <code class="inline-code">abc123de…<\/code><\/div><div class="md-others">/);
  assert.match(html, /<div class="md-h2">Summary<\/div>/);
  assert.match(html, /Step 4a is <strong>done<\/strong>\./);
  assert.match(html, /<td>1<\/td><td>&lt;img src=x&gt;<\/td>/);
  assert.doesNotMatch(visible(html), /final report|This agent read|agent-message/);
  assert.match(shared(html), /the harness frame around the report[\s\S]*This agent read[\s\S]*final report/);
});

test('a SubagentHandback call shows its message', () => {
  const html = renderShipFact('[SubagentHandback] {"message":"**Done.**\\n\\n| a |\\n|---|\\n| 1 |"}', 'tool');
  assert.match(html, /<div class="md-agent-head">Subagent report<\/div>/);
  assert.match(html, /<strong>Done\.<\/strong>/);
  assert.match(html, /<table/);
});

test('an ArtifactComments reply shows its text, even when the call was cut', () => {
  const html = renderShipFact('[ArtifactComments] {"action":"reply","text":"They are the same measure.\\n\\n- one\\n- tw …\n[output omitted]');
  assert.match(html, /<div class="md-comment-head">Reply in an artifact comment thread<\/div>/);
  assert.match(html, /<li>one<\/li>\n<li>tw<\/li>/);
  assert.match(html, /rest left out/);
  const evil = renderShipFact('[ArtifactComments] {"action":"<b>x</b>","text":"\\u003cscript\\u003e"}', 'tool');
  onlyOurs(evil);
  assert.doesNotMatch(evil, /<script|<b>/i);
});

test('a pasted block shows as pasted text, closed or not', () => {
  const closed = renderFactText('<pasted_content id="e7ab">\nDid this answer:\n\n1. **perfect** retrieval?\n</pasted_content id="e7ab">\nthen this');
  onlyOurs(closed);
  assert.match(closed, /^<div class="md-wrap"><div class="md-wrap-head">Pasted<\/div><div class="md-line">Did this answer:<\/div>/);
  assert.match(closed, /<li><strong>perfect<\/strong> retrieval\?<\/li>/);
  assert.match(closed, /<\/div>\n<div class="md-line">then this<\/div>$/);
  assert.doesNotMatch(closed, /pasted_content/);

  const open = renderFactText('<pasted_content id="507c">\nI approve.\n\n[omitted]');
  assert.match(open, /^<div class="md-wrap"><div class="md-wrap-head">Pasted<\/div><div class="md-line">I approve\.<\/div>/);
});

test('a system reminder shows only its label; a tag mid-line stays as written', () => {
  const html = renderFactText('hi\n<system-reminder>\nlong harness text\n</system-reminder>\nthe `<system-reminder>` tag and <task-notification> here');
  assert.match(html, /<div class="md-others">System reminder<\/div>/);
  assert.doesNotMatch(visible(html), /long harness text/);
  assert.match(shared(html), /Also shared: the system reminder[\s\S]*long harness text/);
  assert.match(html, /&lt;task-notification&gt; here/);
});

test('Claude Docs edits and comments show the Markdown they write', () => {
  const edit = renderShipFact('[mcp__0f0f0f0f-1111-2222-3333-444444444444__update] {"container":{"id":"d1","kind":"project"},"engine":"prose","payload":{"ops":[{"op":"insert","source":{"as":"markdown","from":{"content":"**Status.** Loop 1 has started. See [the page](https://example.com/p) …\n[output omitted]');
  assert.match(edit, /<div class="md-comment-head">Doc edit<\/div>/);
  assert.match(edit, /<strong>Status\.<\/strong> Loop 1 has started\. See <a class="md-link" href="https:\/\/example\.com\/p"/);
  assert.match(edit, /rest left out/);

  const reply = renderShipFact('[mcp__0f0f0f0f-1111-2222-3333-444444444444__create] {"container":{"id":"d1","kind":"project"},"object":"utterance","payload":{"value":{"body":"It\'s already there."}}}\n[output omitted]');
  assert.match(reply, /Comment posted in a doc<\/div><div class="md-comment-body"><div class="md-line">It&#39;s already there\.<\/div>/);

  const query = renderShipFact('[mcp__0f0f0f0f-1111-2222-3333-444444444444__query] {"container":{"id":"d1","kind":"project"},"object":"utterance","payload":{}}\n[output omitted]');
  assert.match(query, /Read a doc’s comments/);

  const early = renderShipFact('[mcp__0f0f0f0f-1111-2222-3333-444444444444__update] {"container":{"id":"d1","kind":"project"},"engine":"prose","payload":{"ops":[{"ifHash":"89c1","op":"replace","target":{"ids":["b1"]} …\n[omitted]');
  assert.match(early, /Edited a doc \(the text is past where the kept call was cut\)/);
  assert.doesNotMatch(visible(early), /ifHash/);
  assert.match(shared(early), /the call as written[\s\S]*ifHash/);

  // Another server's update tool, not Claude Docs: shown as a command.
  assert.match(renderShipFact('[mcp__github__update] {"issue":1}', 'tool'), /ship-cmd/);
});

test('an Agent launch shows its task and brief, not the status JSON', () => {
  const html = renderShipFact('[Agent] Round 3: size limit\n{"isAsync":true,"status":"async_launched","prompt":"## Idea\\n**fact size limit**"}', 'tool');
  assert.match(html, /Started a subagent: Round 3: size limit/);
  assert.match(html, /<div class="md-h2">Idea<\/div>/);
  assert.doesNotMatch(visible(html), /async_launched/);
  assert.match(shared(html), /async_launched/);
});

test('AskUserQuestion shows the question and the answer', () => {
  const html = renderShipFact('[AskUserQuestion] {"annotations":{},"answers":{"Where should it go?":"Back to pending","Keep \\"it\\"?":"Yes (Reco …\n[omitted]', 'tool');
  assert.match(html, /<div class="md-q">Where should it go\?<\/div><div class="md-a">→ Back to pending<\/div>/);
  assert.match(html, /<div class="md-q">Keep &quot;it&quot;\?<\/div><div class="md-a">→ Yes \(Reco<\/div>/);
  assert.match(html, /rest left out/);
});

test('a wrap-up and a plan show as text, not JSON', () => {
  const wrap = renderShipFact('[mcp__ccd_turn__wrap_up] {"actions":[{"label":"I\'ll set the key"},{"label":"Use subagents"}],"ask":"How should it authenticate?","blocked":true,"recap":"The pilot is **approved** …');
  assert.match(wrap, /<div class="md-q">How should it authenticate\?<\/div><ul class="md-list"><li>I&#39;ll set the key<\/li><li>Use subagents<\/li><\/ul>/);
  assert.match(wrap, /The pilot is <strong>approved<\/strong>/);

  const plan = renderShipFact('[mcp__ccd_turn__update_plan] {"items":[{"content":"Fix runner","status":"completed"},{"content":"Smoke <b>test</b>","status":"in_progress"},{"content":"Rerun …');
  onlyOurs(plan);
  assert.match(plan, /<li class="md-plan-completed"><span class="md-plan-mark">✓<\/span>Fix runner<\/li><li class="md-plan-in_progress"><span class="md-plan-mark">▸<\/span>Smoke &lt;b&gt;test&lt;\/b&gt;<\/li>/);
  assert.match(plan, /rest left out/);
});

test('a reply marker labels the reply; the quote is a blockquote', () => {
  const html = renderMarkdown('<!-- reply 1 -->\n> A gap: **nothing** checks it.\n> | a | b |\n> |---|---|\n> | 1 | 2 |\n\nBut this is expected.\n<!-- a <b>note</b> -->');
  onlyOurs(html);
  assert.match(html, /^<div class="md-note md-reply">Reply 1<\/div>\n<blockquote class="md-quote"><div class="md-line">A gap: <strong>nothing<\/strong> checks it\.<\/div>\n<div class="md-table-wrap">/);
  assert.match(html, /<\/blockquote>\n<div class="md-break"><\/div>\n<div class="md-line">But this is expected\.<\/div>/);
  assert.match(html, /<div class="md-note">a &lt;b&gt;note&lt;\/b&gt;<\/div>$/);
});

test('tab-separated rows render as a table, header first', () => {
  const html = renderMarkdown('> Measure\tQuestions\tKeyword strings\n> Covered by **retrieval**\t69.1%\t85.3%\n> Agreed\t24 of 25\n\nAfter.');
  onlyOurs(html);
  assert.match(html, /<blockquote class="md-quote"><div class="md-table-wrap"><table class="md-table"><thead><tr><th>Measure<\/th><th>Questions<\/th><th>Keyword strings<\/th><\/tr><\/thead>/);
  assert.match(html, /<tr><td>Covered by <strong>retrieval<\/strong><\/td><td>69\.1%<\/td><td>85\.3%<\/td><\/tr><tr><td>Agreed<\/td><td>24 of 25<\/td><td><\/td><\/tr>/);

  const corner = renderMarkdown('\tSmall\tLarge\nCandidates\tAll\tCapped');
  assert.match(corner, /<thead><tr><th><\/th><th>Small<\/th><th>Large<\/th><\/tr><\/thead><tbody><tr><td>Candidates<\/td><td>All<\/td><td>Capped<\/td><\/tr>/);
});

test('tab-indented lines and a single tabbed line are not tables', () => {
  assert.doesNotMatch(renderMarkdown('\tfirst indented\n\tsecond indented'), /<table/);
  assert.doesNotMatch(renderMarkdown('one\ttwo'), /<table/);
  assert.doesNotMatch(renderMarkdown('```\na\tb\nc\td\n```'), /<table/);
});

test('the server says what is a call: an imported paragraph is not one', () => {
  const html = renderShipFact('[notes] Deploys go out on **Tuesdays**.', 'tool', false);
  assert.doesNotMatch(html, /ship-cmd/);
  assert.match(html, /<strong>Tuesdays<\/strong>/);
  assert.match(renderShipFact('[gh] pr view 1', 'tool', true), /<span class="tool-label">gh<\/span>/);
});

test('a hand-back as a newer server ships it, tidied, is a report', () => {
  const call = renderShipFact('[SubagentHandback]\n## Done\n**All** passed.', 'tool', true);
  assert.match(call, /<div class="md-agent-head">Subagent report<\/div><div class="md-agent-body"><div class="md-h2">Done<\/div>/);
  assert.doesNotMatch(call, /ship-cmd|md-also/, 'nothing is left out, so no disclosure');

  const turn = renderShipFact('[Subagent hand-back]\n## Done\n**All** passed.', 'user', false);
  assert.match(turn, /<div class="md-agent-head">Subagent report<\/div><div class="md-agent-body"><div class="md-h2">Done<\/div>/);
});

test('every prose card discloses the call it was read from', () => {
  for (const [content, src] of [
    ['[ArtifactComments] {"action":"reply","text":"ok"}\n{"ok":true}', 'tool'],
    ['[mcp__0f0f0f0f-1111-2222-3333-444444444444__query] {"container":{"id":"d1","kind":"project"},"object":"utterance"}\nThe doc text.', 'tool'],
    ['[mcp__ccd_turn__update_plan] {"items":[{"content":"Fix","status":"completed"}],"merge":true}', 'tool'],
  ]) {
    const html = renderShipFact(content, src);
    assert.match(shared(html), /Also shared: the call as written/, content);
    assert.ok(shared(html).includes(content.split('\n').pop().replace(/"/g, '&quot;')), `${content}: its last line is disclosed`);
  }
});

test('a link stops at a citation and at set-aside code', () => {
  const cite = renderMarkdown('Docs are at https://example.com/docs⟦3⟧.');
  assert.match(cite, /<a class="md-link" href="https:\/\/example\.com\/docs"[^>]*>https:\/\/example\.com\/docs<\/a>⟦3⟧\./);
  const code = renderMarkdown('see https://example.com/a`x` and https://example.com/b[t](https://example.com/c)');
  assert.doesNotMatch(code, /\u0000/);
  assert.match(code, /href="https:\/\/example\.com\/a"[^>]*>https:\/\/example\.com\/a<\/a><code class="inline-code">x<\/code>/);
  assert.match(code, /href="https:\/\/example\.com\/c"[^>]*>t<\/a>/);
});

test('plain text renders line by line, as written', () => {
  assert.equal(renderMarkdown('one\n  two'), '<div class="md-line">one</div>\n<div class="md-line">  two</div>');
});

test('toolCall reads a collapsed tool fact', () => {
  assert.deepEqual(toolCall('[Bash] go test ./...\n[output omitted]', 'tool'),
    { tool: 'Bash', call: 'go test ./...', body: '', omitted: true });
  assert.deepEqual(toolCall('[Bash] git commit -F - <<EOF\nFix the thing\n\nBecause.\n[output omitted]'),
    { tool: 'Bash', call: 'git commit -F - <<EOF', body: 'Fix the thing\n\nBecause.', omitted: true });
  assert.deepEqual(toolCall('[mcp__docs__update] {"doc":"plan"}\n{"ok":true}'),
    { tool: 'mcp__docs__update', call: '{"doc":"plan"}', body: '{"ok":true}', omitted: false });
});

test('a tool output redacted to [omitted] counts as left out', () => {
  assert.deepEqual(toolCall('[Write] notes.md\n[omitted]', 'tool'), { tool: 'Write', call: 'notes.md', body: '', omitted: true });
});

test('toolCall leaves prose alone', () => {
  assert.equal(toolCall('[x] done\n[ ] todo'), null, 'a task box is not a call');
  assert.equal(toolCall('[omitted]\n1. **Install** it'), null, 'a redaction marker is not a call');
  assert.equal(toolCall('[omitted] the rest'), null, 'nor with text after it');
  assert.notEqual(toolCall('[omitted]', 'tool'), null, 'a tool source is taken at its word');
  assert.equal(toolCall('Step 2 passes the gate.'), null);
  assert.equal(toolCall('[Bash] looks like a call', 'user'), null, 'a known non-tool source wins');
});

test('renderShipFact shows a tool call as a command, its output apart', () => {
  const html = renderShipFact('[Bash] echo "<b>hi</b>"\n{"a":1}', 'tool');
  onlyOurs(html);
  assert.match(html, /<span class="tool-label">Bash<\/span><code class="ship-cmd ship-cmd-shell">echo &quot;&lt;b&gt;hi&lt;\/b&gt;&quot;<\/code>/);
  assert.match(html, /<pre class="ship-tool-body">\{\n  &quot;a&quot;: 1\n\}<\/pre>/);
  assert.doesNotMatch(html, /ship-omitted/);

  const collapsed = renderShipFact('[Read] /home/user/notes.md\n[output omitted]');
  assert.match(collapsed, /<code class="ship-cmd">\/home\/user\/notes\.md<\/code>/);
  assert.match(collapsed, /<div class="ship-omitted">output omitted<\/div>/);
});

test('renderShipFact renders any other fact as Markdown', () => {
  const html = renderShipFact('| a |\n|---|\n| 1 |', 'llm');
  assert.match(html, /^<div class="md-body"><div class="md-table-wrap"><table/);
});

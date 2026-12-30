// The fact page's tool calls: runs of them folded into one line, and
// reading on through a session until there is something besides them to
// show. Loaded by index.html before app.js; also require()d by the Node
// tests in ../jstest.
(function (root, factory) {
  const api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.shmemToolBlocks = api;
})(typeof self !== 'undefined' ? self : this, function () {
  'use strict';

  const BATCH = 50;   // facts per further read, the most the server gives
  const ENOUGH = 200; // stop reading on once this many are in hand
  const NAMED = 3;    // tools a block's line names before "+n more"

  const isTool = f => f.speaker === 'tool';

  // group splits one side's facts, oldest first, into { fact } and
  // { key, calls }: two or more tool calls in a row. The key is the call
  // nearest the linked fact, which stays put as the block grows outward.
  function group(facts, side) {
    const out = [];
    let run = [];
    const flush = () => {
      if (run.length > 1) out.push({ key: run[side === 'before' ? run.length - 1 : 0].id, calls: run });
      else if (run.length) out.push({ fact: run[0] });
      run = [];
    };
    for (const f of facts) {
      if (isTool(f)) {
        run.push(f);
        continue;
      }
      flush();
      out.push({ fact: f });
    }
    flush();
    return out;
  }

  // toolName reads the tool from a captured call's text, "[Bash] ls": an
  // MCP tool's without its server ("mcp__github__get_issue"). '' when the
  // text names none.
  function toolName(content) {
    const m = /^\[([^\]\n]{1,100})\]/.exec(content || '');
    return m ? m[1].replace(/^mcp__.*?__(?=.)/, '') : '';
  }

  // toolCounts is the block's tools, most used first: "Bash 9, Read 3".
  function toolCounts(calls) {
    const counts = new Map();
    for (const c of calls) {
      const name = toolName(c.content);
      if (name) counts.set(name, (counts.get(name) || 0) + 1);
    }
    const all = [...counts].sort((a, b) => b[1] - a[1]);
    const text = all.slice(0, NAMED).map(([name, n]) => `${name} ${n}`).join(', ');
    return all.length > NAMED ? `${text}, +${all.length - NAMED} more` : text;
  }

  // timeSpan is when the block ran: "May 4, 2026, 9:06 – 9:18 AM".
  function timeSpan(calls) {
    const at = calls.map(c => new Date(c.created)).filter(d => d.getTime() > 0);
    if (!at.length) return '';
    return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).formatRange(at[0], at[at.length - 1]);
  }

  // readOn reads outward from a page of one side, { facts, more }, while
  // it holds nothing but tool calls, so there is always some conversation
  // to show unless the session ends or ENOUGH facts go by first.
  // read(id, side, limit) resolves to the next { facts, more } past id. A
  // failed read ends it with what is in hand; more stays true to retry.
  async function readOn(page, side, read) {
    let { facts, more } = page;
    while (more && facts.length && facts.length < ENOUGH && facts.every(isTool)) {
      let next;
      try {
        next = await read(facts[side === 'before' ? 0 : facts.length - 1].id, side, BATCH);
      } catch (e) {
        break;
      }
      facts = side === 'before' ? next.facts.concat(facts) : facts.concat(next.facts);
      more = next.more && next.facts.length > 0;
    }
    return { facts, more };
  }

  return { group, toolName, toolCounts, timeSpan, readOn, BATCH, ENOUGH };
});

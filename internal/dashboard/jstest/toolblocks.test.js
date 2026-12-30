// Tests for the fact page's tool-call blocks (static/toolblocks.js).
// Run with: node --test 'internal/dashboard/jstest/*.test.js'
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const path = require('node:path');
const { group, toolName, toolCounts, timeSpan, readOn, BATCH, ENOUGH } = require(path.join(__dirname, '..', 'static', 'toolblocks.js'));

// facts makes one per letter: t is a tool call, u the user, a the agent.
const speakers = { t: 'tool', u: 'user', a: 'llm' };
const facts = s => [...s].map((c, i) => ({ id: `${i}`, speaker: speakers[c], content: `[Bash] ${i}` }));
const shape = blocks => blocks.map(b => (b.calls ? `${b.calls.length}@${b.key}` : b.fact.id));

test('two or more tool calls in a row are a block; one alone is not', () => {
  assert.deepEqual(shape(group(facts('utatttu'), 'before')), ['0', '1', '2', '3@5', '6']);
  assert.deepEqual(shape(group(facts('tt'), 'after')), ['2@0']);
  assert.deepEqual(group([], 'after'), []);
});

test("a block's key is the call nearest the linked fact, so it survives growing", () => {
  const all = facts('uttttt');
  assert.equal(group(all.slice(3), 'before')[0].key, group(all, 'before')[1].key);
  const later = facts('tttttu');
  assert.equal(group(later.slice(0, 2), 'after')[0].key, group(later, 'after')[0].key);
});

test('tools are named from the captured text, MCP ones without their server', () => {
  assert.equal(toolName('[Bash] ls\nout'), 'Bash');
  assert.equal(toolName('[mcp__github__get_issue] {}'), 'get_issue');
  assert.equal(toolName('[mcp__a_b__c__d]'), 'c__d');
  assert.equal(toolName('no tool here'), '');
  assert.equal(toolName(undefined), '');
});

test('counts come most used first, the rest summed up', () => {
  const calls = ['Read', 'Bash', 'Bash', 'Edit', 'Grep', 'Glob'].map(t => ({ content: `[${t}] x` }));
  assert.equal(toolCounts(calls), 'Bash 2, Read 1, Edit 1, +2 more');
  assert.equal(toolCounts([{ content: 'plain' }]), '');
});

test('a span needs a time; a missing one is left out', () => {
  assert.equal(timeSpan([{}, { created: '0001-01-01T00:00:00Z' }]), '');
  // Built from local parts: the span is shown in the reader's own zone.
  const at = min => ({ created: new Date(2026, 4, 4, 12, min).toISOString() });
  assert.match(timeSpan([at(6), at(18)]), /06.*18/);
});

// session serves reads of a whole session, counting them.
function session(s) {
  const all = facts(s);
  const calls = [];
  const read = async (id, side, limit) => {
    calls.push(limit);
    const i = Number(id);
    const got = side === 'before' ? all.slice(Math.max(0, i - limit), i) : all.slice(i + 1, i + 1 + limit);
    return { facts: got, more: side === 'before' ? i > limit : i + 1 + limit < all.length };
  };
  return { all, calls, read };
}

test('reads on through tool calls, either way, until something else', async () => {
  const back = session('ua' + 't'.repeat(70));
  const before = await readOn({ facts: back.all.slice(62), more: true }, 'before', back.read);
  assert.deepEqual(before.facts, back.all);
  assert.equal(before.more, false);
  assert.deepEqual(back.calls, [BATCH, BATCH]);

  const on = session('t'.repeat(30) + 'a' + 't'.repeat(60));
  const after = await readOn({ facts: on.all.slice(0, 10), more: true }, 'after', on.read);
  assert.equal(after.facts.length, 60);
  assert.equal(after.more, true);
  assert.equal(on.calls.length, 1);
});

test('reads no further when there is conversation, or no more', async () => {
  const s = session('ut'.repeat(20));
  await readOn({ facts: s.all.slice(20), more: true }, 'before', s.read);
  await readOn({ facts: facts('ttt'), more: false }, 'before', s.read);
  await readOn({ facts: [], more: true }, 'before', s.read);
  assert.equal(s.calls.length, 0);
});

test('stops at the limit, with more to ask for', async () => {
  const s = session('t'.repeat(1000));
  const got = await readOn({ facts: s.all.slice(990), more: true }, 'before', s.read);
  assert.equal(got.more, true);
  assert.ok(got.facts.length >= ENOUGH && got.facts.length < ENOUGH + BATCH);
});

test('a failed read keeps what is in hand; an empty one ends it', async () => {
  const page = { facts: facts('ttt'), more: true };
  assert.deepEqual(await readOn(page, 'before', async () => { throw new Error('down'); }), page);
  assert.deepEqual(await readOn(page, 'before', async () => ({ facts: [], more: true })), { facts: page.facts, more: false });
});

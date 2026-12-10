// Tests for the share preview's Pretty switches (static/prettyprint.js).
// Run with: node --test 'internal/dashboard/jstest/*.test.js'
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const path = require('node:path');
const { createShipPretty, KEY, PAGE_CLASS, ON_CLASS, OFF_CLASS, READY_CLASS } = require(path.join(__dirname, '..', 'static', 'prettyprint.js'));
const { renderShipFact } = require(path.join(__dirname, '..', 'static', 'markdown.js'));

// A DOM just big enough for the controller: elements with classes,
// attributes, children and innerHTML, found by ".class" selectors (a
// comma between them means either).
class El {
  constructor(cls) {
    this.classes = new Set(cls ? cls.split(' ') : []);
    this.attrs = {};
    this.children = [];
    this.isConnected = true;
    this.html = '';
    const self = this;
    this.classList = {
      add: (...c) => c.forEach(x => self.classes.add(x)),
      remove: (...c) => c.forEach(x => self.classes.delete(x)),
      contains: c => self.classes.has(c),
      toggle: (c, on) => (on ? self.classes.add(c) : self.classes.delete(c)),
    };
  }
  append(...kids) { this.children.push(...kids); return this; }
  set innerHTML(h) { this.html = h; }
  get innerHTML() { return this.html; }
  getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  *walk() { for (const c of this.children) { yield c; yield* c.walk(); } }
  querySelectorAll(sel) {
    const want = sel.split(',').map(s => s.trim().replace(/^\./, ''));
    return [...this.walk()].filter(e => want.some(c => e.classes.has(c)));
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
}

// A preview box as showShipPreview draws it: each fact with its switch,
// an empty rendered view, and the raw text.
function previewBox(n, tag = 'f') {
  const box = new El('ship-preview');
  const facts = [];
  for (let i = 0; i < n; i++) {
    const sw = new El('pretty-switch ship-pretty');
    sw.setAttribute('aria-checked', 'false');
    box.append(new El('ship-fact').append(new El('ship-fact-head').append(sw), new El('ship-rendered'), new El('ship-raw')));
    facts.push({ id: `${tag}${i}`, content: `**${tag}${i}**`, source: 'llm' });
  }
  return { box, facts, els: box.querySelectorAll('.ship-fact') };
}

const memStorage = (init = {}) => {
  const m = { ...init };
  return { getItem: k => (k in m ? m[k] : null), setItem: (k, v) => { m[k] = v; }, m };
};

// setup builds a controller over a container, with a manual idle queue
// (drain runs it) and no IntersectionObserver unless one is given.
function setup(opts = {}) {
  const idleQ = [];
  const renders = [];
  const ctl = createShipPretty({
    storage: opts.storage || (() => memStorage()),
    render: f => { renders.push(f.id); return `<b>${f.id}</b>`; },
    Observer: opts.Observer || null,
    idle: cb => idleQ.push(cb),
    now: () => 0,
  });
  const root = new El('section');
  const pageSwitch = new El('pretty-switch');
  ctl.attach(root, pageSwitch);
  const drain = () => { while (idleQ.length) idleQ.shift()({ timeRemaining: () => 50 }); };
  return { ctl, root, pageSwitch, renders, drain, idleQ };
}

const checked = el => el.querySelector('.ship-pretty').getAttribute('aria-checked');
const shownPretty = (el, root) => el.classes.has(READY_CLASS) && (el.classes.has(ON_CLASS) || (!el.classes.has(OFF_CLASS) && root.classes.has(PAGE_CLASS)));

test('by default the page is raw and nothing is rendered', () => {
  const { ctl, root, pageSwitch, renders, drain } = setup();
  const { box, facts, els } = previewBox(3);
  root.append(box);
  ctl.adopt(box, facts);
  drain();
  assert.equal(ctl.page, false);
  assert.equal(root.classes.has(PAGE_CLASS), false);
  assert.equal(pageSwitch.getAttribute('aria-checked'), 'false');
  els.forEach(el => assert.equal(checked(el), 'false'));
  assert.deepEqual(renders, []);
});

test('a fact switch renders that fact once, and caches it', () => {
  const { ctl, root, renders } = setup();
  const { box, facts, els } = previewBox(2);
  root.append(box);
  ctl.adopt(box, facts);
  assert.equal(ctl.toggleFact(els[0]), true);
  assert.ok(els[0].classes.has(ON_CLASS));
  assert.equal(checked(els[0]), 'true');
  assert.ok(shownPretty(els[0], root));
  assert.equal(els[0].querySelector('.ship-rendered').innerHTML, '<b>f0</b>');
  assert.equal(checked(els[1]), 'false');
  assert.equal(ctl.toggleFact(els[0]), false);
  assert.equal(els[0].classes.has(ON_CLASS), false, 'back to the page setting: no override left');
  ctl.toggleFact(els[0]);
  assert.deepEqual(renders, ['f0'], 'rendered once');
});

test('the page switch flips one class, and resets every override', () => {
  const { ctl, root, pageSwitch, renders, drain } = setup();
  const { box, facts, els } = previewBox(4);
  root.append(box);
  ctl.adopt(box, facts);
  ctl.toggleFact(els[1]); // overridden on while the page is raw
  assert.equal(ctl.flipPage(), true);
  assert.ok(root.classes.has(PAGE_CLASS));
  assert.equal(pageSwitch.getAttribute('aria-checked'), 'true');
  els.forEach(el => assert.equal(el.classes.has(ON_CLASS) || el.classes.has(OFF_CLASS), false));
  drain();
  els.forEach(el => { assert.equal(checked(el), 'true'); assert.ok(shownPretty(el, root)); });
  assert.deepEqual(renders.sort(), ['f0', 'f1', 'f2', 'f3'], 'each rendered once; f1 reused its cache');

  // Off one fact while the page is pretty, then flip the page: the
  // override goes, and every fact is raw.
  ctl.toggleFact(els[2]);
  assert.ok(els[2].classes.has(OFF_CLASS));
  assert.equal(checked(els[2]), 'false');
  assert.equal(ctl.flipPage(), false);
  drain();
  assert.equal(root.classes.has(PAGE_CLASS), false);
  els.forEach(el => { assert.equal(el.classes.has(OFF_CLASS), false); assert.equal(checked(el), 'false'); assert.equal(shownPretty(el, root), false); });

  // Flipping back on renders nothing new.
  ctl.flipPage();
  drain();
  assert.equal(renders.length, 4);
});

test('a preview that loads later follows the page setting', () => {
  const { ctl, root, renders, drain } = setup();
  ctl.flipPage();
  drain();
  const { box, facts, els } = previewBox(2, 'late');
  root.append(box);
  ctl.adopt(box, facts);
  drain();
  els.forEach(el => { assert.equal(checked(el), 'true'); assert.ok(shownPretty(el, root)); });
  assert.deepEqual(renders, ['late0', 'late1']);
});

test('the page setting survives a redraw, and is saved when it can be', () => {
  const store = memStorage();
  const { ctl } = setup({ storage: () => store });
  ctl.flipPage();
  assert.equal(store.m[KEY], '1');
  // Refresh redraws the page: a new container takes the setting.
  const root2 = new El('section');
  const sw2 = new El('pretty-switch');
  ctl.attach(root2, sw2);
  assert.ok(root2.classes.has(PAGE_CLASS));
  assert.equal(sw2.getAttribute('aria-checked'), 'true');
  // A fresh controller (a reload) reads it back.
  assert.equal(setup({ storage: () => store }).ctl.page, true);
});

test('blocked storage leaves the page raw and the switch working', () => {
  const boom = () => { throw new Error('SecurityError'); };
  const { ctl, root } = setup({ storage: boom });
  assert.equal(ctl.page, false);
  assert.equal(ctl.flipPage(), true);
  assert.ok(root.classes.has(PAGE_CLASS));
  const throwing = { getItem: boom, setItem: boom };
  const { ctl: c2 } = setup({ storage: () => throwing });
  assert.equal(c2.page, false);
  assert.equal(c2.flipPage(), true);
});

test('with an observer, a flip renders only facts on screen; idle time does the rest', () => {
  let observer;
  class FakeIO {
    constructor(cb) { this.cb = cb; this.seen = []; observer = this; }
    observe(el) { this.seen.push(el); }
    disconnect() {}
  }
  const { ctl, root, renders, drain, idleQ } = setup({ Observer: FakeIO });
  const { box, facts, els } = previewBox(100);
  root.append(box);
  ctl.adopt(box, facts);
  assert.equal(observer.seen.length, 100);
  observer.cb(els.slice(0, 3).map(target => ({ target, isIntersecting: true })));
  assert.deepEqual(renders, [], 'raw page: being seen renders nothing');
  ctl.flipPage();
  assert.deepEqual(renders, ['f0', 'f1', 'f2'], 'the flip renders the facts on screen, no more');
  assert.equal(idleQ.length, 1);
  drain();
  assert.equal(renders.length, 100);
  els.forEach(el => assert.equal(checked(el), 'true'));
});

test('an idle pass stops at its deadline and picks up later', () => {
  // An observer that never reports: nothing counts as on screen, so a
  // preview loaded while the page is pretty renders in idle time only.
  const { ctl, root, renders, idleQ, drain } = setup({ Observer: class { observe() {} disconnect() {} } });
  ctl.flipPage();
  drain();
  const { box, facts } = previewBox(3, 'late');
  root.append(box);
  ctl.adopt(box, facts);
  assert.deepEqual(renders, []);
  const tight = { timeRemaining: () => 0 };
  idleQ.shift()(tight);
  assert.equal(renders.length, 1, 'one fact per pass at a spent deadline');
  idleQ.shift()(tight);
  idleQ.shift()(tight);
  assert.deepEqual(renders, ['late0', 'late1', 'late2']);
  assert.equal(idleQ.length, 0);
});

// Timing: a page-wide flip over ~100 nominations of realistic size, all
// on screen (no observer), so the flip renders every fact itself. This
// is the worst case for the first flip; in the browser only the facts
// on screen render then. Later flips reuse the cache.
test('timing: page flips over 100 nominations', () => {
  const para = 'The retry loop backs off **exponentially** after a `429`; see the table below.\n\n| step | ms |\n|---|---:|\n| 1 | 200 |\n| 2 | 400 |\n\n- first point\n- second point with `code`\n\n```go\nfor i := 0; i < n; i++ {\n\tsleep(i)\n}\n```\n';
  const ctl = createShipPretty({
    storage: () => null,
    render: f => renderShipFact(f.content, f.source, f.call),
    idle: () => {},
  });
  const root = new El('section');
  ctl.attach(root, new El('pretty-switch'));
  for (let n = 0; n < 100; n++) {
    const { box, facts } = previewBox(3, `n${n}-`);
    facts.forEach(f => { f.content = para.repeat(2); });
    root.append(box);
    ctl.adopt(box, facts);
  }
  const t = () => process.hrtime.bigint();
  const ms = (a, b) => Number(b - a) / 1e6;
  const t0 = t(); ctl.flipPage(); const t1 = t();
  ctl.flipPage(); const t2 = t();
  ctl.flipPage(); const t3 = t();
  console.log(`# pretty timing: first on (300 facts rendered) ${ms(t0, t1).toFixed(2)} ms; off ${ms(t1, t2).toFixed(2)} ms; on again, cached ${ms(t2, t3).toFixed(2)} ms`);
});

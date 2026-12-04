// The share preview's Pretty switches: whether each fact shows its raw
// text (what ships, the default) or its rendered Markdown. Loaded by
// index.html before app.js; also require()d by the Node tests in
// ../jstest.
//
// State lives in three places, so that flipping a switch is cheap:
//   - the page setting: one class (PAGE_CLASS) on the container, a
//     module variable here, and localStorage when it can be written;
//   - a per-fact override: ON_CLASS or OFF_CLASS on the fact, present
//     only while the fact differs from the page setting;
//   - the rendered Markdown: made the first time a fact is shown pretty,
//     cached per fact, and marked READY_CLASS. Until then CSS keeps the
//     raw text on screen.
// CSS picks raw or pretty from those classes, so the page switch never
// walks every fact. What does need each fact (its switch's aria-checked,
// and rendering facts the reader hasn't reached) happens afterwards: at
// once for facts on screen, in idle time for the rest.
(function (root, factory) {
  const api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  else root.shmemPretty = api;
})(typeof self !== 'undefined' ? self : this, function () {
  'use strict';

  const KEY = 'shmem.dashboard.sharePretty';
  const PAGE_CLASS = 'ship-pretty-page';
  const ON_CLASS = 'ship-pretty-on';
  const OFF_CLASS = 'ship-pretty-off';
  const READY_CLASS = 'md-ready';

  // createShipPretty makes the controller. Its options are the page's
  // services, passed in so the tests can stand in for them:
  //   storage():  localStorage (may throw, or return null)
  //   render(f):  a fact's rendered HTML, from the preview's fact object
  //   Observer:   IntersectionObserver, or null to treat every fact as
  //               on screen
  //   idle(cb):   runs cb(deadline) when the page is idle
  //   now():      a clock in milliseconds, for the idle budget
  function createShipPretty(opts) {
    const storage = opts.storage || (() => null);
    const render = opts.render;
    const Observer = opts.Observer || null;
    const idle = opts.idle || (cb => setTimeout(cb, 16));
    const now = opts.now || (() => Date.now());

    let page = false;
    try {
      const s = storage();
      page = !!s && s.getItem(KEY) === '1';
    } catch (e) { /* storage blocked: start raw */ }

    let rootEl = null;
    let pageSwitch = null;
    let io = null;
    const dataOf = new WeakMap(); // fact element -> preview fact object
    const htmlOf = new WeakMap(); // preview fact object -> rendered HTML
    const visible = new Set();    // fact elements on or near the screen

    function save() {
      try {
        const s = storage();
        if (s) s.setItem(KEY, page ? '1' : '0');
      } catch (e) { /* not saved; the module variable still holds it */ }
    }

    // isPretty: a fact's override if it has one, else the page setting.
    function isPretty(fact) {
      if (fact.classList.contains(ON_CLASS)) return true;
      if (fact.classList.contains(OFF_CLASS)) return false;
      return page;
    }

    function syncSwitch(fact, on) {
      const sw = fact.querySelector('.ship-pretty');
      if (sw && sw.getAttribute('aria-checked') !== String(on)) sw.setAttribute('aria-checked', String(on));
    }

    // ensureRendered renders a fact's Markdown once; the HTML is cached
    // on the preview's fact object, which outlives a re-drawn card.
    function ensureRendered(fact) {
      if (fact.classList.contains(READY_CLASS)) return;
      const f = dataOf.get(fact);
      if (!f) return;
      let html = htmlOf.get(f);
      if (html === undefined) {
        html = render(f);
        htmlOf.set(f, html);
      }
      fact.querySelector('.ship-rendered').innerHTML = html;
      fact.classList.add(READY_CLASS);
    }

    // settle brings one fact in line with its state: its switch's
    // aria-checked, and its Markdown if it is shown pretty.
    function settle(fact) {
      const on = isPretty(fact);
      syncSwitch(fact, on);
      if (on) ensureRendered(fact);
    }

    // The idle queue: facts to settle, or every fact under the container
    // (after a page flip). A flip restarts it.
    let queue = [];
    let qi = 0;
    let queueAll = false;
    let scheduled = false;
    const IDLE_BUDGET = 8; // ms, when the scheduler gives no deadline

    function schedule() {
      if (scheduled) return;
      scheduled = true;
      idle(pump);
    }

    function pump(deadline) {
      scheduled = false;
      if (queueAll) {
        queueAll = false;
        queue = rootEl ? Array.from(rootEl.querySelectorAll('.ship-fact')) : [];
        qi = 0;
      }
      const t0 = now();
      const left = () => deadline && typeof deadline.timeRemaining === 'function'
        ? deadline.timeRemaining() > 1
        : now() - t0 < IDLE_BUDGET;
      while (qi < queue.length) {
        const fact = queue[qi++];
        if (fact.isConnected !== false) settle(fact);
        if (!left()) break;
      }
      if (qi < queue.length) schedule();
      else { queue = []; qi = 0; }
    }

    function onSeen(entries) {
      entries.forEach(en => {
        if (!en.isIntersecting) { visible.delete(en.target); return; }
        visible.add(en.target);
        settle(en.target);
      });
    }

    // attach takes the container that holds every preview, and the page
    // switch. The sharing page calls it each time it draws (Refresh too):
    // the setting carries over from the module variable.
    function attach(container, sw) {
      rootEl = container;
      pageSwitch = sw || null;
      if (io) io.disconnect();
      visible.clear();
      queue = []; qi = 0; queueAll = false;
      io = Observer ? new Observer(onSeen, { rootMargin: '300px' }) : null;
      container.classList.toggle(PAGE_CLASS, page);
      if (pageSwitch) pageSwitch.setAttribute('aria-checked', String(page));
    }

    // adopt takes a preview just drawn into box: its .ship-fact elements,
    // in order, and the preview's fact objects. A fact drawn while the
    // page is pretty follows it.
    function adopt(box, facts) {
      const els = Array.from(box.querySelectorAll('.ship-fact'));
      els.forEach((el, i) => {
        if (facts[i]) dataOf.set(el, facts[i]);
        syncSwitch(el, page);
        if (io) io.observe(el);
        else visible.add(el);
      });
      if (page) {
        if (!io) els.forEach(ensureRendered);
        else { queue.push(...els); schedule(); }
      }
    }

    // flipPage turns the page setting over and drops every override.
    // The synchronous part is one class on the container, the few facts
    // that had an override, and the facts on screen.
    function flipPage() {
      page = !page;
      save();
      if (pageSwitch) pageSwitch.setAttribute('aria-checked', String(page));
      if (!rootEl) return page;
      rootEl.classList.toggle(PAGE_CLASS, page);
      rootEl.querySelectorAll(`.${ON_CLASS}, .${OFF_CLASS}`).forEach(f => {
        f.classList.remove(ON_CLASS, OFF_CLASS);
      });
      visible.forEach(f => {
        if (f.isConnected === false) visible.delete(f);
        else settle(f);
      });
      queue = []; qi = 0; queueAll = true;
      schedule();
      return page;
    }

    // toggleFact flips one fact. Its override is kept only while it
    // differs from the page setting.
    function toggleFact(fact) {
      const on = !isPretty(fact);
      fact.classList.remove(ON_CLASS, OFF_CLASS);
      if (on !== page) fact.classList.add(on ? ON_CLASS : OFF_CLASS);
      settle(fact);
      return on;
    }

    return {
      get page() { return page; },
      attach, adopt, flipPage, toggleFact, isPretty,
    };
  }

  return { createShipPretty, KEY, PAGE_CLASS, ON_CLASS, OFF_CLASS, READY_CLASS };
});

(function () {
  'use strict';

  const $ = (sel, ctx) => (ctx || document).querySelector(sel);
  // esc, renderMarkdown and renderShipFact live in markdown.js.
  const { esc, renderMarkdown, renderShipFact } = window.shmemMarkdown;
  const toolBlocks = window.shmemToolBlocks;
  // The share preview's Pretty switches (prettyprint.js). The page
  // setting lives in this controller, so it survives Refresh.
  const shipPretty = window.shmemPretty.createShipPretty({
    storage: () => window.localStorage,
    render: f => renderShipFact(f.content, f.source, f.call),
    Observer: window.IntersectionObserver || null,
    idle: cb => (window.requestIdleCallback ? window.requestIdleCallback(cb, { timeout: 500 }) : setTimeout(cb, 16)),
    now: () => performance.now(),
  });

  // "5 memories shared here", or "12 memories shared here, in 4 shares"
  // when some shares carry several memories. An older server sends no
  // memory count, so only the shares are counted.
  const sharedSummary = (shares, memories) => {
    const n = (k, one, many) => `${k} ${k === 1 ? one : many}`;
    if (!memories) return `${n(shares, 'share', 'shares')} here`;
    const head = `${n(memories, 'memory', 'memories')} shared here`;
    return memories === shares ? head : `${head}, in ${n(shares, 'share', 'shares')}`;
  };
  const $$ = (sel, ctx) => [...(ctx || document).querySelectorAll(sel)];

  let currentProject = '';

  // --- API ---

  async function api(path, opts) {
    const sep = path.includes('?') ? '&' : '?';
    const url = currentProject ? `${path}${sep}project=${encodeURIComponent(currentProject)}` : path;
    const res = await fetch(url, opts);
    return res.json();
  }

  // The store is read and changed through /v1, the operations a server
  // offers too. Their errors are {error: {code, message}}; the pages
  // read error as text, so it is flattened here (the code stays in
  // error_code).
  async function v1(path, body) {
    const opts = body === undefined ? undefined
      : { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) };
    const data = await fetch(path, opts).then(r => r.json());
    if (data && data.error && typeof data.error === 'object') {
      data.error_code = data.error.code;
      data.error = data.error.message || data.error.code || 'Error';
    }
    return data;
  }

  // The project picker's scope, as a read's arguments and as a query.
  // No project means every project, not the one this process runs in.
  const projectScope = () => (currentProject ? { project: currentProject } : { all_projects: true });
  const projectQuery = extra => {
    const q = new URLSearchParams(extra || {});
    if (currentProject) q.set('project', currentProject);
    const str = q.toString();
    return str ? `?${str}` : '';
  };

  // The latest facts in the picker's scope: a recall with no query.
  const latestFacts = n => v1('/v1/recall', { query: '', max_facts: n, token_budget: 1000000, ...projectScope() });

  // The picker's projects: this store's own, then the shared projects
  // it holds copies of.
  async function loadProjects() {
    const [own, shared] = await Promise.all([v1('/v1/projects'), v1('/v1/shared-projects')]);
    const list = (own.projects || []).map(p => ({
      name: p.name, fact_count: p.facts || 0, description: p.description || '', is_current: !!p.current,
    }));
    (shared.projects || []).forEach(p => {
      if (!list.some(x => x.name === p.project)) {
        list.push({ name: p.project, fact_count: p.facts || 0, description: 'Shared with you', is_current: false });
      }
    });
    return list;
  }

  // --- Router ---

  const pages = { overview, activity, insights, users, search, ask, projects, prune, sharing, history: historyPage };

  function route() {
    const hash = location.hash.replace('#/', '') || 'overview';
    // #/fact/<id> is a fact's permalink: it opens that fact on its own.
    if (hash.startsWith('fact/')) {
      $$('.nav-link').forEach(a => a.classList.remove('active'));
      factPage(decodeURIComponent(hash.slice('fact/'.length)));
      return;
    }
    const page = Object.hasOwn(pages, hash) ? pages[hash] : overview;
    $$('.nav-link').forEach(a => a.classList.toggle('active', a.dataset.page === hash));
    page();
  }

  window.addEventListener('hashchange', route);
  // Clicking the tab you are on loads it again: the hash doesn't change,
  // so nothing else would.
  document.addEventListener('click', e => {
    const link = e.target.closest && e.target.closest('.nav-link');
    if (link && link.getAttribute('href') === (location.hash || '#/')) route();
  });

  // --- Init ---

  async function init() {
    // shmem dashboard --project opens the page scoped to a project.
    currentProject = new URLSearchParams(location.search).get('project') || '';
    // Say whose memory this is and which server it syncs with, so two
    // dashboards open side by side can be told apart.
    const account = await v1('/v1/account');
    const who = [account.account, account.server].filter(Boolean).join(' · ');
    if (who) {
      const el = $('#whoami');
      el.textContent = who;
      el.title = 'The account and server this dashboard reads';
      el.hidden = false;
    }

    const data = { projects: await loadProjects() };
    const sel = $('#project-select');
    sel.innerHTML = '';

    // "All projects" is the default — mirrors `shmem ask`, which queries
    // the unified DB across every tag. value="" means no project filter.
    const totalFacts = (data.projects || []).reduce((s, p) => s + (p.fact_count || 0), 0);
    const allOpt = document.createElement('option');
    allOpt.value = '';
    allOpt.textContent = `All projects (${totalFacts})`;
    if (currentProject === '') allOpt.selected = true;
    sel.appendChild(allOpt);

    (data.projects || []).forEach(p => {
      const opt = document.createElement('option');
      opt.value = p.name;
      opt.textContent = p.name + (p.is_current ? ' *' : '') + ` (${p.fact_count})`;
      if (p.name === currentProject) opt.selected = true;
      sel.appendChild(opt);
    });
    sel.addEventListener('change', () => { currentProject = sel.value; route(); });
    route();
  }

  document.addEventListener('DOMContentLoaded', init);

  // --- Pages ---

  async function overview() {
    const app = $('#app');
    app.innerHTML = '<div class="spinner"></div>';
    const [stats, sources, recent, projectList] = await Promise.all([
      v1(`/v1/stats${projectQuery({ days: 90, authors: true })}`), v1(`/v1/sources${projectQuery()}`), latestFacts(10), loadProjects(),
    ]);
    const data = {
      fact_count: stats.facts,
      user_count: new Set((stats.authors || []).map(a => a.caller_user).filter(u => u && u !== '(unknown)')).size,
      project_count: projectList.length,
      activity: stats.activity || [],
      recent: recent.facts,
    };
    const src = sources.sources || {};
    const total = (src.user || 0) + (src.llm || 0) + (src.tool || 0);

    app.innerHTML = `
      <div class="cards">
        <div class="card"><div class="value">${data.fact_count || 0}</div><div class="label">Facts</div></div>
        <div class="card"><div class="value">${data.user_count || 0}</div><div class="label">Users</div></div>
        <div class="card"><div class="value">${data.project_count || 0}</div><div class="label">Projects</div></div>
        <div class="card"><div class="value">${src.llm || 0}</div><div class="label">LLM</div></div>
      </div>
      <div class="section">
        <h2>Sources</h2>
        ${sourceBar(src, total)}
      </div>
      <div class="section">
        <h2>Activity (90 days)</h2>
        <div id="mini-heatmap"></div>
      </div>
      <div class="section">
        <h2>Recent facts</h2>
        <div class="fact-list" id="recent-facts"></div>
      </div>`;

    renderHeatmap($('#mini-heatmap'), data.activity || [], 90);
    renderFactList($('#recent-facts'), data.recent || []);
  }

  async function activity() {
    const app = $('#app');
    app.innerHTML = '<div class="spinner"></div>';
    const [stats, recent] = await Promise.all([v1(`/v1/stats${projectQuery({ days: 90 })}`), latestFacts(20)]);
    const data = { activity: stats.activity || [], recent: recent.facts };

    app.innerHTML = `
      <div class="section">
        <h2>Contribution heatmap (90 days)</h2>
        <div id="heatmap"></div>
      </div>
      <div class="section">
        <h2>Daily fact count</h2>
        <div id="bar-chart"></div>
      </div>
      <div class="section">
        <h2>Recent facts</h2>
        <div class="fact-list" id="recent-facts"></div>
      </div>`;

    renderHeatmap($('#heatmap'), data.activity || [], 90);
    renderBarChart($('#bar-chart'), data.activity || []);
    renderFactList($('#recent-facts'), data.recent || []);
  }

  let insightsDays = 7;

  async function insights() {
    const app = $('#app');
    app.innerHTML = '<div class="spinner"></div>';
    const data = await api(`/api/insights?days=${insightsDays}`);

    app.innerHTML = `
      <div class="insights-controls">
        <button class="range-btn ${insightsDays === 7 ? 'active' : ''}" data-days="7">7 days</button>
        <button class="range-btn ${insightsDays === 30 ? 'active' : ''}" data-days="30">30 days</button>
        <button class="range-btn ${insightsDays === 90 ? 'active' : ''}" data-days="90">90 days</button>
      </div>
      <div class="insights-grid">
        <div class="section">
          <h2>Tool Usage</h2>
          <div id="tool-usage"></div>
        </div>
        <div class="section">
          <h2>Activity</h2>
          <div id="activity-heatmap"></div>
        </div>
        <div class="section">
          <h2>Fact Growth</h2>
          <div id="fact-growth"></div>
        </div>
        <div class="section">
          <h2>Recent Questions</h2>
          <div id="recent-questions"></div>
        </div>
      </div>
      <div class="section insight-section" id="insight-accomplishments">
        <h2>Accomplishments</h2>
        <div class="insight-body"></div>
      </div>
      <div class="section insight-section" id="insight-open-threads">
        <h2>Open Threads</h2>
        <div class="insight-body"></div>
      </div>
      <div class="section insight-section" id="insight-decisions">
        <h2>Key Decisions</h2>
        <div class="insight-body"></div>
      </div>`;

    // Time range buttons
    $$('.range-btn').forEach(btn => {
      btn.addEventListener('click', () => {
        insightsDays = parseInt(btn.dataset.days);
        insights();
      });
    });

    renderToolUsage($('#tool-usage'), data.tools || []);
    renderHeatmap($('#activity-heatmap'), data.activity || [], insightsDays);
    renderFactGrowth($('#fact-growth'), data.growth || []);
    renderQuestions($('#recent-questions'), data.questions || []);

    // Load Tier 2 (LLM) insights
    loadInsight($('#insight-accomplishments .insight-body'), 'accomplishments', insightsDays);
    loadInsight($('#insight-open-threads .insight-body'), 'open-threads', insightsDays);
    loadInsight($('#insight-decisions .insight-body'), 'decisions', insightsDays);
  }

  async function loadInsight(container, section, days) {
    container.innerHTML = '<div class="insight-loading">Loading...</div>';

    try {
      const data = await api(`/api/insights/${section}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ days, project: currentProject, regenerate: false }),
      });

      if (data.error) {
        container.innerHTML = `<button class="insight-generate-btn" data-section="${section}">Generate</button>`;
        container.querySelector('.insight-generate-btn').addEventListener('click', () => generateInsight(container, section, days));
        return;
      }

      if (data.content) {
        renderInsightResult(container, data, section, days);
      } else {
        container.innerHTML = `<button class="insight-generate-btn" data-section="${section}">Generate</button>`;
        container.querySelector('.insight-generate-btn').addEventListener('click', () => generateInsight(container, section, days));
      }
    } catch (e) {
      container.innerHTML = `<button class="insight-generate-btn" data-section="${section}">Generate</button>`;
      container.querySelector('.insight-generate-btn').addEventListener('click', () => generateInsight(container, section, days));
    }
  }

  async function generateInsight(container, section, days) {
    container.innerHTML = '<div class="spinner"></div> Generating insight...';

    try {
      const data = await api(`/api/insights/${section}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ days, project: currentProject, regenerate: true }),
      });

      if (data.error) {
        container.innerHTML = `<div class="warning">${esc(data.error)}</div>`;
        return;
      }

      renderInsightResult(container, data, section, days);
    } catch (e) {
      container.innerHTML = `<div class="warning">Failed: ${esc(e.message)}</div>`;
    }
  }

  function renderInsightResult(container, data, section, days) {
    const ago = data.generated_at ? timeAgo(data.generated_at) : '';
    const meta = [
      ago ? (data.cached ? `Cached ${ago}` : `Generated ${ago}`) : '',
      data.fact_count ? `${data.fact_count} facts consulted` : '',
      data.synthesis_ms ? `${Math.round(data.synthesis_ms)}ms` : '',
    ].filter(Boolean).join(' · ');

    container.innerHTML = `
      <div class="insight-content">${renderMarkdown(data.content)}</div>
      <div class="insight-meta">
        <span>${meta}</span>
        <a href="#" class="insight-regen">Regenerate</a>
      </div>`;

    container.querySelector('.insight-regen').addEventListener('click', (e) => {
      e.preventDefault();
      generateInsight(container, section, days);
    });
  }

  function renderToolUsage(container, tools) {
    if (!tools || tools.length === 0) {
      container.innerHTML = '<div class="muted">No tool usage data.</div>';
      return;
    }
    const max = tools[0].count; // already sorted desc
    let html = '<div class="tool-bars">';
    tools.slice(0, 12).forEach(t => {
      const pct = Math.max(2, (t.count / max) * 100);
      html += `<div class="tool-bar-row">
        <span class="tool-bar-label">${esc(t.name)}</span>
        <div class="tool-bar-track">
          <div class="tool-bar-fill" style="width:${pct}%"></div>
        </div>
        <span class="tool-bar-count">${t.count}</span>
      </div>`;
    });
    html += '</div>';
    container.innerHTML = html;
  }

  function renderFactGrowth(container, growth) {
    if (!growth || growth.length === 0) {
      container.innerHTML = '<div class="muted">No growth data.</div>';
      return;
    }

    // Fill in missing days so the chart spans the full date range
    const dataMap = {};
    growth.forEach(d => { dataMap[d.date] = d; });
    const dates = growth.map(d => d.date).sort();
    const startDate = new Date(dates[0] + 'T00:00:00Z');
    const endDate = new Date(dates[dates.length - 1] + 'T00:00:00Z');
    const filled = [];
    for (let d = new Date(startDate); d <= endDate; d.setUTCDate(d.getUTCDate() + 1)) {
      const key = d.getUTCFullYear() + '-' + String(d.getUTCMonth()+1).padStart(2,'0') + '-' + String(d.getUTCDate()).padStart(2,'0');
      filled.push(dataMap[key] || { date: key, user: 0, llm: 0, tool: 0 });
    }
    growth = filled;

    const maxDay = Math.max(...growth.map(d => d.user + d.llm + d.tool), 1);
    const chartHeight = 120;

    let html = `<div class="growth-chart" style="height:${chartHeight}px;">`;
    growth.forEach(d => {
      const total = d.user + d.llm + d.tool;
      const hUser = (d.user / maxDay) * 100;
      const hLLM = (d.llm / maxDay) * 100;
      const hTool = (d.tool / maxDay) * 100;
      // Only non-empty segments, so the column gap falls between two of them.
      const segs = [['tool', d.tool, hTool], ['llm', d.llm, hLLM], ['user', d.user, hUser]]
        .filter(([, n]) => n > 0)
        .map(([src, , h]) => `<div class="growth-seg seg-${src}" style="height:${h}%"></div>`)
        .join('');
      html += `<div class="growth-col" title="${d.date}: ${d.user} user, ${d.llm} llm, ${d.tool} tool (${total} total)">${segs}</div>`;
    });
    html += '</div>';

    // X-axis labels
    const labelCount = Math.min(5, growth.length);
    const step = Math.max(1, Math.floor(growth.length / (labelCount - 1)));
    html += '<div class="growth-x-axis">';
    for (let i = 0; i < growth.length; i += step) {
      const pct = ((i + 0.5) / growth.length) * 100; // centered under column i
      html += `<span style="left:${pct}%">${growth[i].date.slice(5)}</span>`;
    }
    html += '</div>';

    // Legend
    html += `<div class="growth-legend">
      <span><span class="leg-dot seg-user"></span>user</span>
      <span><span class="leg-dot seg-llm"></span>llm</span>
      <span><span class="leg-dot seg-tool"></span>tool</span>
    </div>`;

    container.innerHTML = html;
  }

  function renderQuestions(container, questions) {
    if (!questions || questions.length === 0) {
      container.innerHTML = '<div class="muted">No questions found.</div>';
      return;
    }
    let html = '<div class="question-list">';
    questions.forEach(q => {
      const ts = new Date(q.timestamp).toLocaleString();
      html += `<div class="question-item">
        <div class="question-text">${esc(q.content)}</div>
        <div class="question-meta">${ts}${q.caller_user ? ' — ' + esc(q.caller_user) : ''}</div>
      </div>`;
    });
    html += '</div>';
    container.innerHTML = html;
  }

  async function users() {
    const app = $('#app');
    app.innerHTML = '<div class="spinner"></div>';
    const data = await v1(`/v1/stats${projectQuery({ authors: true })}`);
    const userList = data.authors || [];

    app.innerHTML = `
      <div class="section">
        <h2>Users</h2>
        <table>
          <thead><tr><th>User</th><th>Agent</th><th>Facts</th><th>Avg length</th><th>Last active</th><th>Sources</th></tr></thead>
          <tbody id="user-table"></tbody>
        </table>
      </div>`;

    const tbody = $('#user-table');
    userList.forEach(u => {
      const total = u.user_count + u.llm_count + u.tool_count;
      const ago = timeAgo(u.last_active);
      const tr = document.createElement('tr');
      tr.innerHTML = `
        <td>${esc(u.caller_user)}</td>
        <td><span class="muted">${esc(u.caller_agent)}</span></td>
        <td>${u.fact_count}</td>
        <td>${Math.round(u.avg_length)} ch</td>
        <td><span class="muted">${ago}</span></td>
        <td>${miniSourceBar(u.user_count, u.llm_count, u.tool_count, total)}</td>`;
      tbody.appendChild(tr);
    });
  }

  async function search() {
    const app = $('#app');
    app.innerHTML = `
      <div class="section">
        <h2>Search</h2>
        <div class="search-box">
          <input type="text" id="search-input" placeholder="Search facts..." autofocus>
          <button id="search-btn">Search</button>
        </div>
        <div id="search-info" class="search-info"></div>
        <div class="fact-list" id="search-results"></div>
      </div>`;

    const input = $('#search-input');
    const btn = $('#search-btn');

    async function doSearch() {
      const q = input.value.trim();
      if (!q) return;
      $('#search-info').textContent = 'Searching...';
      $('#search-results').innerHTML = '';
      // The budget is recall's cap on what an agent reads; a page of 50
      // results shouldn't be cut short by it.
      const data = await v1('/v1/recall', { query: q, max_facts: 50, token_budget: 1000000, ...projectScope() });
      if (data.error) {
        $('#search-info').textContent = data.error;
        return;
      }
      const facts = data.facts || [];
      $('#search-info').textContent = `${facts.length} result${facts.length !== 1 ? 's' : ''} (${data.elapsed_ms || 0}ms)`;
      renderFactList($('#search-results'), facts, q);
    }

    btn.addEventListener('click', doSearch);
    input.addEventListener('keydown', e => { if (e.key === 'Enter') doSearch(); });
  }

  async function ask() {
    const app = $('#app');
    app.innerHTML = `
      <div class="section">
        <h2>Ask</h2>
        <div class="ask-box">
          <input type="text" id="ask-input" placeholder="Ask a question about your memories..." autofocus>
          <button id="ask-btn">Ask</button>
        </div>
        <div id="ask-result"></div>
      </div>`;

    const input = $('#ask-input');
    const btn = $('#ask-btn');

    async function doAsk() {
      const q = input.value.trim();
      if (!q) return;
      const resultDiv = $('#ask-result');
      resultDiv.innerHTML = '<div class="spinner"></div> Thinking...';
      btn.disabled = true;
      try {
        const data = await v1('/v1/ask', { question: q, ...projectScope() });
        if (data.error) {
          resultDiv.innerHTML = `<div class="warning">${esc(data.error)}</div>`;
        } else {
          const cites = data.citations || [];
          resultDiv.innerHTML = `
            <div class="answer-box">${renderMarkdown(data.answer_marked || data.answer)}</div>
            ${renderSources(cites)}
            <div class="answer-meta">
              ${[
                data.question_type,
                data.facts_consulted === undefined ? '' : `${data.facts_consulted} facts consulted`,
                `${cites.length} cited`,
                data.synthesis_ms ? `retrieval ${Math.round(data.retrieval_ms || 0)}ms` : '',
                data.synthesis_ms ? `synthesis ${Math.round(data.synthesis_ms)}ms` : '',
              ].filter(Boolean).map(esc).join(' &middot; ')}
            </div>
            <div id="fact-detail"></div>`;
          linkCitations($('.answer-box', resultDiv), cites);
          resultDiv.onclick = e => {
            const a = e.target.closest('[data-cite]');
            if (!a || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
            e.preventDefault();
            const c = cites.find(c => String(c.n) === a.dataset.cite);
            if (c) openFact(c);
          };
        }
      } catch (e) {
        resultDiv.innerHTML = `<div class="warning">Request failed: ${esc(e.message)}</div>`;
      }
      btn.disabled = false;
    }

    btn.addEventListener('click', doAsk);
    input.addEventListener('keydown', e => { if (e.key === 'Enter') doAsk(); });
  }

  async function projects() {
    const app = $('#app');
    app.innerHTML = '<div class="spinner"></div>';
    const list = await loadProjects();

    app.innerHTML = `
      <div class="section">
        <h2>Projects</h2>
        <div class="project-grid" id="project-grid"></div>
      </div>`;

    const grid = $('#project-grid');
    list.forEach(p => {
      const card = document.createElement('div');
      card.className = 'project-card' + (p.is_current ? ' current' : '');
      card.innerHTML = `
        <h3>${esc(p.name)}${p.is_current ? ' <span class="tag-current">current</span>' : ''}</h3>
        <div class="meta">${p.fact_count} facts</div>
        <div class="meta">${esc(p.description)}</div>`;
      card.addEventListener('click', () => {
        currentProject = p.name;
        $('#project-select').value = p.name;
        location.hash = '#/';
      });
      grid.appendChild(card);
    });
  }

  async function prune() {
    const app = $('#app');
    const projectList = (await loadProjects()).map(p => p.name);

    const today = new Date().toISOString().slice(0, 10);
    const projectOptions = projectList.map(p => `<option value="${esc(p)}">${esc(p)}</option>`).join('');

    app.innerHTML = `
      <div class="section">
        <h2>Prune facts</h2>
        <p class="muted prune-intro">
          Permanently delete facts by age or project. This cannot be undone.
        </p>

        <div class="prune-blocks">
          <div class="prune-block">
            <h3>Delete facts older than date</h3>
            <div class="prune-controls">
              <input type="date" id="prune-date" class="field" value="${today}" max="${today}">
              <select id="prune-date-project" class="field">
                <option value="">All projects</option>
                ${projectOptions}
              </select>
              <button id="prune-date-btn" class="btn-danger">Delete</button>
            </div>
            <div id="prune-date-result" class="prune-result"></div>
          </div>

          <div class="prune-block">
            <h3>Delete all facts for a project</h3>
            <div class="prune-controls">
              <select id="prune-project-select" class="field">
                <option value="">Select project…</option>
                ${projectOptions}
              </select>
              <button id="prune-project-btn" class="btn-danger">Delete all</button>
            </div>
            <div id="prune-project-result" class="prune-result"></div>
          </div>
        </div>
      </div>`;

    $('#prune-date-btn').addEventListener('click', async () => {
      const before = $('#prune-date').value;
      const proj = $('#prune-date-project').value;
      if (!before) return;
      const projLabel = proj ? ` in project "${proj}"` : '';
      if (!confirm(`Delete all facts before ${before}${projLabel}? This cannot be undone.`)) return;
      const btn = $('#prune-date-btn');
      btn.disabled = true;
      btn.textContent = 'Deleting…';
      const data = await v1('/v1/memories/delete', proj ? { before, project: proj } : { before });
      btn.disabled = false;
      btn.textContent = 'Delete';
      const el = $('#prune-date-result');
      if (!data.error && data.deleted !== undefined) {
        el.textContent = pruneSummary(data);
        el.style.color = keptCount(data) ? 'var(--warning)' : 'var(--ok)';
      } else {
        el.textContent = data.error || 'Error';
        el.style.color = 'var(--danger)';
      }
    });

    $('#prune-project-btn').addEventListener('click', async () => {
      const proj = $('#prune-project-select').value;
      if (!proj) { alert('Select a project first.'); return; }
      if (!confirm(`Delete ALL facts for project "${proj}"? This cannot be undone.`)) return;
      const btn = $('#prune-project-btn');
      btn.disabled = true;
      btn.textContent = 'Deleting…';
      const data = await v1('/v1/memories/delete', { all: true, project: proj });
      btn.disabled = false;
      btn.textContent = 'Delete all';
      const el = $('#prune-project-result');
      if (!data.error && data.deleted !== undefined) {
        el.textContent = pruneSummary(data);
        el.style.color = keptCount(data) ? 'var(--warning)' : 'var(--ok)';
      } else {
        el.textContent = data.error || 'Error';
        el.style.color = 'var(--danger)';
      }
    });
  }

  // --- Renderers ---

  // Format tool-call facts with structured display
  function formatToolContent(raw) {
    const match = raw.match(/^\[(\w+)\] (.*?)(?:\n([\s\S]*))?$/);
    if (!match) return null;

    const toolName = match[1];
    const summary = match[2];
    const response = (match[3] || '').trim();

    let summaryHtml = esc(summary);
    let responseHtml = '';

    if (response) {
      // Try to detect and pretty-print JSON
      let formatted = response;
      if ((response.startsWith('{') || response.startsWith('[')) && response.length > 2) {
        try {
          const parsed = JSON.parse(response);
          formatted = JSON.stringify(parsed, null, 2);
        } catch (_) {
          // not valid JSON, use as-is
        }
      }
      const truncated = formatted.length > 2000 ? formatted.slice(0, 2000) + '\n…' : formatted;
      responseHtml = `<div class="tool-response">${esc(truncated)}</div>`;
    }

    return `<span class="tool-label tool-${toolName.toLowerCase()}">${esc(toolName)}</span>` +
           `<span class="tool-summary">${summaryHtml}</span>` +
           responseHtml;
  }

  function renderFactList(container, facts, highlightQuery) {
    container.innerHTML = '';
    if (!facts || facts.length === 0) {
      container.innerHTML = '<div class="muted empty-pad">No facts found.</div>';
      return;
    }
    facts.forEach(f => {
      const div = document.createElement('div');
      div.className = 'fact-item';
      const ts = new Date(f.timestamp).toLocaleString();

      // Try tool-call formatting first, fall back to plain text
      const toolHtml = (f.source === 'tool') ? formatToolContent(f.content) : null;
      let content;
      if (toolHtml) {
        content = toolHtml;
      } else {
        const text = f.content || '';
        content = esc(text.length > 500 ? text.slice(0, 500) + '…' : text);
      }

      div.innerHTML = `
        <div>
          <div class="fact-meta">
            <span>${ts}</span>
            <span class="badge badge-${esc(f.source)}">${esc(f.source)}</span>
            <span>${esc(f.caller_user || f.caller_agent || '')}</span>
          </div>
          <div class="fact-content">${content}</div>
        </div>
        <div>
          <button class="delete-btn" data-id="${esc(f.id)}" title="Delete fact">&#x1f5d1;</button>
        </div>`;
      if (highlightQuery) {
        markWords(div.querySelector('.fact-content'), highlightQuery.split(/\s+/).filter(Boolean));
      }
      container.appendChild(div);
    });

    // Delete handlers
    container.querySelectorAll('.delete-btn').forEach(btn => {
      btn.addEventListener('click', function onDeleteClick() {
        const id = this.dataset.id;
        const item = this.closest('.fact-item');
        const actionsDiv = this.parentElement;
        actionsDiv.innerHTML = `
          <div class="confirm-delete">
            <span>Delete?</span>
            <button class="btn-danger" data-confirm="${esc(id)}">Delete</button>
            <button data-cancel>Cancel</button>
          </div>`;
        actionsDiv.querySelector('[data-confirm]').addEventListener('click', async () => {
          const data = await v1('/v1/memories/delete', { fact_ids: [id] });
          // A fact that wasn't found is already gone (another tab, the
          // CLI): the row should go too. An error, or a fact a shared
          // space still holds, keeps the row.
          const kept = (data.kept || {})[id];
          const problem = data.error || (kept && kept.length
            ? `still in ${kept.join(', ')}, which you can only read — ask the space's owner to remove it` : '');
          if (problem) {
            actionsDiv.innerHTML = `<span class="text-danger">${esc(problem)}</span>`;
            return;
          }
          item.remove();
        });
        actionsDiv.querySelector('[data-cancel]').addEventListener('click', () => {
          actionsDiv.innerHTML = `<button class="delete-btn" data-id="${esc(id)}" title="Delete fact">&#x1f5d1;</button>`;
          // Re-attach handler (by name: arguments.callee throws in strict mode)
          actionsDiv.querySelector('.delete-btn').addEventListener('click', onDeleteClick);
        });
      });
    });
  }

  function renderHeatmap(container, activity, days) {
    const dayLabels = ['', 'Mon', '', 'Wed', '', 'Fri', ''];
    const monthNames = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

    // Build date->count map and total
    const map = {};
    let total = 0;
    (activity || []).forEach(d => { map[d.date] = d.count; total += d.count; });

    // Work in UTC throughout to match SQLite date(timestamp) output
    const now = new Date();
    const todayUTC = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()));

    // Start date: go back `days` then align to previous Sunday (UTC)
    const startDate = new Date(todayUTC);
    startDate.setUTCDate(startDate.getUTCDate() - days - startDate.getUTCDay());

    const totalDays = Math.round((todayUTC - startDate) / (1000 * 60 * 60 * 24)) + 1;
    const weeks = Math.ceil(totalDays / 7);

    // Build grid — each column is a week (Sun-Sat), rows are days of week
    const grid = [];
    for (let w = 0; w < weeks; w++) {
      const col = [];
      for (let d = 0; d < 7; d++) { // d=0 is Sunday
        const date = new Date(startDate);
        date.setUTCDate(date.getUTCDate() + w * 7 + d);
        if (date > todayUTC) {
          col.push({ date, key: '', count: 0, level: '', future: true });
          continue;
        }
        const key = date.getUTCFullYear() + '-' + String(date.getUTCMonth()+1).padStart(2,'0') + '-' + String(date.getUTCDate()).padStart(2,'0');
        const count = map[key] || 0;
        const level = count === 0 ? '' : count <= 3 ? 'l1' : count <= 8 ? 'l2' : count <= 15 ? 'l3' : 'l4';
        col.push({ date, key, count, level });
      }
      grid.push(col);
    }

    // Month labels row — show month name at the first week that starts in that month
    let monthRow = '<div class="heatmap-months"><div class="heatmap-day-spacer"></div>';
    let lastMonth = -1;
    for (let w = 0; w < grid.length; w++) {
      // Use the first day of the week (Sunday/index 0) to determine month
      const m = grid[w][0].date.getUTCMonth();
      if (m !== lastMonth) {
        monthRow += `<div class="heatmap-month-label">${monthNames[m]}</div>`;
        lastMonth = m;
      } else {
        monthRow += '<div class="heatmap-month-spacer"></div>';
      }
    }
    monthRow += '</div>';

    // Grid with day labels
    let html = '<div class="heatmap-container">';
    html += monthRow;
    html += '<div class="heatmap-body">';

    // Day labels column
    html += '<div class="heatmap-day-labels">';
    for (let d = 0; d < 7; d++) {
      html += `<div class="heatmap-day-label">${dayLabels[d]}</div>`;
    }
    html += '</div>';

    // Cells
    html += '<div class="heatmap">';
    for (let w = 0; w < grid.length; w++) {
      html += '<div class="heatmap-col">';
      for (let d = 0; d < 7; d++) {
        const c = grid[w][d];
        if (c.future) {
          html += '<div class="heatmap-cell" style="visibility:hidden"></div>';
        } else {
          html += `<div class="heatmap-cell ${c.level}" title="${c.key}: ${c.count} facts"></div>`;
        }
      }
      html += '</div>';
    }
    html += '</div>';
    html += '</div>'; // heatmap-body

    // Footer: legend + total
    html += '<div class="heatmap-footer">';
    html += `<span class="heatmap-total">${total.toLocaleString()} facts in the last ${days} days</span>`;
    html += `<div class="heatmap-legend">Less <div class="heatmap-cell"></div><div class="heatmap-cell l1"></div><div class="heatmap-cell l2"></div><div class="heatmap-cell l3"></div><div class="heatmap-cell l4"></div> More</div>`;
    html += '</div>';

    html += '</div>'; // heatmap-container
    container.innerHTML = html;
  }

  // renderBarChart draws one bar per {date, count}; unit and prefix word
  // each bar's tooltip ("<prefix><date>: <count> <unit>").
  function renderBarChart(container, activity, unit = 'facts', prefix = '') {
    if (!activity || activity.length === 0) {
      container.innerHTML = '<div class="muted">No activity data.</div>';
      return;
    }
    const max = Math.max(...activity.map(d => d.count), 1);

    // Y-axis ticks
    const ticks = [0, Math.round(max / 2), max];
    const chartHeight = 140;

    let html = '<div class="bar-chart-container">';

    // Y-axis
    html += '<div class="bar-y-axis">';
    ticks.reverse().forEach(v => {
      html += `<div class="bar-y-tick">${v}</div>`;
    });
    html += '</div>';

    // Chart area with grid lines
    html += `<div class="bar-chart-area" style="height:${chartHeight}px;">`;
    html += '<div class="bar-grid-line" style="top:0"></div>';
    html += '<div class="bar-grid-line" style="top:50%"></div>';
    html += '<div class="bar-grid-line" style="bottom:0"></div>';
    html += '<div class="bar-bars">';
    activity.forEach(d => {
      const h = Math.max(2, (d.count / max) * 100);
      html += `<div class="bar-bar" title="${prefix}${d.date}: ${d.count} ${unit}" style="height:${h}%"></div>`;
    });
    html += '</div></div>';
    html += '</div>';

    // X-axis labels — show ~5 evenly spaced dates
    const labelCount = Math.min(5, activity.length);
    const step = Math.max(1, Math.floor(activity.length / (labelCount - 1)));
    html += '<div class="bar-x-axis">';
    for (let i = 0; i < activity.length; i += step) {
      const d = activity[i].date;
      // MM-DD, unless the chart crosses a year
      const label = activity[0].date.slice(0, 4) === activity[activity.length - 1].date.slice(0, 4) ? d.slice(5) : d;
      const pct = activity.length > 1 ? (i / (activity.length - 1)) * 100 : 50;
      html += `<span class="bar-x-label" style="left:${pct}%">${label}</span>`;
    }
    html += '</div>';

    container.innerHTML = html;
  }

  function sourceBar(src, total) {
    if (!total) return '<div class="muted">No data</div>';
    const pUser = ((src.user || 0) / total * 100).toFixed(1);
    const pLLM = ((src.llm || 0) / total * 100).toFixed(1);
    const pTool = ((src.tool || 0) / total * 100).toFixed(1);
    return `
      <div class="source-bar">
        <div class="seg-user" style="width:${pUser}%"></div>
        <div class="seg-llm" style="width:${pLLM}%"></div>
        <div class="seg-tool" style="width:${pTool}%"></div>
      </div>
      <div class="source-legend">
        <span class="leg-user">user ${src.user || 0} (${pUser}%)</span>
        <span class="leg-llm">llm ${src.llm || 0} (${pLLM}%)</span>
        <span class="leg-tool">tool ${src.tool || 0} (${pTool}%)</span>
      </div>`;
  }

  function miniSourceBar(user, llm, tool, total) {
    if (!total) return '';
    const w = 80;
    const pU = Math.round(user / total * w);
    const pL = Math.round(llm / total * w);
    return `<div class="mini-source-bar" style="width:${w}px">
      <div class="seg-user" style="width:${pU}px"></div>
      <div class="seg-llm" style="width:${pL}px"></div>
      <div class="seg-tool" style="flex:1"></div>
    </div>`;
  }

  // --- Citations ---

  // Turn the answer's ⟦n⟧ citations (answer_marked) into links to the
  // cited facts, shown as [n]. Plain [n] in the text is left alone.
  function linkCitations(box, cites) {
    if (!box) return;
    const byN = new Map(cites.map(c => [String(c.n), c]));
    const walker = document.createTreeWalker(box, NodeFilter.SHOW_TEXT);
    const nodes = [];
    while (walker.nextNode()) nodes.push(walker.currentNode);
    nodes.forEach(node => {
      const text = node.nodeValue;
      const re = /⟦(\d+)⟧/g;
      let m, last = 0, changed = false;
      const frag = document.createDocumentFragment();
      while ((m = re.exec(text))) {
        const c = byN.get(m[1]);
        // A no-break space keeps the marker on the line of the claim it cites.
        frag.appendChild(document.createTextNode(text.slice(last, m.index).replace(/ $/, ' ')));
        if (c) {
          const a = document.createElement('a');
          a.href = factHref(c.fact_id);
          a.className = 'cite';
          a.dataset.cite = m[1];
          a.textContent = m[1];
          a.title = c.title || '';
          frag.appendChild(a);
        } else {
          frag.appendChild(document.createTextNode(`[${m[1]}]`));
        }
        last = re.lastIndex;
        changed = true;
      }
      if (!changed) return;
      frag.appendChild(document.createTextNode(text.slice(last)));
      node.parentNode.replaceChild(frag, node);
    });
  }

  function citationDetail(c) {
    const parts = [];
    if (c.created) parts.push(new Date(c.created).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' }));
    if (c.project && c.project !== 'default') parts.push(c.project);
    if (c.from) parts.push('from ' + c.from);
    else if (c.repo) parts.push(c.repo);
    return parts.map(esc).join(' &middot; ');
  }

  function renderSources(cites) {
    if (!cites.length) return '';
    const items = cites.map(c => `
      <li>
        <a href="${factHref(c.fact_id)}" class="source-link" data-cite="${c.n}">
          <span class="source-n">${c.n}</span>
          <span class="source-title">${esc(c.title || c.fact_id)}</span>
          <span class="source-detail">${citationDetail(c)}</span>
        </a>
      </li>`).join('');
    return `<div class="sources"><div class="sources-label">Sources</div><ol class="source-list">${items}</ol></div>`;
  }

  // A fact's permalink, relative to the dashboard.
  function factHref(id) {
    return `#/fact/${encodeURIComponent(id)}`;
  }

  // Show a cited fact in the ask page's panel.
  async function openFact(c) {
    const panel = $('#fact-detail');
    if (!panel) return;
    // The open fact's Sources row and its markers in the answer.
    $$('[data-cite]').forEach(a => a.classList.toggle('active', a.dataset.cite === String(c.n)));
    const shown = await showFact(panel, c.fact_id, String(c.n));
    if (!shown) return;
    const close = $('.fact-detail-close', panel);
    close.hidden = false;
    close.addEventListener('click', () => {
      panel.innerHTML = '';
      $$('[data-cite]').forEach(a => a.classList.remove('active'));
    });
    panel.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
  }

  // The permalink page: one fact, highlighted among the facts captured
  // around it in its session.
  async function factPage(id) {
    const app = $('#app');
    app.innerHTML = `
      <div class="section">
        <h2>Fact</h2>
        <button type="button" id="session-tools" class="session-more" hidden></button>
        <div id="session-before"></div>
        <div id="fact-page"></div>
        <div id="session-after"></div>
      </div>`;
    const f = await showFact($('#fact-page'), id, '');
    if (f) showSession(f.id);
    // A distilled fact names its sources in distilled_from. Only its author
    // sees them: for a teammate's fact the server (or, with none, this
    // machine's copy) says who shared it instead.
    const via = f && f.metadata && f.metadata.via;
    const from = f && f.metadata && f.metadata.distilled_from;
    if (from && via !== 'wire' && via !== 'sweep') {
      const box = document.createElement('div');
      box.className = 'share-sources';
      $('#fact-page').appendChild(box);
      // Through the server when there is one, which knows which sources
      // were deleted since; else from this machine alone.
      const kind = f.metadata.edited_from === from ? 'edited' : 'distilled';
      loadShareSources(box, `shared=${encodeURIComponent(f.id)}`, kind, `sources=${encodeURIComponent(from)}&of=${encodeURIComponent(f.id)}`);
    }
  }

  // Change the page above the linked fact without moving the fact.
  function holdingFact(change) {
    const fact = $('#fact-page');
    const top = fact.getBoundingClientRect().top;
    change();
    window.scrollBy(0, fact.getBoundingClientRect().top - top);
  }

  // Whether runs of tool calls start open. Folded unless the reader asked
  // otherwise, which this browser remembers.
  const TOOLS_OPEN_KEY = 'shmem.dashboard.toolCallsOpen';
  let toolsOpen = false;
  try { toolsOpen = localStorage.getItem(TOOLS_OPEN_KEY) === '1'; } catch (e) { /* storage blocked */ }

  // Put the session's facts before and after the linked one, with a button
  // on each side while there are more. Runs of tool calls fold into one
  // line; a read that brings only those goes on until it finds more. A fact from no session (or whose
  // session stayed with the teammate who shared it) shows nothing.
  async function showSession(id) {
    const boxes = { before: $('#session-before'), after: $('#session-after') };
    // The page may have moved on while the fact itself loaded.
    if (!boxes.before || !boxes.after) return;
    const shown = { before: [], after: [] };
    const get = async (from, query) => {
      const v = await v1(`/v1/facts/${encodeURIComponent(from)}/session${query}`);
      if (v.error) throw new Error(v.error);
      return v;
    };
    const read = async (from, side, limit) => {
      const v = await get(from, `?side=${side}${limit ? `&limit=${limit}` : ''}`);
      return { facts: v[side], more: v[`more_${side}`] };
    };
    const blocks = () => ['before', 'after'].flatMap(side => $$('.session-block', boxes[side]));
    const all = $('#session-tools');
    // The one control over every block offers whichever change is left.
    const labelAll = () => {
      const bs = blocks();
      all.hidden = !bs.length;
      all.textContent = bs.every(b => b.open) ? 'Collapse all tool calls' : 'Expand all tool calls';
    };
    all.addEventListener('click', () => {
      toolsOpen = !blocks().every(b => b.open);
      try { localStorage.setItem(TOOLS_OPEN_KEY, toolsOpen ? '1' : '0'); } catch (e) { /* a convenience only */ }
      blocks().forEach(b => { b.open = toolsOpen; });
      labelAll();
    });
    const render = (side, more) => {
      const label = side === 'before' ? 'Show earlier' : 'Show later';
      const button = more ? `<button type="button" class="session-more">${label}</button>` : '';
      // What the reader opened or closed stays so when more facts arrive.
      const was = new Map($$('details[data-key]', boxes[side]).map(d => [d.dataset.key, d.open]));
      const list = toolBlocks.group(shown[side], side).map(b => (b.calls ? sessionBlock(b) : sessionFact(b.fact))).join('');
      boxes[side].innerHTML = side === 'before' ? button + list : list + button;
      $$('details[data-key]', boxes[side]).forEach(d => {
        d.open = was.get(d.dataset.key) ?? (toolsOpen && d.classList.contains('session-block'));
      });
      $$('.session-block', boxes[side]).forEach(d => {
        const line = $('summary', d);
        line.addEventListener('click', e => {
          // Closed from partway down, the block would leave the reader
          // somewhere past it: keep its line where it was clicked.
          e.preventDefault();
          const top = line.getBoundingClientRect().top;
          d.open = !d.open;
          window.scrollBy(0, line.getBoundingClientRect().top - top);
          labelAll();
        });
      });
      labelAll();
      const b = $(':scope > .session-more', boxes[side]);
      if (!b) return;
      b.addEventListener('click', async () => {
        b.disabled = true;
        try {
          // Read on from the outermost fact shown.
          const edge = side === 'before' ? shown.before[0] : shown.after[shown.after.length - 1];
          const v = await toolBlocks.readOn(await read(edge.id, side), side, read);
          if (!boxes[side].isConnected) return;
          shown[side] = side === 'before' ? v.facts.concat(shown.before) : shown.after.concat(v.facts);
          holdingFact(() => render(side, v.more));
        } catch (e) {
          b.disabled = false;
          b.textContent = `${label} (failed, try again)`;
        }
      });
    };
    let before, after;
    try {
      const v = await get(id, '');
      [before, after] = await Promise.all(['before', 'after'].map(side =>
        toolBlocks.readOn({ facts: v[side], more: v[`more_${side}`] }, side, read)));
    } catch (e) {
      boxes.after.innerHTML = `<div class="warning">Couldn't load the session around this fact: ${esc(e.message)}</div>`;
      return;
    }
    // The page may have moved on to another fact while this one loaded.
    if (!boxes.before.isConnected || !(before.facts.length || after.facts.length)) return;
    shown.before = before.facts;
    shown.after = after.facts;
    holdingFact(() => {
      $('#fact-page').classList.add('in-session');
      render('before', before.more);
      render('after', after.more);
    });
  }

  // A run of tool calls as one line that opens onto them. The line stays
  // in reach under the page's header while its calls scroll past.
  function sessionBlock(b) {
    const about = [toolBlocks.toolCounts(b.calls), toolBlocks.timeSpan(b.calls)].filter(Boolean);
    return `
      <details class="session-block" data-key="block:${esc(b.key)}">
        <summary>
          <span class="session-block-count">${b.calls.length} tool calls</span>
          ${about.map(t => `<span>${esc(t)}</span>`).join('')}
        </summary>
        ${b.calls.map(sessionFact).join('')}
      </details>`;
  }

  // One neighbour in the session: its text folded to a few lines, opening
  // in place. Its time links to its own page.
  function sessionFact(f) {
    return `
      <details class="session-fact session-${esc(f.speaker)}" data-key="${esc(f.id)}">
        <summary>
          <span class="fact-meta">
            <span class="badge badge-${esc(f.speaker)}">${esc(f.speaker)}</span>
            ${f.distilled ? '<span>distilled</span>' : ''}
            <a href="${factHref(f.id)}" title="Permalink to this fact">${new Date(f.created).toLocaleString()}</a>
          </span>
          <span class="session-text">${esc(f.content)}</span>
        </summary>
        ${f.truncated ? `<a href="${factHref(f.id)}">Cut short here: open the whole fact</a>` : ''}
      </details>`;
  }

  // --- Share provenance ---

  // A fact id links to its permalink; anything else (a nomination id) is
  // shown as text.
  function factLink(id, text) {
    if (!id || id.startsWith('n-')) return `<code>${esc(text || id || '')}</code>`;
    return `<a class="fact-link" href="${factHref(id)}"><code>${esc(text || id)}</code></a>`;
  }

  const missingText = {
    deleted: 'source no longer available',
    absent: 'not on this machine yet',
    unrecorded: 'source not recorded on your server',
    unasked: "your server couldn't say how this was made",
  };

  // Fetch a share's sources (query is /api/shares/sources' query) into
  // box: a Sources list shaped like an answer's, each opening the fact in
  // a panel below it. A teammate's share says who shared it instead.
  // fallback is the query to use instead when there is no server.
  async function loadShareSources(box, query, kind, fallback) {
    box.innerHTML = '<div class="spinner"></div>';
    let data;
    try {
      let res = await fetch(`/api/shares/sources?${query}`);
      if (res.status === 403 && fallback) res = await fetch(`/api/shares/sources?${fallback}`);
      data = await res.json();
    } catch (e) {
      data = { error: e.message };
    }
    if (data.error) {
      box.innerHTML = `<div class="warning">${esc(data.error)}</div>`;
      return;
    }
    if (data.shared_by) {
      box.innerHTML = `<p class="muted">Shared by ${esc(data.shared_by)}.</p>`;
      return;
    }
    const srcs = data.sources || [];
    if (!srcs.length) {
      box.innerHTML = '<p class="muted">No sources.</p>';
      return;
    }
    // kind says what a sources= list is; shared= lists get it from the server.
    const how = {
      distilled: 'Written from these facts',
      redacted: 'A filtered copy of this fact',
      edited: 'An edited copy of this fact',
      nominated: 'The facts this nomination came from',
      // A staged nomination's card, which shows what would be shared above this list.
      private: 'The private facts this was written from: they are not shared',
      captured: 'These facts as captured: what would be shared of them is the text above',
    }[kind || data.derived] || 'Shared as written';
    const items = srcs.map(c => c.missing ? `
      <li>
        <span class="source-n">${c.n}</span>
        <span class="muted">${esc(missingText[c.missing] || c.missing)}</span>
        ${c.fact_id ? `<code class="source-detail">${esc(c.fact_id.slice(0, 8))}…</code>` : ''}
      </li>` : `
      <li>
        <a href="${factHref(c.fact_id)}" class="source-link" data-fact="${esc(c.fact_id)}" data-n="${c.n}">
          <span class="source-n">${c.n}</span>
          <span class="source-title">${esc(c.title || c.fact_id)}</span>
        </a>
        <span class="source-detail">${citationDetail(c)}</span>
      </li>`).join('');
    box.innerHTML = `
      <div class="sources">
        <div class="sources-label">Sources <span class="sources-how">${how}</span></div>
        <ol class="source-list">${items}</ol>
      </div>
      <div class="share-source-detail"></div>`;
    box.onclick = async e => {
      const a = e.target.closest('.source-link[data-fact]');
      if (!a || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      $$('.source-link', box).forEach(x => x.classList.toggle('active', x === a));
      const panel = $('.share-source-detail', box);
      if (await showFact(panel, a.dataset.fact, a.dataset.n)) {
        const close = $('.fact-detail-close', panel);
        close.hidden = false;
        close.addEventListener('click', () => {
          panel.innerHTML = '';
          $$('.source-link', box).forEach(x => x.classList.remove('active'));
        });
      }
    };
  }

  // A <details> that loads a share's sources the first time it opens.
  function sourcesDetails(query, label, kind) {
    return `<details class="share-sources-toggle" data-query="${esc(query)}" data-kind="${esc(kind || '')}"><summary class="muted">${esc(label)}</summary><div class="share-sources"></div></details>`;
  }

  function wireSourcesDetails(container) {
    $$('details.share-sources-toggle', container).forEach(d => {
      d.addEventListener('toggle', () => {
        if (d.open && !d.dataset.loaded) {
          d.dataset.loaded = '1';
          loadShareSources($('.share-sources', d), d.dataset.query, d.dataset.kind);
        }
      });
    });
  }

  // Render a fact in full into container: content, when and where it came
  // from, its permalink, and every metadata field. Returns the fact, or
  // null when it wasn't found.
  async function showFact(container, id, label) {
    container.innerHTML = '<div class="spinner"></div>';
    let f;
    try {
      f = await v1(`/v1/facts/${encodeURIComponent(id)}`);
    } catch (e) {
      f = { error: e.message };
    }
    if (f.error) {
      container.innerHTML = `<div class="warning">${label ? `[${esc(label)}] ` : ''}${esc(f.error)}</div>`;
      return null;
    }
    const meta = Object.keys(f.metadata || {}).sort()
      .map(k => `<tr><th>${esc(k)}</th><td>${esc(f.metadata[k])}</td></tr>`).join('');
    const who = f.owner_user || f.caller_user || '';
    container.innerHTML = `
      <div class="fact-detail">
        <div class="fact-detail-head">
          ${label ? `<span class="source-n">${esc(label)}</span>` : ''}
          <a class="fact-detail-id" href="${factHref(f.id)}" title="Permalink to this fact">${esc(f.id)}</a>
          <button class="fact-detail-close" title="Close" aria-label="Close" hidden>&times;</button>
        </div>
        <div class="fact-meta">
          <span>${new Date(f.created).toLocaleString()}</span>
          <span class="badge badge-${esc(f.source)}">${esc(f.source)}</span>
          ${f.project ? `<span>${esc(f.project)}</span>` : ''}
          ${who ? `<span>${esc(who)}</span>` : ''}
          ${f.caller_agent ? `<span>${esc(f.caller_agent)}</span>` : ''}
        </div>
        <div class="fact-content">${esc(f.content)}</div>
        ${meta ? `<table class="fact-detail-meta">${meta}</table>` : ''}
      </div>`;
    return f;
  }

  // --- Utilities ---


  // Loaded share previews by nomination id. A re-render after a discard
  // or forget reuses them; opening the page or Refresh loads them anew,
  // since rules or filters may have changed what would ship.
  const shipPreviews = new Map();
  let keepShipPreviews = false;

  async function sharing() {
    if (!keepShipPreviews) shipPreviews.clear();
    keepShipPreviews = false;
    const app = $('#app');
    app.innerHTML = '<div class="spinner"></div>';
    const [stagingData, memData, sharesData, spaceData] = await Promise.all([
      fetch('/api/staging').then(r => r.json()),
      fetch('/api/memories').then(r => r.json()),
      fetch('/api/shares').then(r => r.json()),
      fetch('/api/spacelog').then(r => r.json()),
    ]);

    const items = stagingData.items || [];
    const rules = stagingData.rules || [];
    const autoShared = stagingData.auto_shared || [];
    const autoProjects = stagingData.auto_projects || {};
    const memories = memData.memories || [];
    const entries = sharesData.entries || [];

    const autoSummary = Object.entries(autoProjects).map(([p, g]) => `${p} → ${g}`).join('; ');
    const autoRules = rules.filter(r => (r.Mode || r.mode) === 'share').length;

    app.innerHTML = `
      <div class="section" id="sharing-nominations">
        <h2 class="sharing-head"><span class="sharing-title">Status — share nominations <span class="badge" id="sharing-pending">${items.length} pending</span></span>
          <span class="sharing-controls"><button type="button" class="refresh" id="sharing-refresh" title="Load nominations and logs again">Refresh</button>
          <span class="nomination-toolbar" id="nomination-toolbar"></span>
          <button type="button" class="pretty-switch" id="ship-pretty-all" role="switch" aria-checked="false" title="Render every fact's Markdown; off shows the exact text that ships">
            <span class="pretty-switch-label">Pretty-print all</span>
            <span class="pretty-switch-track" aria-hidden="true"><span class="pretty-switch-text pretty-switch-on">on</span><span class="pretty-switch-knob"></span><span class="pretty-switch-text pretty-switch-off">off</span></span>
          </button></span></h2>
        <p class="muted">Detected by your share rules${rules.length ? ` (${rules.length} rule${rules.length > 1 ? 's' : ''})` : ''} + the default prompt.
        Draft rules nominate; share rules publish loudly. Drafts are ready — share from a card, the CLI, or an agent.
        Auto-share: ${esc(autoSummary) || 'off'}${autoRules ? ` · ${autoRules} share rule(s)` : ''}.</p>
        <div id="staging-items"></div>
        <div id="auto-shared"></div>
      </div>
      <div class="section">
        <h2>Shared facts</h2>
        <p class="muted">Actively-shared facts and their target projects. Who can read a target is its grants.</p>
        <div id="memory-list"></div>
      </div>
      <div class="section">
        <h2>Space log <span class="muted">(${esc(spaceData.space || 'team-memories')} — what the audience sees)</span></h2>
        <p class="muted">Publishes, supersedes, and revocations replicate with the space. Retraction is visible by design.</p>
        <div id="space-log"></div>
      </div>
      <div class="section">
        <h2>Private audit log</h2>
        <p class="muted">Every sharing action, including your private judgments (discards and forgets), which no one else sees.</p>
        <div id="shares-log"></div>
      </div>`;

    $('#sharing-refresh').addEventListener('click', sharing);
    shipPretty.attach($('#sharing-nominations'), $('#ship-pretty-all'));
    $('#ship-pretty-all').addEventListener('click', () => shipPretty.flipPage());
    renderStagingItems($('#staging-items'), items, stagingData.default_target || '');
    renderAutoShared($('#auto-shared'), autoShared);
    renderMemoryList($('#memory-list'), memories);
    renderSpaceLog($('#space-log'), spaceData);
    renderSharesLog($('#shares-log'), entries);
  }

  function renderAutoShared(container, items) {
    if (!items.length) return;
    container.innerHTML = `
      <h3 class="muted">Auto-shared (no review — retract with <code>shmem unshare &lt;n-id&gt;</code>)</h3>
      ${items.map(it => `
        <div class="fact-item">
          <div class="fact-meta">
            <span class="badge badge-published">auto-shared</span>
            <span class="fact-source">${esc(it.id)}</span>
            ${(it.placed_id || it.distilled_id) ? factLink(it.placed_id || it.distilled_id) : ''}
            <span>${timeAgo(it.created)}</span>
            <span class="muted">${esc(it.note || '')}</span>
          </div>
          <div class="fact-content"><strong>${esc(it.title)}</strong></div>
          ${(it.source_ids || []).length ? sourcesDetails(`sources=${encodeURIComponent(it.source_ids.join(','))}`, `${it.source_ids.length} source facts`, it.distilled_id ? 'distilled' : 'nominated') : ''}
        </div>`).join('')}`;
    wireSourcesDetails(container);
  }

  function renderSpaceLog(container, data) {
    const events = data.events || [];
    if (!events.length) {
      container.innerHTML = '<p class="muted">No shared history yet.</p>';
      return;
    }
    container.innerHTML = `
      <p class="muted">${sharedSummary(data.memories, data.facts)}</p>
      <table class="shares-table">
        <thead><tr><th>When</th><th>Actor</th><th>Event</th><th>Memory</th><th>Title</th><th>Placed</th></tr></thead>
        <tbody>
          ${events.map(e => `
            <tr class="${e.event === 'revoke' ? 'row-revoke' : ''}">
              <td>${esc(e.when)}</td><td>${esc(e.actor)}</td><td>${esc(e.event)}</td>
              <td>${factLink(e.fact_id, (e.fact_id || '').slice(0, 12))}</td><td>${esc(e.title)}</td><td>${esc(e.count || '')}</td>
            </tr>`).join('')}
        </tbody>
      </table>`;
  }

  // How a nomination ships, from its listing: narrated or redacted (the
  // scan minted the text that ships), else its span as written.
  function nominationForm(it) {
    if (it.distilled_id || it.form === 'narrate') return 'narrate';
    return (it.ship_ids || []).length ? 'redact' : 'raw';
  }

  // The facts a staged nomination came from, labelled by how it ships. A
  // narration or redaction leaves them private; a span shared as written
  // places these same facts, as the preview shows them (tool output left
  // out, filters applied), so they are not called private.
  function stagedSourcesDetails(it) {
    const minted = nominationForm(it) !== 'raw';
    return sourcesDetails(`sources=${encodeURIComponent(it.source_ids.join(','))}`,
      minted ? `source facts (private, not what's shared)` : 'source facts as captured (before tool output is left out and filters apply)',
      minted ? 'private' : 'captured');
  }

  // What sharing a nomination would publish, as the server previews it:
  // the text of each fact that ships, after tool-output collapse, share
  // filters and path scrubbing. The card shows it as is; nothing here
  // rewrites it.
  // A preview at the nomination's own target is cached for the life of
  // the list (shipPreviews, which the prefetch fills); one at a target
  // picked with Change is asked for afresh, since it is checked there.
  async function fetchShipPreview(id, to) {
    if (!to && shipPreviews.has(id)) return shipPreviews.get(id);
    let p;
    try {
      p = await api(`/api/staging/preview?id=${encodeURIComponent(id)}${to ? `&to=${encodeURIComponent(to)}` : ''}`);
    } catch (e) {
      p = { error: e.message };
    }
    if (!to && !p.error) shipPreviews.set(id, p);
    return p;
  }

  async function loadShipPreview(box, id, form, to) {
    showShipPreview(box, await fetchShipPreview(id, to), form);
  }

  // previewCard loads a card's preview at to and shows it, unless a
  // newer load for the same card started meanwhile: answers can arrive
  // out of order, and the card must show the target it names.
  async function previewCard(card, st, to) {
    const seq = st.previewSeq = (st.previewSeq || 0) + 1;
    const d = $('.ship-preview-toggle', card);
    d.dataset.loaded = '1';
    const p = await fetchShipPreview(card.dataset.id, to);
    if (seq !== st.previewSeq) return null;
    showShipPreview($('.ship-preview', d), p, d.dataset.form);
    return p;
  }

  function showShipPreview(box, p, form) {
    if (p.error) {
      box.innerHTML = `<div class="warning">Couldn't load what would be shared: ${esc(p.error)}</div>`;
      return;
    }
    const facts = p.facts || [];
    const dropped = p.dropped || [];
    const n = p.source_count;
    const from = `${n} source fact${n === 1 ? '' : 's'}`;
    let how;
    if (p.distilled || form === 'narrate') {
      how = `<strong>Narrated</strong> from ${from}: this text was written for sharing, and the sources stay private.`;
      if (p.narrated_why) how += ` Narrated because: ${esc(p.narrated_why)}`;
    } else if (form === 'redact') {
      how = `<strong>Redacted</strong> copy of ${from}: the originals stay private.`;
    } else {
      how = `${facts.length} fact${facts.length === 1 ? '' : 's'}, as ${facts.length === 1 ? 'it' : 'they'} would be shared: tool output left out where the rule collapses it, share filters applied, paths scrubbed.`;
    }
    const blocked = dropped.length ? `
      <div class="warning ship-dropped">Blocked by a drop rule, not shared:
        ${dropped.map(d => factLink(d, d.slice(0, 8) + '…')).join(' ')}</div>` : '';
    // Each fact shows the exact text that ships. Its Pretty switch, or
    // the page's, shows it rendered instead (Markdown; a tool call as its
    // command), drawn the first time it is wanted (see prettyprint.js).
    // An older server sends no source, and then a tool call is told by
    // its call line.
    const body = facts.length ? facts.map((f, i) => `
      <div class="ship-fact">
        <div class="ship-fact-head">
          <span>${facts.length > 1 ? `${i + 1}/${facts.length} · ` : ''}${factLink(f.id, (f.id || '').slice(0, 8) + '…')}</span>
          ${f.source ? `<span class="badge badge-${esc(f.source)}">${esc(f.source)}</span>` : ''}
          <button type="button" class="pretty-switch ship-pretty" role="switch" aria-checked="false" title="Render this fact's Markdown; off shows the exact text that ships"><span class="pretty-switch-label">Pretty</span><span class="pretty-switch-track" aria-hidden="true"><span class="pretty-switch-knob"></span></span></button>
        </div>
        <div class="ship-rendered"></div>
        <div class="fact-content ship-raw">${esc(f.content)}</div>
      </div>`).join('') : '<p class="muted">Nothing would be shared.</p>';
    box.innerHTML = `<p class="ship-how muted">${how}</p>${blocked}<div class="ship-facts">${body}</div>`;
    shipPretty.adopt(box, facts);
    $$('.ship-pretty', box).forEach(btn => btn.addEventListener('click', () => {
      shipPretty.toggleFact(btn.closest('.ship-fact'));
    }));
  }

  // How many previews the background prefetch loads at once. It leaves
  // room under the browser's six connections per host for a card that's
  // scrolled to, and for the page's other requests.
  const PREVIEW_PREFETCH = 3;

  // The preview is open on every card: one server call per nomination.
  // After the list renders, previews prefetch top-down a few at a time,
  // so reading down the list stays ahead of them. A card that nears the
  // viewport first jumps the queue and loads at once. A closed card
  // waits until it is opened.
  function wireShipPreviews(container) {
    const all = $$('details.ship-preview-toggle', container);
    let running = 0;
    let next = 0;
    // load starts a card's preview, once, and resolves when it is in.
    const load = d => {
      if (d.dataset.loaded || !d.open || !d.isConnected) return null;
      const st = cardState.get(d.dataset.id) || {};
      return previewCard(d.closest('.staging-item'), st, '');
    };
    const pump = () => {
      while (running < PREVIEW_PREFETCH && next < all.length) {
        const p = load(all[next++]);
        if (!p) continue;
        running++;
        p.finally(() => { running--; pump(); });
      }
    };
    const near = 'IntersectionObserver' in window ? new IntersectionObserver(entries => {
      entries.forEach(en => {
        if (!en.isIntersecting) return;
        near.unobserve(en.target);
        en.target.dataset.seen = '1';
        load(en.target);
      });
    }, { rootMargin: '400px' }) : null;
    all.forEach(d => {
      // A <details> inserted open fires toggle on its own, for every
      // card at once; so toggle loads only a card already in view, which
      // is the one a reader opened.
      d.addEventListener('toggle', () => { if (d.dataset.seen) load(d); });
      if (near) near.observe(d); else d.dataset.seen = '1';
    });
    pump();
  }

  // A nomination card's state between server calls. The card is drawn
  // once; each action repaints only its own head, notice and buttons, so
  // the previews and source facts keep whatever the reader opened. Where
  // a nomination is aimed is the server's (it.target_override, set by
  // retarget); the card keeps only what this page did to it.
  //   prev:     where it was aimed before the last change made here
  //             (undefined = none); Undo aims it back there
  //   shared:   {to, count} once shared from this card, until unshared
  //   gone:     'discarded' or 'forgotten'
  //   busy:     the action in flight ('share', 'unshare', 'retarget', …)
  const cardState = new Map();
  let shareTargets = null; // /api/staging/targets, fetched on first Change

  // The nomination's own aim: its rule's target, else the default.
  function nominationAim(it, defaultTarget) {
    return it.target || defaultTarget || '';
  }

  // Where sharing it sends it now: the target chosen for it, else its own.
  function nominationTo(it, defaultTarget) {
    return it.target_override || nominationAim(it, defaultTarget);
  }

  // decidedElsewhere reads a refused move: what became of a nomination
  // another surface decided since the page loaded ('shared', 'discarded',
  // 'forgotten', or 'decided' when the server didn't say), else ''.
  function decidedElsewhere(error) {
    const m = /\bis (shared|auto_shared|discarded), not awaiting review/.exec(error || '');
    if (m) return m[1] === 'discarded' ? 'discarded' : 'shared';
    if (/\bnomination \S+ not found/.test(error || '')) return 'forgotten';
    if (/\bis no longer awaiting review/.test(error || '')) return 'decided';
    return '';
  }

  function nominationHead(it, st, defaultTarget) {
    const aim = nominationAim(it, defaultTarget);
    if (st.shared) {
      const to = st.shared.to ? ` to <strong>${esc(st.shared.to)}</strong>` : '';
      return `<span class="badge-shared">Shared</span>${to} <span class="muted">${st.shared.elsewhere ? 'from elsewhere' : 'just now'}</span>`;
    }
    if (st.gone) return '';
    const quiet = st.picker || st.busy;
    const change = quiet ? '' : ` <button type="button" class="linkbtn" data-act="change">Change</button>`;
    const undo = quiet || (st.prev === undefined && !it.target_override) ? '' : ' <button type="button" class="linkbtn" data-act="undo">Undo</button>';
    const to = nominationTo(it, defaultTarget);
    // "changed from" names where Undo goes: the last aim this page saw,
    // else (after a reload) the nomination's own.
    const from = st.prev !== undefined ? st.prev : aim;
    if (from !== to && (st.prev !== undefined || it.target_override)) {
      return `Shares to <strong class="target-changed">${esc(to || 'no target')}</strong> <span class="muted">(changed from ${esc(from || 'no target')})</span>${change}${undo}`;
    }
    if (it.target) return `Shares to <strong>${esc(it.target)}</strong>${change}${undo}`;
    if (defaultTarget) return `Shares to <strong>${esc(defaultTarget)}</strong> <span class="muted">(your default target)</span>${change}${undo}`;
    return `Shares to your default target${change}${undo}`;
  }

  function nominationActions(it, st, defaultTarget) {
    if (st.shared) {
      if (!st.shared.to) return '';
      return `<button class="btn-unshare" data-act="unshare" ${st.busy ? 'disabled' : ''} title="Unshare it from ${esc(st.shared.to)} and put it back in review">${st.busy === 'unshare' ? 'Unsharing…' : 'Unshare'}</button>`;
    }
    const to = it.target_override;
    const cmd = `shmem share ${it.id}`;
    const off = st.busy || st.picker || st.loading ? 'disabled' : '';
    const label = st.busy === 'share' ? 'Sharing…' : (to ? `Share to ${to}` : 'Share');
    return `
      <button class="btn-accept" data-act="share" ${off} title="Same as: ${esc(cmd)}">${esc(label)}</button>
      <button class="btn-discard" data-act="forget" ${st.busy ? 'disabled' : ''} title="Clear it without deciding: a later scan may nominate it again">${st.busy === 'forget' ? 'Forgetting…' : 'Forget'}</button>
      <button class="btn-discard" data-act="discard" ${st.busy ? 'disabled' : ''} title="Turn it down for good: these facts are never nominated again">${st.busy === 'discard' ? 'Discarding…' : 'Discard'}</button>`;
  }

  // The picker: your projects and the spaces shared with you, filtered
  // by what's typed. Any text is allowed; the server checks it on use.
  function nominationPicker(it, st, defaultTarget) {
    const pk = st.picker;
    const current = nominationTo(it, defaultTarget);
    // Filter only once the reader types: the box opens holding the
    // current target, which would otherwise hide every other choice.
    const q = pk.typed ? pk.value.trim().toLowerCase() : '';
    const opt = (t, tag) => (q && !t.toLowerCase().includes(q)) ? '' :
      `<button type="button" class="target-opt${t === pk.value ? ' sel' : ''}" data-act="pick" data-val="${esc(t)}"><span>${esc(t)}</span><span class="muted">${esc(tag)}</span></button>`;
    const targets = shareTargets || pk.targets;
    let opts;
    if (!targets) {
      opts = '<p class="muted">Loading targets…</p>';
    } else {
      const own = (targets.own || []).map(t => opt(t, [t === defaultTarget ? 'default target' : '', t === current ? 'current' : ''].filter(Boolean).join(' · '))).join('');
      const shared = (targets.shared || []).map(t => opt(t, t === current ? 'current' : '')).join('');
      opts = (own ? `<div class="target-group">Your projects</div>${own}` : '') +
        (shared ? `<div class="target-group">Shared with you</div>${shared}` : '') +
        (targets.own_error ? `<div class="target-group">Couldn't list your projects: ${esc(targets.own_error)}</div>` : '') +
        (targets.shared_error ? `<div class="target-group">Couldn't list shared spaces: ${esc(targets.shared_error)}</div>` : '') +
        (!own && !shared ? '<div class="target-group">No match — Use this target checks what you typed</div>' : '');
    }
    // The server's unknown-target hint names its suggestion in quotes;
    // offer it as a button that fills it in.
    let bad = '';
    if (pk.error) {
      const m = pk.error.match(/did you mean "([^"]+)"\?/);
      bad = `<div class="target-bad">${esc(pk.error)}${m ? ` <button type="button" class="linkbtn" data-act="pick" data-val="${esc(m[1])}">Use ${esc(m[1])}</button>` : ''}</div>`;
    }
    return `
      <div class="target-picker">
        <label for="pick-${esc(it.id)}">Share to</label>
        <div class="target-row">
          <input id="pick-${esc(it.id)}" value="${esc(pk.value)}" autocomplete="off" spellcheck="false" ${pk.error ? 'aria-invalid="true" class="bad"' : ''}>
          <button type="button" data-act="use" ${pk.checking ? 'disabled' : ''}>${pk.checking ? 'Checking…' : 'Use this target'}</button>
          <button type="button" class="ghost" data-act="cancel">Cancel</button>
        </div>
        ${bad}
        <div class="target-opts" role="listbox" aria-label="Targets you can share to">${opts}</div>
      </div>`;
  }

  // Grouping by target. A card's group is where sharing it sends it now;
  // '' is no target at all (no rule target and no default target).
  const ALL_GROUPS = '*all*';
  const GROUP_KEY = 'shmem.nominations.group';
  function savedGroup() {
    // '' is a group of its own (No target), so only a missing key means All.
    try { return localStorage.getItem(GROUP_KEY) ?? ALL_GROUPS; } catch (e) { return ALL_GROUPS; }
  }
  function saveGroup(g) {
    try { localStorage.setItem(GROUP_KEY, g); } catch (e) { /* a convenience only */ }
  }
  function groupLabel(g) { return g || 'No target'; }

  function renderStagingItems(container, items, defaultTarget) {
    if (!items.length) {
      container.innerHTML = '<p class="muted">No nominations pending — working tree clean. (Your server scans new facts after they arrive; <code>shmem share scan</code> runs a scan now.)</p>';
      return;
    }
    const byID = new Map(items.map(it => [it.id, it]));
    // Each render starts from what the server lists: a card listed here
    // is pending, whatever it showed before (shared from this page and
    // since put back in review elsewhere, say). Only Undo's record of
    // where a card was aimed before survives a Refresh.
    const prevAim = new Map([...cardState].filter(([, st]) => st.prev !== undefined).map(([id, st]) => [id, st.prev]));
    cardState.clear();
    items.forEach(it => cardState.set(it.id, prevAim.has(it.id) ? { prev: prevAim.get(it.id) } : {}));
    shareTargets = null; // projects and grants may have changed
    // The target picker sits in the section's heading, beside Refresh.
    const toolbar = $('#nomination-toolbar') || container;
    toolbar.innerHTML = `<label for="nomination-group">Sharing target</label> <select id="nomination-group"></select>`;
    container.innerHTML = `
      <div class="nomination-list">${items.map(it => `
      <div class="fact-item staging-item" data-id="${esc(it.id)}">
        <div class="fact-meta">
          <span class="nomination-target"></span>
          <span class="muted">rule: ${esc(it.rule || 'default')}</span>
          <span class="fact-source">${esc(it.id)}</span>
          <span>${timeAgo(it.created)}</span>
          <span class="muted">${(it.source_ids || []).length} facts</span>
          ${it.note ? `<span class="muted">— ${esc(it.note)}</span>` : ''}
        </div>
        <div class="staging-picker"></div>
        <div class="fact-content"><strong>${esc(it.title)}</strong></div>
        ${it.summary ? `<div class="nomination-why"><span class="nomination-why-label">Why it was nominated</span> ${esc(it.summary)}</div>` : ''}
        <details class="ship-preview-toggle" data-id="${esc(it.id)}" data-form="${esc(nominationForm(it))}" open>
          <summary>What will be shared <span class="ship-for muted"></span></summary>
          <div class="ship-preview"><p class="muted">Loading…</p></div>
        </details>
        ${(it.source_ids || []).length ? stagedSourcesDetails(it) : ''}
        <div class="staging-notice"></div>
        <div class="staging-actions"></div>
      </div>`).join('')}</div>`;
    const list = $('.nomination-list', container);
    const select = $('#nomination-group', toolbar);
    // Every card's element, kept across layouts so a card moved between
    // groups keeps its open previews; a discarded or forgotten card's is
    // the line that replaced it. Placeholders mark where a moved card was.
    const cardEls = new Map($$('.staging-item', list).map(el => [el.dataset.id, el]));
    const placeholders = new Map();
    wireSourcesDetails(list);
    wireShipPreviews(list);
    items.forEach(it => paintNomination(cardEls.get(it.id), it, defaultTarget));

    const groupOf = it => nominationTo(it, defaultTarget);
    // Still to decide: neither shared from this page nor gone.
    const pending = it => { const st = cardState.get(it.id); return !st.shared && !st.gone; };
    let shown = savedGroup();

    // A moved card's placeholder sits in the group it left, while Undo
    // would take it back there.
    function placeholderFor(it) {
      const st = cardState.get(it.id);
      if (st.prev === undefined || st.prev === groupOf(it)) return null;
      let el = placeholders.get(it.id);
      if (!el) {
        el = document.createElement('div');
        el.className = 'staging-moved muted';
        el.dataset.id = it.id;
        placeholders.set(it.id, el);
      }
      const to = st.shared && st.shared.to ? st.shared.to : groupOf(it);
      let tail = st.busy === 'retarget' ? ' Moving back…'
        : st.shared ? (st.shared.elsewhere ? ' Shared from elsewhere.' : ' Shared there.')
        : st.gone ? ` ${st.gone[0].toUpperCase()}${st.gone.slice(1)} there.`
        : ' <button type="button" class="linkbtn" data-act="undo">Undo</button>';
      if (st.error && !st.shared && !st.gone) tail += ` <span class="warning-inline">${esc(st.error)}</span>`;
      el.innerHTML = `Moved “${esc(it.title)}” to <strong>${esc(groupLabel(to))}</strong>.${tail}`;
      return { el, from: st.prev };
    }

    function layout() {
      const counts = new Map();
      items.forEach(it => {
        const g = groupOf(it);
        if (!counts.has(g)) counts.set(g, 0);
        if (pending(it)) counts.set(g, counts.get(g) + 1);
      });
      if (shown !== ALL_GROUPS && !counts.has(shown)) {
        // A group emptied by moves stays selectable; a remembered one
        // that no nomination is in any more falls back to all.
        if (!select.options.length) shown = ALL_GROUPS;
        else counts.set(shown, 0);
      }
      const keys = [...counts.keys()].sort((a, b) =>
        (a === '') - (b === '') || (b === defaultTarget) - (a === defaultTarget) || a.localeCompare(b));
      const total = items.filter(pending).length;
      select.innerHTML = `<option value="${ALL_GROUPS}">All targets (${total})</option>` + keys.map(g =>
        `<option value="${esc(g)}">${esc(groupLabel(g))} (${counts.get(g)}${g && g === defaultTarget ? ', default target' : ''})</option>`).join('');
      select.value = shown;
      // The heading's count follows the picked target.
      const badge = $('#sharing-pending');
      if (badge) {
        badge.textContent = shown === ALL_GROUPS ? `${total} pending`
          : `${counts.get(shown)} pending in ${groupLabel(shown)} · ${total} in all`;
      }

      const nodes = [];
      for (const g of (shown === ALL_GROUPS ? keys : [shown])) {
        const here = [];
        for (const it of items) {
          if (groupOf(it) === g) {
            here.push(cardEls.get(it.id));
          } else if (shown !== ALL_GROUPS) {
            const ph = placeholderFor(it);
            if (ph && ph.from === g) here.push(ph.el);
          }
        }
        if (shown === ALL_GROUPS) {
          if (!here.length) continue;
          const h = document.createElement('h3');
          h.className = 'nomination-group-head';
          h.textContent = `${groupLabel(g)} (${counts.get(g)})`;
          nodes.push(h);
        } else if (!items.some(it => groupOf(it) === g && pending(it))) {
          const p = document.createElement('p');
          p.className = 'muted nomination-group-empty';
          p.textContent = `No nominations left for ${groupLabel(g)}.`;
          nodes.push(p);
        }
        nodes.push(...here);
      }
      list.replaceChildren(...nodes);
    }
    layout();

    select.addEventListener('change', () => {
      shown = select.value;
      saveGroup(shown);
      layout();
    });

    const cardOf = el => {
      const host = el.closest('.staging-item, .staging-moved');
      if (!host) return [];
      const id = host.dataset.id;
      return [cardEls.get(id), byID.get(id), cardState.get(id)];
    };

    // retarget aims the nomination at to on the server and records where
    // it was aimed before, for Undo. undo=true is Undo itself: it aims it
    // back and forgets that record.
    async function retarget(card, it, st, to, undo) {
      const before = nominationTo(it, defaultTarget);
      st.busy = 'retarget';
      st.error = st.notice = '';
      paintNomination(card, it, defaultTarget);
      layout();
      // Back to its own aim clears the choice, which needs no check of
      // the target (an own project may hold no facts yet).
      const send = to === nominationAim(it, defaultTarget) ? '' : to;
      const res = await postJSON('/api/staging/retarget', { id: it.id, to: send });
      st.busy = '';
      if (res.error) {
        // Decided elsewhere (the CLI, an agent, a scan's share rule)
        // since this page loaded: show it as decided, which also takes
        // Undo off its placeholder.
        const decided = decidedElsewhere(res.error);
        if (decided === 'shared') {
          // Where it went isn't known here: the card offers no Unshare,
          // which would have to name the space.
          st.shared = { to: '', elsewhere: true };
          st.notice = 'Already shared from elsewhere, so its target can no longer change. Refresh to see where it went.';
        } else if (decided) {
          st.gone = decided;
          const gone = document.createElement('div');
          gone.className = 'staging-gone muted';
          gone.dataset.id = it.id;
          gone.innerHTML = `<code>${esc(it.id)}</code> · “${esc(it.title)}” was ${esc(decided)} elsewhere.`;
          cardEls.set(it.id, gone);
          card.replaceWith(gone);
          layout();
          return false;
        } else {
          st.error = `Couldn't change the target: ${res.error}`;
        }
        paintNomination(card, it, defaultTarget);
        layout();
        return false;
      }
      it.target_override = res.target_override || '';
      shipPreviews.delete(it.id); // its preview at the old aim is stale
      if (undo) delete st.prev;
      else if (!res.unchanged) st.prev = before;
      paintNomination(card, it, defaultTarget);
      layout();
      return true;
    }

    container.addEventListener('click', async e => {
      const btn = e.target.closest('[data-act]');
      if (!btn || !container.contains(btn)) return;
      const [card, it, st] = cardOf(btn);
      if (!it) return;
      const act = btn.dataset.act;
      if (act === 'change') {
        st.picker = { value: nominationTo(it, defaultTarget), selectAll: true };
        st.notice = st.error = '';
        paintNomination(card, it, defaultTarget, true);
        if (!shareTargets) loadShareTargets(container, byID, defaultTarget);
      } else if (act === 'cancel') {
        st.picker = null;
        paintNomination(card, it, defaultTarget);
      } else if (act === 'pick' || act === 'use') {
        if (act === 'pick') st.picker.value = btn.dataset.val;
        await useTarget(card, it, st, defaultTarget, retarget);
      } else if (act === 'undo') {
        const back = st.prev !== undefined ? st.prev : nominationAim(it, defaultTarget);
        if (await retarget(card, it, st, back, true)) reloadPreview(card, it, st, defaultTarget);
      } else if (act === 'share') {
        await shareNomination(card, it, st, defaultTarget);
        layout();
      } else if (act === 'unshare') {
        await unshareNomination(card, it, st, defaultTarget);
        layout();
      } else if (act === 'forget' || act === 'discard') {
        st.busy = act;
        st.error = '';
        paintNomination(card, it, defaultTarget);
        const res = await postJSON(act === 'forget' ? '/api/staging/forget' : '/api/staging/discard', { id: it.id });
        st.busy = '';
        if (res.error) {
          st.error = res.error;
          paintNomination(card, it, defaultTarget);
          return;
        }
        st.gone = act === 'forget' ? 'forgotten' : 'discarded';
        const gone = document.createElement('div');
        gone.className = 'staging-gone muted';
        gone.dataset.id = it.id;
        gone.innerHTML = `${act === 'forget' ? 'Forgot' : 'Discarded'} <code>${esc(it.id)}</code> · “${esc(it.title)}”${act === 'forget' ? '. A later scan may nominate it again.' : '. These facts won’t be nominated again.'}`;
        cardEls.set(it.id, gone);
        card.replaceWith(gone);
        layout();
      }
    });
    container.addEventListener('input', e => {
      if (!e.target.matches('.target-picker input')) return;
      const [card, it, st] = cardOf(e.target);
      if (!st || !st.picker) return;
      st.picker.value = e.target.value;
      st.picker.typed = true;
      st.picker.error = '';
      paintNomination(card, it, defaultTarget, true);
    });
    container.addEventListener('keydown', e => {
      if (!e.target.matches('.target-picker input')) return;
      const [card, it, st] = cardOf(e.target);
      if (!st || !st.picker) return;
      if (e.key === 'Enter') {
        e.preventDefault();
        if (!st.picker.checking) useTarget(card, it, st, defaultTarget, retarget);
      } else if (e.key === 'Escape') {
        st.picker = null;
        paintNomination(card, it, defaultTarget);
      }
    });
  }

  // loadShareTargets fetches the picker's targets once per render and
  // repaints every card whose picker is open. A failure isn't kept: the
  // next Change asks again.
  let shareTargetsLoading = null;
  function loadShareTargets(container, byID, defaultTarget) {
    if (shareTargetsLoading) return;
    shareTargetsLoading = fetch('/api/staging/targets').then(r => r.json())
      .catch(err => ({ error: err.message }))
      .then(t => {
        shareTargetsLoading = null;
        if (t.error) {
          t = { own: [], shared: [], own_error: t.error };
        } else {
          shareTargets = t;
        }
        $$('.staging-item', container).forEach(card => {
          const st = cardState.get(card.dataset.id);
          if (!st || !st.picker) return;
          st.picker.targets = t;
          paintNomination(card, byID.get(card.dataset.id), defaultTarget);
        });
      });
  }

  async function postJSON(path, body) {
    try {
      return await fetch(path, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      }).then(r => r.json());
    } catch (e) {
      return { error: e.message };
    }
  }

  // paintNomination redraws one card's head, picker, notice and buttons
  // from its state. focusPicker keeps the caret in the picker's input.
  // movedDraftWarning: a redacted or narrated nomination was written to
  // follow its own target's "never share" rules. A move doesn't redo
  // that for the new one, so the card says so.
  function movedDraftWarning(it, st, defaultTarget) {
    const minted = it.distilled_id || (it.ship_ids && it.ship_ids.length);
    if (st.shared || !it.target_override || !minted) return '';
    const own = nominationAim(it, defaultTarget) || 'its own target';
    const kind = it.form === 'redact' ? 'redacted' : 'narrated';
    return `<div class="warning">This was ${kind} to follow ${esc(own)}’s never-share rules. Moving it doesn’t check it against ${esc(it.target_override)}’s, so read what will be shared before you share it.</div>`;
  }

  function paintNomination(card, it, defaultTarget, focusPicker) {
    const st = cardState.get(it.id) || {};
    if (!card || st.gone) return;
    $('.nomination-target', card).innerHTML = nominationHead(it, st, defaultTarget);
    const slot = $('.staging-picker', card);
    const input = $('.target-picker input', card);
    const caret = input && document.activeElement === input ? input.selectionStart : null;
    slot.innerHTML = st.picker ? nominationPicker(it, st, defaultTarget) : '';
    if (st.picker && (focusPicker || caret !== null)) {
      const el = $('.target-picker input', slot);
      el.focus();
      if (st.picker.selectAll) {
        // Opened on the current target: selected, so typing replaces it.
        el.select();
        st.picker.selectAll = false;
      } else {
        const at = caret !== null ? caret : el.value.length;
        el.setSelectionRange(at, at);
      }
    }
    $('.staging-notice', card).innerHTML =
      (st.notice ? `<div class="staging-ok">${st.notice}</div>` : '') +
      (st.error ? `<div class="warning">${esc(st.error)}</div>` : '') +
      movedDraftWarning(it, st, defaultTarget);
    $('.staging-actions', card).innerHTML = nominationActions(it, st, defaultTarget);
    card.classList.toggle('is-shared', !!st.shared);
    const to = st.shared ? st.shared.to : nominationTo(it, defaultTarget);
    const summary = $('.ship-preview-toggle > summary', card);
    if (summary) {
      summary.firstChild.textContent = st.shared ? 'What was shared ' : 'What will be shared ';
      $('.ship-for', summary).textContent = to ? `to ${to}` : '';
    }
  }

  // useTarget checks the typed target by previewing the nomination there:
  // the server refuses one it doesn't know (with its near-match hint)
  // and a bare name that isn't one of your projects. Only a target that
  // previews is taken: retarget then aims the nomination there on the
  // server, and its preview replaces the card's.
  async function useTarget(card, it, st, defaultTarget, retarget) {
    const val = st.picker.value.trim();
    if (!val) {
      st.picker.error = 'Type a project, or pick one from the list.';
      paintNomination(card, it, defaultTarget, true);
      return;
    }
    const aim = nominationAim(it, defaultTarget);
    if (val === nominationTo(it, defaultTarget)) {
      st.picker = null;
      paintNomination(card, it, defaultTarget);
      return;
    }
    const pk = st.picker;
    if (pk.checking) return;
    pk.checking = true;
    paintNomination(card, it, defaultTarget, true);
    const to = val === aim ? '' : val;
    const p = await fetchShipPreview(it.id, to);
    // Cancelled, or closed and opened again, while this check ran: the
    // answer belongs to a picker that's gone.
    if (st.picker !== pk) return;
    pk.checking = false;
    if (p.error) {
      pk.error = p.error;
      paintNomination(card, it, defaultTarget, true);
      return;
    }
    const picker = st.picker;
    st.picker = null;
    if (!await retarget(card, it, st, val, false)) {
      // Refused (say, these facts are already nominated there): the
      // picker comes back with the reason.
      st.picker = { ...picker, checking: false, error: st.error.replace(/^Couldn't change the target: /, '') };
      st.error = '';
      paintNomination(card, it, defaultTarget, true);
      return;
    }
    if (!to) {
      // Back to its own target: p was built for the target it just
      // left, since the server previews '' where the item is aimed.
      reloadPreview(card, it, st, defaultTarget);
      return;
    }
    st.loading = false;
    st.previewSeq = (st.previewSeq || 0) + 1; // older loads must not land on this one
    const d = $('.ship-preview-toggle', card);
    d.dataset.loaded = '1';
    showShipPreview($('.ship-preview', d), p, d.dataset.form);
  }

  function reloadPreview(card, it, st, defaultTarget) {
    st.loading = true;
    paintNomination(card, it, defaultTarget);
    $('.ship-preview', card).innerHTML = '<p class="muted">Loading…</p>';
    previewCard(card, st, '').then(p => {
      if (!p) return; // a newer load took over
      st.loading = false;
      paintNomination(card, it, defaultTarget);
    });
  }

  async function shareNomination(card, it, st, defaultTarget) {
    st.busy = 'share';
    st.notice = st.error = '';
    paintNomination(card, it, defaultTarget);
    // No target: the server sends it where it is aimed, the chosen
    // target included, as `shmem share <n-id>` would. expect is where
    // this card says it goes: refused if it was moved elsewhere since.
    const res = await postJSON('/api/staging/accept', { id: it.id, expect: nominationTo(it, defaultTarget) });
    st.busy = '';
    if (res.error) {
      st.error = `Couldn't share: ${res.error}`;
      paintNomination(card, it, defaultTarget);
      return;
    }
    const n = (res.fact_ids || []).length;
    st.shared = { to: res.target || nominationTo(it, defaultTarget), count: n };
    if (res.grant_warning) st.notice = `Shared, but: ${esc(res.grant_warning)}`;
    paintNomination(card, it, defaultTarget);
  }

  // unshareNomination undoes a share made from this card: what it placed
  // leaves every space first, then the nomination is back in review.
  async function unshareNomination(card, it, st, defaultTarget) {
    st.busy = 'unshare';
    st.error = st.notice = '';
    paintNomination(card, it, defaultTarget);
    const res = await postJSON('/api/staging/unshare', { id: it.id, from: st.shared.to });
    st.busy = '';
    if (res.error) {
      st.error = `Couldn't unshare: ${res.error}`;
      paintNomination(card, it, defaultTarget);
      return;
    }
    const from = st.shared.to;
    if (!res.restaged) {
      // It stays decided: either the unshare didn't reach the space, or
      // it did and returning the nomination to review failed. Unshare
      // again finishes either one.
      st.error = (res.failed || []).length
        ? `Couldn't unshare from ${from}: ${res.failed.join('; ')}. It stays shared; try Unshare again.`
        : `Unshared from ${from}, but couldn't put it back in review. Click Unshare again to finish.`;
      paintNomination(card, it, defaultTarget);
      return;
    }
    st.shared = null;
    st.notice = `Unshared ${res.count} fact${res.count === 1 ? '' : 's'} from <strong>${esc(from)}</strong>. Teammates' copies drop on their next sync. It's back in review.`;
    paintNomination(card, it, defaultTarget);
  }

  function renderMemoryList(container, memories) {
    if (!memories.length) {
      container.innerHTML = '<p class="muted">Nothing shared yet. <code>shmem share &lt;n-id&gt;</code> shares a nomination.</p>';
      return;
    }
    container.innerHTML = memories.map(m => `
      <div class="fact-item share-item">
        <div class="fact-meta">
          ${factLink(m.id)}
          <span class="badge ${m.status === 'published' ? 'badge-published' : ''}">${esc(m.status)}</span>
          <span>${esc(m.created)}</span>
          ${m.shared_by ? `<span class="muted">shared by ${esc(m.shared_by)}</span>` : ''}
          ${m.targets ? `<span class="muted">→ ${esc(m.targets)}</span>` : ''}
        </div>
        <div class="fact-content"><strong>${esc(m.title)}</strong></div>
        <details><summary class="muted">body</summary><div class="fact-content">${renderMarkdown(m.body || '')}</div></details>
        ${m.shared_by ? '' : sourcesDetails(`shared=${encodeURIComponent((m.fact_ids && m.fact_ids.length ? m.fact_ids : [m.id]).join(','))}&by=${encodeURIComponent(m.person || '')}`, 'sources')}
      </div>`).join('');
    wireSourcesDetails(container);
  }

  function renderSharesLog(container, entries) {
    if (!entries.length) {
      container.innerHTML = '<p class="muted">No sharing activity recorded.</p>';
      return;
    }
    container.innerHTML = `
      <table class="shares-table">
        <thead><tr><th>When</th><th>Actor</th><th>Action</th><th>Unit</th><th>Selector</th><th>Target</th><th>Detail</th></tr></thead>
        <tbody>
          ${entries.map(e => `
            <tr class="${e.action === 'revoke' || e.action === 'project-unshare' ? 'row-revoke' : ''}">
              <td title="${esc(e.timestamp)}">${timeAgo(e.timestamp)}</td>
              <td>${esc(e.actor_user || '')}</td>
              <td>${esc(e.action)}</td>
              <td>${esc(e.unit)}</td>
              <td>${factLink(e.selector)}</td>
              <td>${esc(e.target || '')}</td>
              <td class="muted">${esc((e.refs && e.refs.title) || e.note || '')}${(e.placed_ids || []).length > 1 ? ` · ${e.placed_ids.length} facts placed` : ''}</td>
            </tr>`).join('')}
        </tbody>
      </table>`;
  }
  // --- History ---
  //
  // A space read back as moments, one per share, dated by the facts it
  // holds rather than when it was shared. The server rebuilds moments from
  // the space's log (/api/history); text is what this machine holds.

  const historyState = { space: '', order: 'newest', q: '' };

  async function historyPage() {
    const app = $('#app');
    app.innerHTML = '<div class="spinner"></div>';
    const q = historyState.space ? `?space=${encodeURIComponent(historyState.space)}` : '';
    let res, data;
    try {
      res = await fetch(`/api/history${q}`);
      data = await res.json();
    } catch (e) {
      data = { error: e.message };
    }
    if (res && res.status === 403) {
      app.innerHTML = `
        <div class="section">
          <h2>History</h2>
          <p>History reads back what you have shared, space by space: one moment per share, on a timeline, with the text and an unshare for each.</p>
          <p class="muted">${esc(data.error || 'Sharing is not available.')}</p>
        </div>`;
      return;
    }
    if (data.error) {
      app.innerHTML = `<div class="section"><h2>History</h2><div class="warning">${esc(data.error)}</div></div>`;
      return;
    }
    const spaces = data.spaces || [];
    if (!spaces.length) {
      app.innerHTML = `
        <div class="section">
          <h2>History</h2>
          <p class="muted">You haven't shared into any space yet. Once you do (<code>shmem share</code>, a share rule, or <code>shmem share scan --since all</code> to replay your history), each space's shares are read back here.</p>
        </div>`;
      return;
    }
    historyState.space = data.space;
    const moments = data.moments || [];
    const facts = moments.reduce((n, m) => n + m.fact_ids.length, 0);
    const range = moments.length
      ? `${fmtDay(moments[0].start)} – ${fmtDay(moments[moments.length - 1].end)}`
      : '';

    app.innerHTML = `
      <div class="section">
        <div class="history-head">
          <h2>History</h2>
          <label class="muted">Space
            <select class="field" id="history-space">
              ${spaces.map(s => `<option value="${esc(s.name)}"${s.name === data.space ? ' selected' : ''}>${esc(s.name)} (${s.shared})</option>`).join('')}
            </select>
          </label>
        </div>
        <p class="muted">What <strong>${esc(data.space)}</strong> holds from you and others, one moment per share, dated by when the work happened.
        A moment keeps only the facts still in the space: unsharing removes them.</p>
        <div class="cards history-cards">
          <div class="card"><div class="value">${moments.length}</div><div class="label">Moments</div></div>
          <div class="card"><div class="value">${facts}</div><div class="label">Facts</div></div>
          <div class="card"><div class="value history-range">${esc(range) || '—'}</div><div class="label">Span</div></div>
        </div>
        <div id="history-timeline"></div>
      </div>
      <div class="section">
        <div class="history-controls">
          <input class="field" id="history-q" type="search" placeholder="Search this space's moments" value="${esc(historyState.q)}">
          <div class="insights-controls">
            <button class="range-btn${historyState.order === 'newest' ? ' active' : ''}" data-order="newest">Newest first</button>
            <button class="range-btn${historyState.order === 'oldest' ? ' active' : ''}" data-order="oldest">Oldest first</button>
          </div>
        </div>
        <div id="history-list"></div>
      </div>`;

    $('#history-space').addEventListener('change', e => {
      historyState.space = e.target.value;
      historyPage();
    });
    $$('[data-order]').forEach(b => b.addEventListener('click', () => {
      historyState.order = b.dataset.order;
      $$('[data-order]').forEach(x => x.classList.toggle('active', x === b));
      renderHistoryList(moments);
    }));
    $('#history-q').addEventListener('input', e => {
      historyState.q = e.target.value;
      renderHistoryList(moments);
    });

    renderHistoryTimeline($('#history-timeline'), moments);
    renderHistoryList(moments);
  }

  // weekOf is the Monday (local time) starting the week ts falls in.
  function weekOf(ts) {
    const d = new Date(ts);
    d.setHours(0, 0, 0, 0);
    d.setDate(d.getDate() - ((d.getDay() + 6) % 7));
    return d;
  }
  const weekKey = d => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
  const fmtDay = ts => new Date(ts).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });

  function renderHistoryTimeline(container, moments) {
    if (!moments.length) {
      container.innerHTML = '';
      return;
    }
    // Every week from the first moment to the last, empty ones included,
    // so the gaps read as gaps.
    const counts = {};
    moments.forEach(m => { const k = weekKey(weekOf(m.start)); counts[k] = (counts[k] || 0) + 1; });
    const weeks = [];
    const last = weekOf(moments[moments.length - 1].start);
    for (let d = weekOf(moments[0].start); d <= last; d.setDate(d.getDate() + 7)) {
      const k = weekKey(d);
      weeks.push({ date: k, count: counts[k] || 0 });
    }
    container.innerHTML = '<h3 class="history-sub muted">Moments per week</h3><div class="history-chart"></div>';
    renderBarChart($('.history-chart', container), weeks, 'moments', 'Week of ');
    $$('.bar-bar', container).forEach((bar, i) => {
      if (!weeks[i].count) return;
      bar.classList.add('bar-link');
      bar.addEventListener('click', () => {
        historyState.q = '';
        $('#history-q').value = '';
        renderHistoryList(moments);
        const el = document.getElementById(`week-${weeks[i].date}`);
        if (el) el.scrollIntoView({ behavior: 'smooth', block: 'start' });
      });
    });
  }

  function momentMatches(m, words) {
    if (!words.length) return true;
    const hay = [m.title, m.shared_by || '', ...m.facts.map(f => f.content)].join('\n').toLowerCase();
    return words.every(w => hay.includes(w));
  }

  function renderHistoryList(all) {
    const container = $('#history-list');
    if (!container) return;
    const words = historyState.q.toLowerCase().split(/\s+/).filter(Boolean);
    let moments = all.filter(m => momentMatches(m, words));
    if (historyState.order === 'newest') moments = moments.slice().reverse();
    if (!all.length) {
      container.innerHTML = '<p class="muted empty-pad">Nothing of what was shared here is still in the space.</p>';
      return;
    }
    if (!moments.length) {
      container.innerHTML = '<p class="muted empty-pad">No moment matches.</p>';
      return;
    }
    // Moments come in order, so a week's moments are consecutive.
    const groups = [];
    moments.forEach(m => {
      const k = weekKey(weekOf(m.start));
      if (!groups.length || groups[groups.length - 1].key !== k) groups.push({ key: k, moments: [] });
      groups[groups.length - 1].moments.push(m);
    });
    const byID = new Map(moments.map(m => [m.id, m]));
    container.innerHTML = `
      ${words.length ? `<div class="search-info">${moments.length} of ${all.length} moments match</div>` : ''}
      ${groups.map(g => `
        <div class="history-week" id="week-${g.key}">
          <h3 class="history-sub muted">Week of ${fmtDay(g.key + 'T00:00:00')} <span>· ${g.moments.length} moment${g.moments.length === 1 ? '' : 's'}</span></h3>
          ${g.moments.map(momentHTML).join('')}
        </div>`).join('')}`;

    // Full text is filled in when a moment is opened.
    $$('details.moment-text', container).forEach(d => d.addEventListener('toggle', () => {
      if (!d.open || d.dataset.filled) return;
      d.dataset.filled = '1';
      const m = byID.get(d.closest('.moment').dataset.id);
      $('.moment-facts', d).innerHTML = m.facts.map(f => `
        <div class="moment-fact">
          <div class="fact-meta">
            <span>${new Date(f.timestamp).toLocaleString()}</span>
            <span class="badge badge-${esc(f.source)}">${esc(f.source)}</span>
            ${factLink(f.id, f.id.slice(0, 12))}
          </div>
          <div class="fact-content">${highlight(f.content || '', words)}</div>
        </div>`).join('') +
        (m.missing ? `<p class="muted">${m.missing} more fact${m.missing === 1 ? '' : 's'} not on this machine yet: they arrive with sync.</p>` : '');
    }));

    $$('.btn-unshare', container).forEach(btn => btn.addEventListener('click', () => confirmUnshare(btn, byID.get(btn.dataset.id))));
  }

  // highlight escapes text, marking the search words: matched on the raw
  // text, so a word never lands inside an entity or an earlier <mark>.
  // markWords wraps each match of words in el's text in <mark>. It
  // works on text nodes, so it never matches inside markup or an
  // escaped entity (&#39;), whatever built el.
  function markWords(el, words) {
    if (!el || !words.length) return;
    const re = new RegExp(words.map(escRegex).join('|'), 'gi');
    const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
    const nodes = [];
    while (walker.nextNode()) nodes.push(walker.currentNode);
    for (const node of nodes) {
      const text = node.nodeValue;
      let at = 0, any = false;
      const frag = document.createDocumentFragment();
      for (const m of text.matchAll(re)) {
        if (!m[0]) continue;
        any = true;
        frag.appendChild(document.createTextNode(text.slice(at, m.index)));
        const mark = document.createElement('mark');
        mark.textContent = m[0];
        frag.appendChild(mark);
        at = m.index + m[0].length;
      }
      if (!any) continue;
      frag.appendChild(document.createTextNode(text.slice(at)));
      node.parentNode.replaceChild(frag, node);
    }
  }

  function highlight(text, words) {
    if (!words.length) return esc(text);
    const re = new RegExp(words.map(escRegex).join('|'), 'gi');
    let out = '', at = 0;
    for (const m of text.matchAll(re)) {
      if (!m[0]) continue;
      out += esc(text.slice(at, m.index)) + `<mark>${esc(m[0])}</mark>`;
      at = m.index + m[0].length;
    }
    return out + esc(text.slice(at));
  }

  function momentHTML(m) {
    const n = m.fact_ids.length;
    const when = m.start.slice(0, 10) === m.end.slice(0, 10) ? fmtDay(m.start) : `${fmtDay(m.start)} – ${fmtDay(m.end)}`;
    const title = m.title || (m.missing === n ? 'Not on this machine yet' : m.head);
    return `
      <div class="fact-item moment" data-id="${esc(m.id)}">
        <div>
          <div class="fact-meta">
            <span title="${m.dated_by_share ? 'Dated by when it was shared: its facts are not on this machine' : 'When its facts were written'}">${esc(when)}${m.dated_by_share ? ' (shared)' : ''}</span>
            <span class="badge">${n} fact${n === 1 ? '' : 's'}</span>
            <span>${m.own ? 'shared by you' : `shared by ${esc(m.shared_by || 'a teammate')}`}</span>
            <span title="${esc(m.shared_at)}">shared ${timeAgo(m.shared_at)}</span>
          </div>
          <div class="fact-content"><strong>${highlight(title, historyState.q.toLowerCase().split(/\s+/).filter(Boolean))}</strong></div>
          <details class="moment-text"><summary class="muted">full text</summary><div class="moment-facts"></div></details>
        </div>
        <div class="moment-actions">
          ${m.own ? `<button class="btn-unshare" data-id="${esc(m.id)}" title="Pull this moment back out of the space">Unshare</button>` : ''}
        </div>
      </div>`;
  }

  function confirmUnshare(btn, m) {
    const box = btn.parentElement;
    const n = m.fact_ids.length;
    box.innerHTML = `
      <div class="confirm-delete">
        <span>Unshare ${n} fact${n === 1 ? '' : 's'} from ${esc(historyState.space)}? Readers drop ${n === 1 ? 'it' : 'them'} on their next sync; the unshare stays on the space's record.</span>
        <button class="btn-danger" data-confirm>Unshare</button>
        <button data-cancel>Cancel</button>
      </div>`;
    $('[data-cancel]', box).addEventListener('click', () => {
      box.innerHTML = `<button class="btn-unshare" data-id="${esc(m.id)}" title="Pull this moment back out of the space">Unshare</button>`;
      $('.btn-unshare', box).addEventListener('click', e => confirmUnshare(e.currentTarget, m));
    });
    $('[data-confirm]', box).addEventListener('click', async e => {
      e.currentTarget.disabled = true;
      e.currentTarget.textContent = 'Unsharing…';
      let res;
      try {
        res = await fetch('/api/history/unshare', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ space: historyState.space, id: m.id }),
        }).then(r => r.json());
      } catch (err) {
        res = { error: err.message };
      }
      if (res.error) {
        box.innerHTML = `<span class="text-danger">${esc(res.error)}</span>`;
        return;
      }
      historyPage();
    });
  }

  // pruneSummary renders a bulk delete's result: facts deleted, shared
  // spaces they were retracted from, and facts kept because a space the
  // user can only read still holds them.
  // How many facts a delete left in place: kept maps each to the spaces
  // still holding it.
  const keptCount = data => Object.keys(data.kept || {}).length;

  function pruneSummary(data) {
    let msg = `Deleted ${data.deleted} fact${data.deleted !== 1 ? 's' : ''}.`;
    if (data.retracted_from && data.retracted_from.length) {
      msg += ` Retracted from ${data.retracted_from.join(', ')}.`;
    }
    if (keptCount(data)) {
      msg += ` Kept ${keptCount(data)}: still in a shared space you can only read.`;
    }
    if (data.not_found) {
      msg += ` ${data.not_found} already deleted elsewhere.`;
    }
    return msg;
  }

  function escRegex(s) {
    return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  }

  function timeAgo(ts) {
    if (!ts) return '';
    const diff = Date.now() - new Date(ts).getTime();
    const mins = Math.floor(diff / 60000);
    if (mins < 1) return 'just now';
    if (mins < 60) return `${mins}m ago`;
    const hours = Math.floor(mins / 60);
    if (hours < 24) return `${hours}h ago`;
    const days = Math.floor(hours / 24);
    if (days < 30) return `${days}d ago`;
    return `${Math.floor(days / 30)}mo ago`;
  }
})();

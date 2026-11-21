// Heading anchors and copy buttons for rendered markdown. No dependencies.
// The website and the docs ship identical copies of this file.
(function () {
  document.querySelectorAll('.prose h2[id], .prose h3[id]').forEach(function (h) {
    var a = document.createElement('a');
    a.href = '#' + h.id;
    a.className = 'anchor-link';
    a.textContent = '#';
    a.setAttribute('aria-label', 'Link to this section');
    h.appendChild(a);
  });

  document.querySelectorAll('.prose pre').forEach(function (pre) {
    var wrap = document.createElement('div');
    wrap.className = 'code-wrap';
    pre.parentNode.insertBefore(wrap, pre);
    wrap.appendChild(pre);
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'copy-code';
    btn.textContent = 'Copy';
    btn.addEventListener('click', function () {
      var text = pre.innerText.replace(/\n$/, '');
      copy(text, btn, commandType(text));
    });
    wrap.appendChild(btn);
  });

  document.querySelectorAll('[data-copy]').forEach(function (btn) {
    btn.addEventListener('click', function () {
      copy(btn.getAttribute('data-copy'), btn.querySelector('.btn-label') || btn,
        btn.getAttribute('data-copy-type') || 'other');
    });
  });

  // command_type for the GA code_copy event, from a code block's first line.
  // Buttons with data-copy set it with data-copy-type instead.
  // The install match is pinned to shmem's own script, so other installers
  // (Ollama's curl | sh, say) count as "other".
  function commandType(text) {
    var first = text.trim().split('\n')[0].replace(/^\$\s*/, '').trim();
    if (/shmem\.secondmoment\.ai\/docs\/install\.sh\s*\|\s*sh/.test(first)) return 'install';
    if (/^shmem ask\b/.test(first)) return 'ask';
    if (/^Install shmem: https:\/\/shmem\.secondmoment\.ai\/docs\/?$/.test(first)) return 'agent_prompt';
    return 'other';
  }

  // Sends nothing unless GA is loaded, i.e. the visitor consented and this
  // isn't a staging build; an opt-out also sets GA's own disable flag.
  function track(type) {
    if (typeof window.gtag === 'function') {
      window.gtag('event', 'code_copy', { command_type: type });
    }
  }

  function copy(text, labelEl, type) {
    track(type);
    var label = labelEl.getAttribute('data-label') || labelEl.textContent;
    labelEl.setAttribute('data-label', label);
    var flash = function (msg) {
      labelEl.textContent = msg;
      setTimeout(function () { labelEl.textContent = label; }, 1500);
    };
    var fallback = function () {
      var ta = document.createElement('textarea');
      ta.value = text;
      ta.setAttribute('readonly', '');
      ta.style.position = 'absolute';
      ta.style.left = '-9999px';
      document.body.appendChild(ta);
      ta.select();
      var ok = false;
      try { ok = document.execCommand('copy'); } catch (e) {}
      document.body.removeChild(ta);
      flash(ok ? 'Copied' : 'Copy failed');
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () { flash('Copied'); }, fallback);
    } else {
      fallback();
    }
  }
})();

(function () {
  // 1. Copy buttons on all code blocks
  for (const btn of document.querySelectorAll('.cp-btn')) {
    btn.addEventListener('click', async () => {
      const code = btn.closest('.code-wrap')?.querySelector('pre code')?.textContent || '';
      await navigator.clipboard.writeText(code).catch(() => {});
      btn.textContent = 'Copied ✓';
      setTimeout(() => (btn.textContent = 'Copy'), 1400);
    });
  }

  // 2. Interactive progressive-disclosure tabs (with URL #hash deep-linking)
  function activateTab(group, key) {
    if (!group || !key) return;
    const btns = group.querySelectorAll('.tab-btn[data-tab]');
    const panels = group.querySelectorAll('.tab-panel[data-panel]');
    let matched = false;
    for (const b of btns) {
      const on = b.getAttribute('data-tab') === key;
      b.classList.toggle('on', on);
      b.setAttribute('aria-selected', on ? 'true' : 'false');
      if (on) matched = true;
    }
    if (!matched) return;
    for (const p of panels) {
      p.classList.toggle('on', p.getAttribute('data-panel') === key);
    }
  }

  for (const group of document.querySelectorAll('[data-tabs]')) {
    for (const btn of group.querySelectorAll('.tab-btn[data-tab]')) {
      btn.addEventListener('click', () => {
        const key = btn.getAttribute('data-tab');
        activateTab(group, key);
        if (group.hasAttribute('data-hash-tabs') && key) {
          try { history.replaceState(null, '', '#' + key); } catch (_) {}
        }
      });
    }
  }

  function syncHashTabs() {
    const h = (location.hash || '').replace(/^#/, '').trim();
    if (!h) return;
    for (const group of document.querySelectorAll('[data-tabs]')) {
      activateTab(group, h);
    }
  }
  syncHashTabs();
  window.addEventListener('hashchange', syncHashTabs);

  // 3. Mobile scroll-to-content polish
  function scrollToContent(smooth) {
    const target = document.getElementById('content');
    if (!target) return;
    const top = Math.max(0, Math.round(target.getBoundingClientRect().top + window.scrollY - 64));
    window.scrollTo({ top, behavior: smooth ? 'smooth' : 'auto' });
  }
  if (location.hash === '#content') {
    const target = document.getElementById('content');
    if (target && target.getBoundingClientRect().top > 120) {
      requestAnimationFrame(() => scrollToContent(false));
    }
  }
})();

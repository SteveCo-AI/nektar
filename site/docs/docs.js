(function () {
  // 1. Copy helper with green checkmark feedback
  async function copyText(text, btn, idleLabel) {
    if (!text) return;
    try {
      await navigator.clipboard.writeText(text);
    } catch (_) {
      const ta = document.createElement('textarea');
      ta.value = text;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); } catch (_) {}
      document.body.removeChild(ta);
    }
    btn.textContent = 'Copied ✓';
    btn.classList.add('copied');
    setTimeout(() => {
      btn.textContent = idleLabel;
      btn.classList.remove('copied');
    }, 1600);
  }

  for (const btn of document.querySelectorAll('.cp-btn')) {
    const idle = btn.textContent || 'Copy';
    btn.addEventListener('click', () => {
      const explicit = btn.getAttribute('data-copy');
      if (explicit) {
        copyText(explicit, btn, idle);
        return;
      }
      const promptP = btn.closest('.prompt-card')?.querySelector('p');
      if (promptP) {
        copyText(promptP.textContent.trim(), btn, idle);
        return;
      }
      const code = btn.closest('.code-wrap')?.querySelector('pre code')?.textContent || '';
      copyText(code, btn, idle);
    });
  }

  // 2. Interactive tabs with Global Tab Sync (localStorage) + URL #hash deep-linking
  function activateTab(group, key) {
    if (!group || !key) return false;
    const btns = group.querySelectorAll('.tab-btn[data-tab]');
    const panels = group.querySelectorAll('.tab-panel[data-panel]');
    let matched = false;
    for (const b of btns) {
      const on = b.getAttribute('data-tab') === key;
      b.classList.toggle('on', on);
      b.setAttribute('aria-selected', on ? 'true' : 'false');
      if (on) matched = true;
    }
    if (!matched) return false;
    for (const p of panels) {
      p.classList.toggle('on', p.getAttribute('data-panel') === key);
    }
    return true;
  }

  function storageKey(syncName) {
    return 'nektar_docs_tab_' + syncName;
  }

  function applySyncedTabs(syncName, key) {
    if (!syncName || !key) return;
    try { localStorage.setItem(storageKey(syncName), key); } catch (_) {}
    for (const g of document.querySelectorAll('[data-tabs][data-sync="' + syncName + '"]')) {
      activateTab(g, key);
    }
  }

  // Restore saved tab preferences across pages
  for (const group of document.querySelectorAll('[data-tabs][data-sync]')) {
    const syncName = group.getAttribute('data-sync');
    try {
      const saved = localStorage.getItem(storageKey(syncName));
      if (saved) activateTab(group, saved);
    } catch (_) {}
  }

  // Bind clicks
  for (const group of document.querySelectorAll('[data-tabs]')) {
    const syncName = group.getAttribute('data-sync');
    for (const btn of group.querySelectorAll('.tab-btn[data-tab]')) {
      btn.addEventListener('click', () => {
        const key = btn.getAttribute('data-tab');
        if (syncName) {
          applySyncedTabs(syncName, key);
        } else {
          activateTab(group, key);
        }
        if (group.hasAttribute('data-hash-tabs') && key) {
          try { history.replaceState(null, '', '#' + key); } catch (_) {}
        }
      });
    }
  }

  // Hash deep-links take priority over localStorage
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

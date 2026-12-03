(function () {
  // 1. Copy buttons on code blocks
  async function copyText(text, btn, idle) {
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
    btn.textContent = 'Copied';
    btn.classList.add('copied');
    setTimeout(() => {
      btn.textContent = idle;
      btn.classList.remove('copied');
    }, 1400);
  }

  for (const btn of document.querySelectorAll('.cp-btn')) {
    const idle = btn.textContent || 'Copy';
    btn.addEventListener('click', () => {
      const code = btn.closest('.code-wrap')?.querySelector('pre code')?.textContent || '';
      copyText(code, btn, idle);
    });
  }

  // 2. Tabs with localStorage sync + URL #hash deep-linking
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

  for (const group of document.querySelectorAll('[data-tabs][data-sync]')) {
    const syncName = group.getAttribute('data-sync');
    try {
      const saved = localStorage.getItem('nektar_docs_tab_' + syncName);
      if (saved) activateTab(group, saved);
    } catch (_) {}
  }

  for (const group of document.querySelectorAll('[data-tabs]')) {
    const syncName = group.getAttribute('data-sync');
    for (const btn of group.querySelectorAll('.tab-btn[data-tab]')) {
      btn.addEventListener('click', () => {
        const key = btn.getAttribute('data-tab');
        if (syncName) {
          try { localStorage.setItem('nektar_docs_tab_' + syncName, key); } catch (_) {}
          for (const g of document.querySelectorAll('[data-tabs][data-sync="' + syncName + '"]')) {
            activateTab(g, key);
          }
        } else {
          activateTab(group, key);
        }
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

  // 3. Auto-build GitDocs "On this page" right TOC from h2[id]
  const main = document.querySelector('.doc-main');
  const shell = document.querySelector('.shell');
  if (main && shell) {
    const headings = Array.from(main.querySelectorAll('h2[id]'));
    if (headings.length > 0) {
      const aside = document.createElement('aside');
      aside.className = 'toc';
      aside.setAttribute('aria-label', 'On this page');

      const lbl = document.createElement('div');
      lbl.className = 'toc-lbl';
      lbl.textContent = 'On this page';
      aside.appendChild(lbl);

      const list = document.createElement('nav');
      list.className = 'toc-list';
      const links = headings.map((h) => {
        const a = document.createElement('a');
        a.href = '#' + h.id;
        a.textContent = h.textContent.trim();
        list.appendChild(a);
        return { id: h.id, el: h, a };
      });
      aside.appendChild(list);
      shell.appendChild(aside);

      function updateActive() {
        let current = links[0];
        const y = window.scrollY + 96;
        for (const item of links) {
          if (item.el.offsetTop <= y) current = item;
        }
        for (const item of links) {
          item.a.classList.toggle('on', item === current);
        }
      }
      updateActive();
      window.addEventListener('scroll', updateActive, { passive: true });
    }
  }
})();

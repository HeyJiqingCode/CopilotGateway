// Shared helpers for the login page and the model catalog.
const CGW = (() => {
  const LANG_KEY = 'cgw_lang';
  const THEME_KEY = 'cgw_theme';

  // Language is remembered per browser. Each page keeps its own copy after
  // load, so switching still works when storage is blocked.
  function getLang() {
    let saved = null;
    try { saved = localStorage.getItem(LANG_KEY); } catch { /* storage blocked */ }
    if (saved === 'zh' || saved === 'en') return saved;
    return navigator.language.startsWith('zh') ? 'zh' : 'en';
  }

  function setLang(lang) {
    try { localStorage.setItem(LANG_KEY, lang); } catch { /* storage blocked */ }
    document.documentElement.lang = lang === 'zh' ? 'zh-CN' : 'en';
  }

  // Theme defaults to the OS color scheme until the user toggles it explicitly.
  function getTheme() {
    let saved = null;
    try { saved = localStorage.getItem(THEME_KEY); } catch { /* storage blocked */ }
    if (saved === 'light' || saved === 'dark') return saved;
    return window.matchMedia?.('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  }

  function applyTheme(theme) {
    document.documentElement.dataset.theme = theme;
    document.documentElement.style.colorScheme = theme;
  }

  function setTheme(theme) {
    try { localStorage.setItem(THEME_KEY, theme); } catch { /* storage blocked */ }
    applyTheme(theme);
  }

  function toggleTheme() {
    const next = getTheme() === 'dark' ? 'light' : 'dark';
    setTheme(next);
    return next;
  }

  // Apply immediately when loaded in <head> so the page never flashes the wrong theme.
  applyTheme(getTheme());
  window.matchMedia?.('(prefers-color-scheme: dark)').addEventListener?.('change', e => {
    let saved = null;
    try { saved = localStorage.getItem(THEME_KEY); } catch { /* storage blocked */ }
    if (!saved) applyTheme(e.matches ? 'dark' : 'light');
  });

  function esc(value) {
    return String(value ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
  }

  function icon(name, cls = '') {
    return `<svg class="icon ${cls}" aria-hidden="true"><use href="/web/assets/icons.svg#${name}"></use></svg>`;
  }

  // Toasts sit in the top-right corner, never in the layout, and close after 3 s
  // unless hovered or focused. Identical messages are not stacked.
  function toast(message, type = 'success') {
    let host = document.querySelector('.toasts');
    if (!host) {
      host = document.createElement('div');
      host.className = 'toasts';
      host.setAttribute('role', 'status');
      host.setAttribute('aria-live', 'polite');
      document.body.appendChild(host);
    }
    for (const el of host.children) {
      if (el.dataset.key === type + message) return;
    }
    const el = document.createElement('div');
    el.className = `toast toast-${type}`;
    el.dataset.key = type + message;
    el.innerHTML = `<span class="toast-icon">${icon(type === 'error' ? 'circle-alert' : 'circle-check')}</span><span class="toast-text">${esc(message)}</span>`;
    host.appendChild(el);
    while (host.children.length > 4) host.firstElementChild.remove();

    let timer;
    const start = () => { timer = setTimeout(() => el.remove(), 3000); };
    const stop = () => clearTimeout(timer);
    el.addEventListener('mouseenter', stop);
    el.addEventListener('mouseleave', start);
    el.addEventListener('focusin', stop);
    el.addEventListener('focusout', start);
    start();
  }

  return { getLang, setLang, getTheme, setTheme, toggleTheme, esc, icon, toast };
})();

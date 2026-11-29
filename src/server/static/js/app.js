'use strict';

document.querySelectorAll('input[data-indeterminate]').forEach((input) => {
  input.indeterminate = true;
});

const navToggle = document.getElementById('nav-toggle');
const navPanel = document.getElementById('mobile-navigation');
if (navToggle && navPanel) {
  const navLinks = [...navPanel.querySelectorAll('a[href], button:not([disabled]), [tabindex]:not([tabindex="-1"])')];
  const updateNavigation = () => {
    const header = document.querySelector('.site-header .container');
    const links = document.querySelector('#navigation.nav-links');
    const brand = document.querySelector('.site-brand');
    const actions = document.querySelector('.site-header-actions');
    if (header && links && brand && actions && window.innerWidth >= 768) {
      const gap = Number.parseFloat(getComputedStyle(header).columnGap) || 0;
      const required = [...links.children].reduce((width, item) => width + item.getBoundingClientRect().width, 0);
      const available = header.clientWidth - brand.getBoundingClientRect().width - actions.getBoundingClientRect().width - gap * 2;
      document.documentElement.classList.toggle('nav-collapsed', required > available);
    } else {
      document.documentElement.classList.remove('nav-collapsed');
    }
  };
  const closeNavigation = (restoreFocus) => {
    navToggle.checked = false;
    navToggle.setAttribute('aria-expanded', 'false');
    navPanel.inert = true;
    if (restoreFocus) navToggle.focus();
  };
  navPanel.inert = true;
  navToggle.setAttribute('aria-expanded', 'false');
  navToggle.addEventListener('change', () => {
    navToggle.setAttribute('aria-expanded', String(navToggle.checked));
    navPanel.inert = !navToggle.checked;
    if (navToggle.checked) navLinks[0]?.focus();
    else if (navPanel.contains(document.activeElement)) navToggle.focus();
  });
  navPanel.addEventListener('keydown', (event) => {
    if (!event.target.matches('.nav-close') || (event.key !== 'Enter' && event.key !== ' ')) return;
    event.preventDefault();
    event.target.click();
  });
  document.addEventListener('keydown', (event) => {
    if (!navToggle.checked) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      closeNavigation(true);
      return;
    }
    if (event.key !== 'Tab') return;
    const first = navLinks[0];
    const last = navLinks[navLinks.length - 1];
    if (event.shiftKey && (document.activeElement === first || !navPanel.contains(document.activeElement))) {
      event.preventDefault();
      last?.focus();
    } else if (!event.shiftKey && (document.activeElement === last || !navPanel.contains(document.activeElement))) {
      event.preventDefault();
      first?.focus();
    }
  });
  window.addEventListener('resize', updateNavigation, {passive: true});
  window.addEventListener('load', updateNavigation, {once: true});
  updateNavigation();
}

const toastEntries = new Map();
const toastQueue = [];
let nextToastID = 0;
const toastDurations = {
  success: Math.max(0, Number.parseFloat(document.body?.dataset.toastDuration) || 0) * 1000,
  info: Math.max(0, Number.parseFloat(document.body?.dataset.toastDuration) || 0) * 1000,
  warning: Math.max(0, Number.parseFloat(document.body?.dataset.toastWarningDuration) || 0) * 1000,
  error: 0,
};

function dismissToast(id) {
  const key = String(id);
  const entry = toastEntries.get(key);
  if (!entry) return;
  if (entry.timer) window.clearTimeout(entry.timer.timeout);
  const queuedIndex = toastQueue.indexOf(key);
  if (queuedIndex >= 0) toastQueue.splice(queuedIndex, 1);
  toastEntries.delete(key);
  if (!entry.toast.isConnected) return;
  entry.toast.dataset.state = 'closing';
  entry.toast.inert = true;
  let finished = false;
  const finish = () => {
    if (finished) return;
    finished = true;
    entry.toast.remove();
    const container = document.getElementById('toast-container');
    const next = toastQueue.shift();
    if (container && next) displayToast(next, container);
  };
  entry.toast.addEventListener('transitionend', finish, {once: true});
  window.setTimeout(finish, 200);
}

function dismissAllToasts() {
  for (const entry of toastEntries.values()) {
    if (entry.timer) window.clearTimeout(entry.timer.timeout);
  }
  toastEntries.clear();
  toastQueue.length = 0;
  document.getElementById('toast-container')?.replaceChildren();
}

function displayToast(id, container) {
  const entry = toastEntries.get(id);
  if (!entry || entry.toast.isConnected || container.childElementCount >= 5) return;
  container.prepend(entry.toast);
  if (!entry.timer || entry.timer.remaining <= 0) return;
  entry.timer.started = performance.now();
  entry.timer.timeout = window.setTimeout(() => dismissToast(id), entry.timer.remaining);
}

function showToast(message, type = 'info') {
  const container = document.getElementById('toast-container');
  if (!container) return null;
  const toastType = Object.hasOwn(toastDurations, type) ? type : 'info';
  const id = String(++nextToastID);
  const toast = document.createElement('div');
  toast.className = `toast toast-${toastType}`;
  toast.dataset.toastId = id;
  toast.setAttribute('role', 'alert');
  toast.setAttribute('aria-live', 'polite');
  const icon = document.createElement('span');
  icon.className = 'toast-icon';
  icon.setAttribute('aria-hidden', 'true');
  icon.textContent = {success: '✓', error: '✗', warning: '⚠', info: 'ℹ'}[toastType];
  const text = document.createElement('span');
  text.className = 'toast-message';
  text.textContent = String(message);
  const close = document.createElement('button');
  close.className = 'btn btn-icon toast-close';
  close.type = 'button';
  close.setAttribute('aria-label', container.dataset.dismissLabel || 'Dismiss');
  close.textContent = '×';
  close.addEventListener('click', () => dismissToast(id));
  toast.addEventListener('click', () => dismissToast(id));
  toast.append(icon, text, close);
  const duration = toastDurations[toastType];
  const entry = {toast, timer: null};
  if (duration > 0) {
    const progress = document.createElement('div');
    progress.className = 'toast-progress';
    toast.appendChild(progress);
    const timer = {remaining: duration, started: 0, timeout: 0};
    toast.addEventListener('pointerenter', () => {
      if (!timer.timeout) return;
      window.clearTimeout(timer.timeout);
      timer.timeout = 0;
      timer.remaining = Math.max(0, timer.remaining - (performance.now() - timer.started));
    });
    toast.addEventListener('pointerleave', () => {
      if (timer.remaining > 0 && toast.isConnected) {
        timer.started = performance.now();
        timer.timeout = window.setTimeout(() => dismissToast(id), timer.remaining);
      }
      else dismissToast(id);
    });
    entry.timer = timer;
  }
  toastEntries.set(id, entry);
  if (container.childElementCount < 5) displayToast(id, container);
  else toastQueue.push(id);
  return id;
}

document.addEventListener('keydown', (event) => {
  if (event.key === 'Escape') {
    const topmost = document.querySelector('#toast-container > [data-toast-id]');
    if (topmost) dismissToast(topmost.dataset.toastId);
  }
});

window.showToast = showToast;
window.dismissToast = dismissToast;
window.dismissAllToasts = dismissAllToasts;

if ('serviceWorker' in navigator) {
  window.addEventListener('load', async () => {
    try {
      const registration = await navigator.serviceWorker.register('/sw.js', {scope: '/'});
      let updateAccepted = false;
      let reloaded = false;
      navigator.serviceWorker.addEventListener('controllerchange', () => {
        if (updateAccepted && !reloaded) {
          reloaded = true;
          window.location.reload();
        }
      });

      const showUpdate = async (worker) => {
        if (!worker || document.getElementById('pwa-update')) return;
        const language = document.documentElement.lang || 'en';
        let messages = {};
        try {
          const response = await fetch(`/locales/${encodeURIComponent(language)}.json`, {cache: 'no-store'});
          if (response.ok) messages = (await response.json()).pwa || {};
        } catch {}
        const banner = document.createElement('aside');
        banner.id = 'pwa-update';
        banner.className = 'pwa-update';
        banner.setAttribute('role', 'status');
        const text = document.createElement('p');
        text.textContent = messages.update_available || 'A new version is ready.';
        const button = document.createElement('button');
        button.type = 'button';
        button.textContent = messages.update_now || 'Update now';
        button.addEventListener('click', () => {
          updateAccepted = true;
          worker.postMessage('SKIP_WAITING');
          window.setTimeout(() => {
            if (!reloaded) {
              reloaded = true;
              window.location.reload();
            }
          }, 5000);
        });
        banner.append(text, button);
        document.body.prepend(banner);
      };

      if (registration.waiting && navigator.serviceWorker.controller) showUpdate(registration.waiting);
      registration.addEventListener('updatefound', () => {
        const worker = registration.installing;
        if (!worker) return;
        worker.addEventListener('statechange', () => {
          if (worker.state === 'installed' && navigator.serviceWorker.controller) showUpdate(worker);
        });
      });
    } catch {
      // Service worker installation is an optional enhancement.
    }
  });
}

const queryForm = document.getElementById('query');
if (queryForm) {
  queryForm.addEventListener('submit', async (event) => {
    event.preventDefault();
    const response = await fetch('/api/v1/server/graphql', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({query: document.getElementById('source').value}),
    });
    document.getElementById('result').textContent = JSON.stringify(await response.json(), null, 2);
  });
}

// Native dialog markup opens with commandfor where supported; showModal is the HTML5-only fallback for browsers without that command.
document.addEventListener('click', (event) => {
  const opener = event.target.closest('[data-js-dialog-open]');
  if (!opener) return;
  const dialog = document.querySelector(opener.dataset.jsDialogOpen);
  if (dialog instanceof HTMLDialogElement && !dialog.open) dialog.showModal();
});

document.addEventListener('keydown', (event) => {
  if (event.key !== 'Tab') return;
  const dialog = document.querySelector('dialog:modal');
  if (!dialog) return;
  const focusable = [...dialog.querySelectorAll('a[href],button:not([disabled]),input:not([disabled]),select:not([disabled]),textarea:not([disabled]),[tabindex]:not([tabindex="-1"])')]
    .filter((element) => element.getClientRects().length > 0);
  if (focusable.length === 0) {
    event.preventDefault();
    dialog.focus();
    return;
  }
  const first = focusable[0];
  const last = focusable[focusable.length - 1];
  if (event.shiftKey && (document.activeElement === first || !dialog.contains(document.activeElement))) {
    event.preventDefault();
    last.focus();
  } else if (!event.shiftKey && (document.activeElement === last || !dialog.contains(document.activeElement))) {
    event.preventDefault();
    first.focus();
  }
});

document.addEventListener('click', (event) => {
  if (event.target instanceof HTMLDialogElement && event.target.matches(':modal')) event.target.close();
});

document.addEventListener('click', async (event) => {
  const button = event.target.closest('.copy-btn[data-copy], .copy-btn[data-copy-target]');
  if (!button || button.disabled) return;

  const target = button.dataset.copyTarget ? document.getElementById(button.dataset.copyTarget) : null;
  const text = button.dataset.copy || target?.textContent || button.previousElementSibling?.textContent || '';
  if (!text.trim()) return;

  const icon = button.querySelector('.copy-icon');
  const label = button.querySelector('.copy-text');
  const liveRegion = button.querySelector('[aria-live="polite"]') || button.parentElement.querySelector('[aria-live="polite"]');
  const originalIcon = icon?.textContent;
  const originalLabel = label?.textContent;
  try {
    await navigator.clipboard.writeText(text.trim());
    const copied = button.dataset.copiedLabel;
    if (icon) icon.textContent = '✓';
    if (label && copied) label.textContent = copied;
    if (liveRegion && liveRegion !== label) liveRegion.textContent = copied || '';
    button.classList.add('copied');
    window.setTimeout(() => {
      if (icon && originalIcon !== undefined) icon.textContent = originalIcon;
      if (label && originalLabel !== undefined) label.textContent = originalLabel;
      if (liveRegion && liveRegion !== label) liveRegion.textContent = '';
      button.classList.remove('copied');
    }, 2000);
  } catch {
    const failure = button.dataset.copyFailureLabel;
    if (liveRegion && failure) liveRegion.textContent = failure;
  }
});

document.addEventListener('click', (event) => {
  const dialog = event.target;
  if (!(dialog instanceof HTMLDialogElement) || !dialog.matches(':modal')) return;

  const bounds = dialog.getBoundingClientRect();
  const inside = event.clientX >= bounds.left && event.clientX <= bounds.right &&
    event.clientY >= bounds.top && event.clientY <= bounds.bottom;
  if (!inside) dialog.close();
});

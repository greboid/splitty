// Small page-level behaviours: confirm dialogs for destructive forms,
// plus service-worker registration for offline/installable (PWA) support.

// This module is loaded with ?v=<asset version>, which the service worker
// reuses as its cache version: a rebuild changes the worker's URL, forcing
// a reinstall and a clean cache.
const assetVersion = new URL(import.meta.url).searchParams.get('v');

if ('serviceWorker' in navigator) {
  window.addEventListener('load', () => {
    navigator.serviceWorker.register(`/sw.js?v=${assetVersion}`)
      .catch((err) => console.error('service worker registration failed', err));
  });
}

// The device supplies its push token here. Sending it with every page
// keeps it tied to the current session, which is what notifications follow.
const native = window.webkit?.messageHandlers?.splitty;
if (native && 'push' in document.documentElement.dataset) {
  native.postMessage('pushToken')
    .then((token) => token && fetch('/devices', { method: 'POST', body: new URLSearchParams({ token }) }))
    .catch((err) => console.error('registering for notifications failed', err));
}

const forms = document.querySelectorAll('form.js-confirm[data-confirm]');

// Mobile drawer: the sidebar slides in behind the Menu button.
const sidebar = document.getElementById('sidebar');
const navToggle = document.querySelector('.nav-toggle');
const backdrop = document.getElementById('backdrop');

if (sidebar && navToggle) {
  const setOpen = (open) => {
    document.body.classList.toggle('sidebar-open', open);
    navToggle.setAttribute('aria-expanded', String(open));
  };
  navToggle.addEventListener('click', () => setOpen(!document.body.classList.contains('sidebar-open')));
  backdrop?.addEventListener('click', () => setOpen(false));
  document.addEventListener('keydown', (event) => {
    if (event.key !== 'Escape' || !document.body.classList.contains('sidebar-open')) return;
    setOpen(false);
    navToggle.focus();
  });
  sidebar.addEventListener('click', (event) => {
    // Navigate and put the drawer away in one tap.
    if (event.target.closest('a')) setOpen(false);
  });
}

for (const form of forms) {
  form.addEventListener('submit', (event) => {
    if (!form.dataset.confirm) return; // nothing to lose
    event.preventDefault();
    const label = form.dataset.confirmLabel || event.submitter?.textContent.trim() || 'Confirm';
    confirmDialog(form.dataset.confirm, label)
      .then((ok) => {
        if (ok) form.submit(); // doesn't fire another submit event
      });
  });
}

// Settle-up: choosing a different pair fills in what that pair owes, unless
// the amount was typed by hand.
const settleForm = document.querySelector('.settle-form[data-debts]');
if (settleForm) {
  const debts = JSON.parse(settleForm.dataset.debts);
  const { from, to, amount } = settleForm.elements;
  let typed = false;
  amount.addEventListener('input', () => { typed = amount.value !== ''; });
  const refill = () => {
    if (typed) return;
    const debt = debts.find((d) => String(d.from) === from.value && String(d.to) === to.value);
    amount.value = debt ? debt.amount : '';
  };
  from.addEventListener('change', refill);
  to.addEventListener('change', refill);
}

// A new invite link: the buttons only appear where they can work.
const inviteLink = document.getElementById('invite-link');
if (inviteLink) {
  const copy = document.getElementById('invite-copy');
  copy.hidden = false;
  copy.addEventListener('click', async () => {
    inviteLink.select();
    try {
      // navigator.clipboard is missing on plain HTTP.
      if (navigator.clipboard) await navigator.clipboard.writeText(inviteLink.value);
      else if (!document.execCommand('copy')) throw new Error('copy refused');
      copy.textContent = 'Copied';
    } catch {
      copy.textContent = 'Copy failed';
    }
  });
  const share = document.getElementById('invite-share');
  if (navigator.share) {
    share.hidden = false;
    share.addEventListener('click', () => {
      navigator.share({ title: 'Splitty invite', url: inviteLink.value }).catch(() => {});
    });
  }
}

// Secure cookies are dropped over plain HTTP, except on localhost.
const insecureWarning = document.getElementById('insecure-warning');
if (insecureWarning && !window.isSecureContext) insecureWarning.hidden = false;

// Drop-down menus close when clicking elsewhere.
document.addEventListener('click', (event) => {
  for (const menu of document.querySelectorAll('details.menu[open]')) {
    if (!menu.contains(event.target)) menu.open = false;
  }
});

// Sidebar "+" buttons open a dialog; without JS they link to the page that has
// the same form.
for (const opener of document.querySelectorAll('[data-dialog]')) {
  const dialog = document.getElementById(opener.dataset.dialog);
  if (!dialog) continue;
  opener.addEventListener('click', (event) => {
    if (event.ctrlKey || event.metaKey || event.shiftKey) return; // open in a new tab
    event.preventDefault();
    dialog.showModal();
  });
  dialog.querySelector('[data-close]').addEventListener('click', () => dialog.close());
  dialog.addEventListener('close', () => dialog.querySelector('form').reset());
  closeOnOutsideClick(dialog);
}

// Uses the press rather than the click, so that dragging a text selection out
// of the dialog doesn't close it.
function closeOnOutsideClick(dialog) {
  let pressedOutside = false;
  const isOutside = ({ clientX: x, clientY: y }) => {
    const box = dialog.getBoundingClientRect();
    return x < box.left || x > box.right || y < box.top || y > box.bottom;
  };
  dialog.addEventListener('pointerdown', (event) => { pressedOutside = isOutside(event); });
  dialog.addEventListener('click', () => {
    if (pressedOutside) dialog.close();
    pressedOutside = false;
  });
}

function confirmDialog(message, label) {
  return new Promise((resolve) => {
    const dialog = document.createElement('dialog');
    dialog.className = 'dialog';
    const text = document.createElement('p');
    text.textContent = message;
    const buttons = document.createElement('div');
    buttons.className = 'dialog-buttons';
    const cancel = document.createElement('button');
    cancel.type = 'button';
    cancel.className = 'btn btn-ghost';
    cancel.textContent = 'Cancel';
    const ok = document.createElement('button');
    ok.type = 'button';
    ok.className = 'btn btn-danger';
    ok.textContent = label;
    buttons.append(cancel, ok);
    dialog.append(text, buttons);
    document.body.append(dialog);

    let confirmed = false;
    cancel.addEventListener('click', () => dialog.close());
    ok.addEventListener('click', () => {
      confirmed = true;
      dialog.close();
    });
    dialog.addEventListener('close', () => {
      dialog.remove();
      resolve(confirmed);
    });
    closeOnOutsideClick(dialog);
    dialog.showModal();
  });
}

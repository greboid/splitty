// The expense form editor: payers, five split modes and live validation.
//
// It takes over the #form-dynamic section of the expense form, initialised
// from the JSON payload embedded by the server in #form-payload. All state
// lives here; rows are rendered as real named inputs so a plain form POST
// carries everything back to the server, which re-validates independently.
//
// scan.js populates the itemization editor by dispatching an
// 'expense-form:set-items' CustomEvent with {items, total}; scanned tax and
// tip arrive as ordinary items in the list. The total also fills the amount
// when there is a single payer and it is still empty.

import { parseAmount, formatAmount } from './util.js';

const payloadEl = document.getElementById('form-payload');
const dynamic = document.getElementById('form-dynamic');
if (payloadEl && dynamic) {
  init(JSON.parse(payloadEl.dataset.payload));
}

function init(payload) {
  const state = {
    members: payload.members || [],
    mode: payload.mode || 'even',
    payers: (payload.payments || []).map((p) => ({ id: p.id, amount: p.amount || '' })),
    participants: new Set(payload.participants || []),
    exact: new Map(Object.entries(payload.exact || {}).map(([k, v]) => [Number(k), v])),
    percent: new Map(Object.entries(payload.percent || {}).map(([k, v]) => [Number(k), v])),
    shares: new Map(Object.entries(payload.shares || {}).map(([k, v]) => [Number(k), v])),
    items: (payload.items || []).map((it) => ({
      description: it.description || '',
      amount: it.amount || '',
      people: new Set(it.people || []),
    })),
  };
  if (state.payers.length === 0) {
    state.payers.push({ id: state.members[0] ? state.members[0].id : 0, amount: '' });
  }

  // Only even mode submits its participants, so reopening an expense saved in
  // another mode would otherwise offer an even split between nobody.
  if (state.mode !== 'even' && state.participants.size === 0) {
    state.participants = new Set(state.members.map((m) => m.id));
  }

  const form = document.getElementById('expense-form');
  const description = document.getElementById('description');
  const date = document.getElementById('date');
  // With one payer this is their amount; with several it shows the total.
  const amount = document.getElementById('amount');
  amount.addEventListener('input', () => {
    if (state.payers.length === 1) state.payers[0].amount = amount.value;
    updateHint();
  });
  const hint = el('p', 'form-hint split-summary');

  form.noValidate = true; // validate() covers the same ground, in one style
  form.addEventListener('submit', (event) => {
    error = validate();
    showError();
    if (error) {
      event.preventDefault();
      form.querySelector(error.at)?.focus();
    }
  });
  form.addEventListener('input', recheckError);
  form.addEventListener('change', recheckError);

  // --- draft autosave ------------------------------------------------------
  // When the form backs a server-side draft (data-autosave), every change is
  // PUT to the draft, so a refresh or process kill on mobile loses nothing.
  // The body is the same urlencoded field set the submit posts; the server
  // stores it verbatim and re-validates on render and submit.
  const autosaveURL = form.dataset.autosave;
  const draftStatus = document.getElementById('draft-status');
  const cancelForm = document.getElementById('cancel-draft');
  let dirty = false;
  let flushing = false;
  let ready = false;

  const formBody = () => new URLSearchParams(new FormData(form)).toString();

  function setDraftStatus(text) {
    if (draftStatus) draftStatus.textContent = text;
  }

  function scheduleAutosave() {
    if (!autosaveURL || !ready) return;
    cancelForm.dataset.confirm = cancelForm.dataset.confirmStarted;
    dirty = true;
    if (flushing) return; // a flush loop is already running; it picks this up
    flushing = true;
    setTimeout(flushAutosave, 400);
  }

  async function flushAutosave() {
    try {
      while (dirty) {
        dirty = false;
        setDraftStatus('Saving…');
        const res = await fetch(autosaveURL, {
          method: 'PUT',
          headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
          body: formBody(),
          keepalive: true,
        });
        if (!res.ok) throw new Error(`autosave failed (${res.status})`);
        if (!dirty) setDraftStatus('Draft saved');
      }
    } catch {
      // Stay dirty: the next edit retries, as do the online and pagehide
      // handlers below.
      dirty = true;
      setDraftStatus('Not saved — check your connection');
    }
    flushing = false;
  }

  // Mobile PWAs kill the page without warning: grab any unsaved change at
  // the last moment. keepalive lets the request outlive the page.
  function flushNow() {
    if (!autosaveURL || !dirty) return;
    dirty = false;
    fetch(autosaveURL, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: formBody(),
      keepalive: true,
    }).then((res) => { if (!res.ok) dirty = true; }, () => { dirty = true; });
  }
  window.addEventListener('pagehide', flushNow);
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'hidden') flushNow();
  });
  // Connectivity back after an offline stretch: push whatever is pending.
  window.addEventListener('online', () => {
    if (autosaveURL && dirty && !flushing) {
      flushing = true;
      flushAutosave();
    }
  });

  form.addEventListener('input', scheduleAutosave);
  form.addEventListener('change', scheduleAutosave);

  document.addEventListener('expense-form:set-items', (event) => {
    const detail = event.detail || {};
    if (Array.isArray(detail.items)) {
      state.items = detail.items.map((it) => ({
        description: it.description || '',
        amount: it.amount || '',
        people: new Set(it.people || []),
      }));
      state.mode = 'itemized';
    }
    // Only fill Amount paid for a single untouched payer row: with several
    // payers the receipt total says nothing about how the payment split.
    if (detail.total && state.payers.length === 1 && !state.payers[0].amount) {
      state.payers[0].amount = detail.total;
    }
    render();
    if (detail.merchant) {
      if (!description.value) description.value = detail.merchant;
    }
    if (detail.date) date.value = detail.date;
    recheckError();
  });

  const memberName = (id) => {
    const m = state.members.find((m) => m.id === id);
    return m ? m.name : `#${id}`;
  };
  const memberOptions = (selected) => state.members.map((m) =>
    `<option value="${m.id}"${m.id === selected ? ' selected' : ''}>${escapeHTML(m.name)}</option>`
  ).join('');

  function total() {
    return state.payers.reduce((sum, p) => sum + (parseAmount(p.amount) || 0), 0);
  }

  // evenSplit mirrors money.Allocate: remainder to the earliest participants.
  function evenSplit(amount, ids) {
    if (ids.length === 0) return [];
    const parts = ids.map(() => Math.floor(amount / ids.length));
    let rem = amount - parts.reduce((a, b) => a + b, 0);
    for (let i = 0; rem > 0; i++, rem--) parts[i] += 1;
    return parts;
  }

  // weightedSplit mirrors money.AllocateByWeights (largest remainder).
  function weightedSplit(amount, weights) {
    const sum = weights.reduce((a, b) => a + b, 0);
    if (sum <= 0) return weights.map(() => 0);
    const parts = weights.map((w) => Math.floor((amount * w) / sum));
    let rem = amount - parts.reduce((a, b) => a + b, 0);
    const gaps = weights.map((w, i) => amount * w - parts[i] * sum);
    while (rem > 0) {
      let best = 0;
      for (let i = 1; i < gaps.length; i++) if (gaps[i] > gaps[best]) best = i;
      parts[best] += 1;
      gaps[best] -= sum;
      rem--;
    }
    return parts;
  }

  function itemPeople(item) {
    return item.people.has('all') ? state.members.map((m) => m.id) : [...item.people].map(Number);
  }

  function itemizedTotals() {
    const perUser = new Map();
    let subtotal = 0;
    for (const item of state.items) {
      const amt = item.amount.trim() === '' ? 0 : (parseAmount(item.amount) || 0);
      subtotal += amt;
      const people = itemPeople(item);
      const parts = evenSplit(amt, people);
      people.forEach((id, i) => perUser.set(id, (perUser.get(id) || 0) + parts[i]));
    }
    return { subtotal, perUser };
  }

  // validate returns null or {message, at}: at selects the field to fix.
  // whole marks problems with the split as a whole rather than one field.
  function validate() {
    const problem = (message, at, whole = false) => ({ message, at, whole });
    if (!description.value.trim()) return problem('Please describe the expense.', '#description');
    const single = state.payers.length === 1;
    for (const [i, p] of state.payers.entries()) {
      if (p.amount.trim() !== '' && parseAmount(p.amount) === null) {
        return problem('Enter an amount like 12.50.', single ? '#amount' : `[name="payer_amount_${i}"]`);
      }
    }
    if (total() <= 0) {
      return problem('Enter the amount paid.', single ? '#amount' : '[name="payer_amount_0"]');
    }
    const split = validateSplit(problem);
    if (split) return split;
    if (!date.value) return problem('Please pick a date.', '#date');
    return null;
  }

  function validateSplit(problem) {
    const first = state.members[0]?.id;
    switch (state.mode) {
      case 'even':
        if (state.participants.size === 0) {
          return problem('Select at least one person to split between.', '.checkbox-all input', true);
        }
        return null;
      case 'exact': {
        let sum = 0;
        for (const [id, v] of state.exact) {
          const amt = v.trim() === '' ? 0 : parseAmount(v);
          if (amt === null) return problem('Enter an amount like 12.50.', `[name="exact_${id}"]`);
          sum += amt;
        }
        if (sum !== total()) {
          return problem(`Exact shares add up to ${formatAmount(sum)}, but the total is ${formatAmount(total())}.`,
            `[name="exact_${first}"]`, true);
        }
        return null;
      }
      case 'percent': {
        let sum = 0;
        for (const [id, v] of state.percent) {
          const p = v.trim() === '' ? 0 : parseAmount(v); // hundredths of a percent
          if (p === null) return problem('Enter a number like 33.33.', `[name="percent_${id}"]`);
          sum += p;
        }
        if (sum !== 10000) return problem(`Percentages add up to ${sum / 100}%, not 100%.`, `[name="percent_${first}"]`, true);
        return null;
      }
      case 'shares': {
        let any = false;
        for (const [id, v] of state.shares) {
          if (v.trim() !== '' && !/^\d+$/.test(v.trim())) return problem('Enter a whole number.', `[name="shares_${id}"]`);
          if (parseInt(v, 10) > 0) any = true;
        }
        if (!any) return problem('Give at least one person a share.', `[name="shares_${first}"]`, true);
        return null;
      }
      case 'itemized': {
        if (state.items.length === 0) return problem('Add at least one item.', '.add-item', true);
        for (const [i, item] of state.items.entries()) {
          if (!item.description.trim()) return problem('Describe this item.', `[name="item_desc_${i}"]`);
          if (item.amount.trim() !== '' && parseAmount(item.amount) === null) {
            return problem('Enter an amount like 12.50.', `[name="item_amount_${i}"]`);
          }
          if (item.people.size === 0) return problem('Choose who this item is for.', `[name="item_people_${i}"]`);
        }
        const { subtotal } = itemizedTotals();
        if (subtotal !== total()) {
          return problem(`The items add up to ${formatAmount(subtotal)}, but the total is ${formatAmount(total())}.`,
            '[name="item_amount_0"]', true);
        }
        return null;
      }
    }
    return problem('Unknown split mode.', '.mode-tab', true);
  }

  function remainingHTML() {
    const tot = total();
    switch (state.mode) {
      case 'even': {
        const ids = [...state.participants];
        if (tot <= 0 || ids.length === 0) return '';
        const parts = evenSplit(tot, ids);
        return ids.map((id, i) => `${escapeHTML(memberName(id))}: ${formatAmount(parts[i])}`).join(' · ');
      }
      case 'exact': {
        let sum = 0;
        for (const v of state.exact.values()) sum += (v.trim() === '' ? 0 : parseAmount(v)) || 0;
        return remainingPiece(tot - sum, tot, false);
      }
      case 'percent': {
        let sum = 0;
        for (const v of state.percent.values()) sum += parseAmount(v) || 0;
        const rem = (10000 - sum) / 100;
        return remainingPiece(rem, 0, true);
      }
      case 'shares': {
        const entries = [...state.shares.entries()]
          .filter(([, v]) => parseInt(v, 10) > 0)
          .sort((a, b) => a[0] - b[0]);
        if (tot <= 0 || entries.length === 0) return '';
        const parts = weightedSplit(tot, entries.map(([, v]) => parseInt(v, 10)));
        return entries.map(([id], i) => `${escapeHTML(memberName(id))}: ${formatAmount(parts[i])}`).join(' · ');
      }
      case 'itemized': {
        const { subtotal, perUser } = itemizedTotals();
        const rem = tot - subtotal;
        let assigned = 0;
        const people = [...perUser.keys()].sort((a, b) => a - b)
          .map((id) => {
            assigned += perUser.get(id);
            return `${escapeHTML(memberName(id))}: ${formatAmount(perUser.get(id))}`;
          })
          .join(' · ');
        const unassigned = subtotal - assigned;
        return `Items: ${formatAmount(subtotal)}` +
          (people ? ` · ${people}` : '') +
          (unassigned > 0 ? ` · <span class="remaining-bad">unassigned: ${formatAmount(unassigned)}</span>` : '') +
          ' · ' + remainingPiece(rem, tot, false);
      }
    }
    return '';
  }

  function remainingPiece(rem, tot, isPercent) {
    if (isPercent) {
      if (Math.abs(rem) < 0.001) {
        return '<span class="remaining-ok">remaining: 0%</span>';
      }
      return `<span class="remaining-bad">remaining: ${rem}%</span>`;
    }
    if (tot <= 0) {
      return '<span class="remaining-bad">no amount paid yet</span>';
    }
    if (Math.abs(rem) < 1) {
      return `<span class="remaining-ok">remaining: ${formatAmount(0)}</span>`;
    }
    return `<span class="remaining-bad">remaining: ${formatAmount(rem)}</span>`;
  }

  // --- errors --------------------------------------------------------------

  let error = null;

  // showError displays the current error beside the field it is about.
  function showError() {
    document.getElementById('form-error')?.remove(); // from the server
    form.querySelector('.field-error')?.remove();
    for (const field of form.querySelectorAll('[aria-describedby="field-error"]')) {
      field.removeAttribute('aria-invalid');
      field.removeAttribute('aria-describedby');
    }
    const field = error && form.querySelector(error.at);
    if (!field) return;
    const text = el('p', 'field-error', error.message);
    text.id = 'field-error';
    field.setAttribute('aria-describedby', text.id);
    if (!error.whole) field.setAttribute('aria-invalid', 'true');

    const row = field.closest('.payer-row, .split-row');
    const item = field.closest('.item-table tr');
    if (error.whole) field.closest('fieldset').append(text);
    else if (row) row.after(text);
    else if (item) item.querySelector('.item-people').after(text);
    else field.closest('.field').append(text);
  }

  // recheckError drops the error once its field is fixed. It never brings up
  // the next one: that waits for another submit.
  function recheckError() {
    if (!error) {
      document.getElementById('form-error')?.remove();
      return;
    }
    const now = validate();
    error = now && now.at === error.at ? now : null;
    showError();
  }

  // --- rendering -----------------------------------------------------------

  // render rebuilds the payers and the split. focus selects what to focus
  // afterwards, as whatever had it is replaced.
  function render(focus) {
    const modeInput = document.createElement('input');
    modeInput.type = 'hidden';
    modeInput.name = 'split_mode';
    modeInput.value = state.mode;
    dynamic.replaceChildren(modeInput, payersFieldset(), splitFieldset());

    const single = state.payers.length === 1;
    amount.readOnly = !single;
    if (single) {
      amount.name = 'payer_amount_0';
      amount.value = state.payers[0].amount;
    } else {
      amount.removeAttribute('name');
    }

    updateHint();
    recheckError();
    if (focus) form.querySelector(focus)?.focus();
    // Mode switches and row add/remove never fire input events.
    scheduleAutosave();
  }

  function payersFieldset() {
    const fs = el('fieldset');
    fs.append(el('legend', null, 'Paid by'));
    const single = state.payers.length === 1;
    state.payers.forEach((payer, i) => {
      const row = el('div', single ? 'payer-row payer-single' : 'payer-row');
      const select = document.createElement('select');
      select.name = `payer_id_${i}`;
      select.setAttribute('aria-label', 'Who paid');
      select.innerHTML = memberOptions(payer.id);
      select.value = String(payer.id);
      select.addEventListener('change', () => { payer.id = Number(select.value); });
      row.append(select);
      if (!single) {
        const paid = document.createElement('input');
        paid.type = 'text';
        paid.name = `payer_amount_${i}`;
        paid.inputMode = 'decimal';
        paid.placeholder = '0.00';
        paid.value = payer.amount;
        paid.setAttribute('aria-label', `Amount paid by payer ${i + 1}`);
        paid.addEventListener('input', () => { payer.amount = paid.value; updateHint(); });
        row.append(paid, removeButton(`Remove payer ${i + 1}`, () => {
          state.payers.splice(i, 1);
          render('.add-payer');
        }));
      }
      fs.append(row);
    });
    const add = el('button', 'add-link add-payer', '+ Add another payer');
    add.type = 'button';
    add.addEventListener('click', () => {
      const used = new Set(state.payers.map((p) => p.id));
      const next = state.members.find((m) => !used.has(m.id)) || state.members[0];
      state.payers.push({ id: next ? next.id : 0, amount: '' });
      render(`[name="payer_id_${state.payers.length - 1}"]`);
    });
    fs.append(add);
    return fs;
  }

  function splitFieldset() {
    const fs = el('fieldset');
    fs.append(el('legend', null, 'Split'));
    const tabs = el('div', 'mode-tabs');
    for (const [mode, label] of [
      ['even', 'Evenly'], ['exact', 'Exact amounts'], ['percent', 'Percentages'],
      ['shares', 'Shares'], ['itemized', 'Items'],
    ]) {
      const tab = el('button', 'mode-tab');
      tab.type = 'button';
      tab.textContent = label;
      tab.setAttribute('aria-pressed', String(state.mode === mode));
      tab.addEventListener('click', () => { state.mode = mode; render('.mode-tab[aria-pressed="true"]'); });
      tabs.append(tab);
    }
    fs.append(tabs, modeBody(), hint);
    return fs;
  }

  function modeBody() {
    switch (state.mode) {
      case 'even': return evenBody();
      case 'exact': return perMemberBody('exact', 'Exact amounts', (m) => state.exact.get(m.id) || '', (m, v) => state.exact.set(m.id, v));
      case 'percent': return percentBody();
      case 'shares': return sharesBody();
      case 'itemized': return itemizedBody();
    }
    return document.createDocumentFragment();
  }

  function evenBody() {
    const body = el('div');
    const everyone = document.createElement('input');
    everyone.type = 'checkbox'; // unnamed, so it isn't submitted
    const syncEveryone = () => {
      const count = state.participants.size;
      everyone.checked = count === state.members.length;
      everyone.indeterminate = count > 0 && !everyone.checked;
    };
    everyone.addEventListener('change', () => {
      state.participants = new Set(everyone.checked ? state.members.map((m) => m.id) : []);
      for (const cb of box.querySelectorAll('input')) cb.checked = everyone.checked;
      updateHint();
    });
    const everyoneLabel = el('label', 'checkbox checkbox-all');
    everyoneLabel.append(everyone, document.createTextNode('Everyone'));

    const box = el('div', 'checkbox-grid');
    for (const m of state.members) {
      const label = el('label', 'checkbox');
      const cb = document.createElement('input');
      cb.type = 'checkbox';
      cb.name = `participant_${m.id}`;
      cb.checked = state.participants.has(m.id);
      cb.addEventListener('change', () => {
        if (cb.checked) state.participants.add(m.id);
        else state.participants.delete(m.id);
        syncEveryone();
        updateHint();
      });
      label.append(cb, document.createTextNode(m.name));
      box.append(label);
    }
    syncEveryone();
    body.append(everyoneLabel, box);
    return body;
  }

  function perMemberBody(mode, legendLabel, getter, setter) {
    const box = el('div');
    for (const m of state.members) {
      const row = el('div', 'split-row');
      const name = el('span', null, m.name);
      const input = document.createElement('input');
      input.type = 'text';
      input.name = `${mode}_${m.id}`;
      input.inputMode = 'decimal';
      input.placeholder = mode === 'percent' ? '0.00%' : mode === 'shares' ? '1' : '0.00';
      input.value = getter(m);
      input.setAttribute('aria-label', `${m.name} ${legendLabel.toLowerCase()}`);
      input.addEventListener('input', () => { setter(m, input.value); updateHint(); });
      row.append(name, input);
      box.append(row);
    }
    return box;
  }

  function percentBody() {
    const box = el('div');
    box.append(perMemberBody('percent', 'Percentages', (m) => state.percent.get(m.id) || '', (m, v) => state.percent.set(m.id, v)));
    const hint = el('p', 'hint', 'Enter percentages that add up to exactly 100%.');
    box.append(hint);
    return box;
  }

  function sharesBody() {
    const box = el('div');
    box.append(perMemberBody('shares', 'Shares', (m) => state.shares.get(m.id) || '', (m, v) => state.shares.set(m.id, v)));
    box.append(el('p', 'hint', 'Split in proportion to whole-number shares, e.g. 1 for yourself and 2 for a couple.'));
    return box;
  }

  // Chips show first names, unless two members share one.
  const chipName = (member) => {
    const first = (name) => name.trim().split(/\s+/)[0];
    const same = state.members.filter((m) => first(m.name) === first(member.name));
    return same.length > 1 ? member.name : first(member.name);
  };

  // peopleChips edits a set of who an item is for. 'all' is the only
  // representation of "everyone"; individual ids mean a narrowed assignment,
  // even when every member happens to be ticked. Without a field name the
  // choice isn't submitted.
  function peopleChips(field, people, onChange) {
    const box = el('div', 'item-people');
    box.setAttribute('role', 'group');
    const chip = (value, text, name, toggle) => {
      const label = el('label', 'chip');
      const cb = document.createElement('input');
      cb.type = 'checkbox';
      cb.className = 'visually-hidden';
      if (field) cb.name = field;
      cb.value = value;
      cb.checked = people.has(value);
      if (name !== text) {
        cb.setAttribute('aria-label', name);
        label.title = name;
      }
      cb.addEventListener('change', () => {
        toggle(cb.checked);
        onChange();
      });
      label.append(cb, document.createTextNode(text));
      box.append(label);
      return cb;
    };
    const fill = () => {
      box.replaceChildren();
      const everyone = chip('all', 'Everyone', 'Everyone', (on) => {
        people.clear();
        // Unticking narrows from everyone, so the others stay ticked.
        if (on) people.add('all');
        else for (const m of state.members) people.add(String(m.id));
        fill().focus();
      });
      if (people.has('all')) return everyone;
      for (const m of state.members) {
        const id = String(m.id);
        chip(id, chipName(m), m.name, (on) => { if (on) people.add(id); else people.delete(id); });
      }
      return everyone;
    };
    fill();
    return box;
  }

  const unassignedItems = () => state.items.filter((item) => item.people.size === 0);
  let updateAssignBar = () => {};

  // assignBar gives every unassigned item to the same people in one go.
  function assignBar() {
    const bar = el('div', 'assign-bar');
    const title = el('p');
    const people = new Set();
    const assign = el('button', 'btn btn-ghost', 'Assign');
    assign.type = 'button';
    assign.addEventListener('click', () => {
      for (const item of unassignedItems()) item.people = new Set(people);
      render('.add-item');
    });
    const chips = peopleChips('', people, () => updateAssignBar());
    chips.setAttribute('aria-label', 'Who the unassigned items are for');
    updateAssignBar = () => {
      const count = unassignedItems().length;
      bar.hidden = count < 2;
      title.textContent = `${count} items aren't assigned. Assign them all to:`;
      assign.disabled = people.size === 0;
    };
    updateAssignBar();
    bar.append(title, chips, assign);
    return bar;
  }

  function itemizedBody() {
    const box = el('div');
    const table = el('table', 'item-table');
    const tbody = document.createElement('tbody');

    state.items.forEach((item, i) => {
      const tr = document.createElement('tr');
      const desc = document.createElement('input');
      desc.type = 'text';
      desc.name = `item_desc_${i}`;
      desc.placeholder = 'Description';
      desc.setAttribute('aria-label', `Item ${i + 1} description`);
      desc.value = item.description;
      desc.addEventListener('input', () => { item.description = desc.value; });

      const price = document.createElement('input');
      price.type = 'text';
      price.name = `item_amount_${i}`;
      price.inputMode = 'decimal';
      price.placeholder = '0.00';
      price.setAttribute('aria-label', `Item ${i + 1} amount`);
      price.value = item.amount;
      price.addEventListener('input', () => { item.amount = price.value; updateHint(); });

      const people = peopleChips(`item_people_${i}`, item.people, updateHint);
      people.setAttribute('aria-label', `Who item ${i + 1} is for`);

      const remove = document.createElement('td');
      remove.append(removeButton(`Remove item ${i + 1}`, () => {
        state.items.splice(i, 1);
        render('.add-item');
      }));

      const tdDesc = document.createElement('td'); tdDesc.append(desc);
      const tdAmount = document.createElement('td'); tdAmount.append(price);
      const tdPeople = document.createElement('td'); tdPeople.append(people);
      tr.append(tdDesc, tdAmount, tdPeople, remove);
      tbody.append(tr);
    });

    table.append(tbody);
    box.append(assignBar(), table);

    const add = el('button', 'add-link add-item', '+ Add item');
    add.type = 'button';
    add.addEventListener('click', () => {
      state.items.push({ description: '', amount: '', people: new Set() });
      render(`[name="item_desc_${state.items.length - 1}"]`);
    });
    box.append(add);
    return box;
  }

  function removeButton(label, onClick) {
    const btn = el('button', 'remove');
    btn.type = 'button';
    btn.textContent = '×';
    btn.setAttribute('aria-label', label);
    btn.addEventListener('click', onClick);
    return btn;
  }

  function updateHint() {
    hint.innerHTML = remainingHTML();
    updateAssignBar();
    if (state.payers.length > 1) amount.value = (total() / 100).toFixed(2);
  }

  render();
  ready = true; // the initial render must not autosave the untouched form
}

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function escapeHTML(s) {
  return s.replace(/[&<>"']/g, (c) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  }[c]));
}

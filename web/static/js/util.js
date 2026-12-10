// Shared helpers for the Splitty client modules.

export const symbol = document.documentElement.dataset.symbol || '£';

// Thousands separators; groups of two allow lakh-style grouping (1,00,000).
const GROUPED = /^[1-9]\d{0,2}(?:[.,]\d{2,3})*[.,]\d{3}$/;

// parseAmount turns user input into integer minor units (pence), or null
// when it isn't a valid non-negative amount. Mirrors internal/money.Parse:
// "." or "," may be the decimal separator, with the other grouping thousands;
// with only commas, "12,50" is a decimal but "1,250" is grouped.
export function parseAmount(text) {
  if (typeof text !== 'string') return null;
  let s = text.trim();
  if (s.startsWith('+')) s = s.slice(1);
  const i = Math.max(s.lastIndexOf('.'), s.lastIndexOf(','));
  let major = i < 0 ? s : s.slice(0, i);
  let minor = i < 0 ? '' : s.slice(i + 1);
  let grouping = ',';
  if (s[i] === ',') {
    grouping = '.';
    if (!s.includes('.') && (minor.length === 3 || major.includes(','))) {
      major = s;
      minor = '';
      grouping = ',';
    }
  }
  if (major.includes(grouping)) {
    if (!GROUPED.test(major)) return null;
    major = major.replaceAll(grouping, '');
  }
  if (major === '' && minor === '') return null;
  if (!/^\d*$/.test(major) || !/^\d{0,2}$/.test(minor)) return null;
  return Number(major) * 100 + Number(minor.padEnd(2, '0'));
}

// formatAmount renders integer minor units with the currency symbol.
export function formatAmount(minor) {
  const sign = minor < 0 ? '-' : '';
  const v = Math.abs(minor);
  return `${sign}${symbol}${Math.floor(v / 100)}.${String(v % 100).padStart(2, '0')}`;
}

// fetchJSON POSTs a body (FormData or object) and decodes a JSON response,
// throwing on non-2xx with the server's error message when available.
export async function fetchJSON(url, options = {}) {
  const response = await fetch(url, options);
  let data = null;
  try {
    data = await response.json();
  } catch {
    // non-JSON body
  }
  if (!response.ok) {
    const message = data && data.error ? data.error : `Request failed (${response.status})`;
    throw new Error(message);
  }
  return data;
}

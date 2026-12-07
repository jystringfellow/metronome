export function requestID() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('');
}

export function boardPost(path: string, body: string | undefined, id: string, signal: AbortSignal) {
  return fetch(path, {
    method: 'POST', credentials: 'same-origin', cache: 'no-store', body,
    headers: { 'X-Metronome-Board': '1', 'Idempotency-Key': id, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
    signal: AbortSignal.any([signal, AbortSignal.timeout(15000)]),
  });
}

export async function responseMessage(response: Response, fallback: string) {
  try {
    const { message } = await response.json();
    return typeof message === 'string' && message ? message : fallback;
  } catch { return fallback; }
}

export function delay(milliseconds: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) return reject(signal.reason);
    const timer = window.setTimeout(() => {
      signal.removeEventListener('abort', cancel);
      resolve();
    }, milliseconds);
    function cancel() {
      window.clearTimeout(timer);
      reject(signal.reason);
    }
    signal.addEventListener('abort', cancel, { once: true });
  });
}

export async function postAction(path: string, body: string | undefined, id: string, signal: AbortSignal) {
  const waits = [500, 1500];
  for (const wait of waits) {
    try {
      const response = await boardPost(path, body, id, signal);
      if (![502, 503, 504].includes(response.status)) return response;
    } catch (failure) {
      if (signal.aborted) throw failure;
    }
    await delay(wait, signal);
  }
  return boardPost(path, body, id, signal);
}

// verificationLink returns value only when it is an absolute http(s) URL, so a server response can never
// navigate the board to another scheme.
export function verificationLink(value?: string) {
  try {
    const url = new URL(value ?? '');
    if (url.protocol === 'https:' || url.protocol === 'http:') return url.href;
  } catch {}
}

// Suppression, explicit sign-out and per-instance retry markers last for the tab's lifetime.
// Reads fail closed; permission to start requires a successful write and exact read-back.
const autoSignInKey = 'metronome.auto_sign_in';
const signedOutKey = 'metronome.auto_sign_in_signed_out';
const sessionKey = 'metronome.session_instance';
const retryKey = (id: string) => 'metronome.auto_sign_in_retry:' + id;

function marked(key: string) {
  try { return window.sessionStorage.getItem(key) !== null; } catch { return true; }
}
function mark(key: string) {
  try {
    window.sessionStorage.setItem(key, '1');
    return window.sessionStorage.getItem(key) === '1';
  } catch { return false; }
}
export const autoSignInSuppressed = () => marked(autoSignInKey);
export const suppressAutoSignIn = () => mark(autoSignInKey);
export const explicitlySignedOut = () => marked(signedOutKey);
export const markSignedOut = () => { suppressAutoSignIn(); mark(signedOutKey); clearSessionInstance(); };
export const restartRetryUsed = (id: string) => marked(retryKey(id));
export const markRestartRetry = (id: string) => mark(retryKey(id));

export type SessionInstance = { id: string; expires: number };
export function validSessionInstance(value: unknown): value is SessionInstance {
  if (typeof value !== 'object' || value === null) return false;
  const record = value as SessionInstance;
  return typeof record.id === 'string' && record.id.trim() !== '' &&
    typeof record.expires === 'number' && Number.isFinite(record.expires);
}

// Present but invalid evidence must not fall through to a fresh tab's initial silent sign-in.
export function readSessionInstance(): { present: boolean; record?: SessionInstance } {
  try {
    const raw = window.sessionStorage.getItem(sessionKey);
    if (raw === null) return { present: false };
    const value: unknown = JSON.parse(raw);
    return { present: true, record: validSessionInstance(value) ? value : undefined };
  } catch { return { present: true }; }
}
export function clearSessionInstance() {
  try {
    window.sessionStorage.removeItem(sessionKey);
    return window.sessionStorage.getItem(sessionKey) === null;
  } catch { return false; }
}
export function storeSessionInstance(record: SessionInstance) {
  try {
    const value = JSON.stringify(record);
    window.sessionStorage.setItem(sessionKey, value);
    if (window.sessionStorage.getItem(sessionKey) === value) return true;
  } catch {}
  clearSessionInstance();
  return false;
}

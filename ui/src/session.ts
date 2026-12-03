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

import { Button, Link, Stack, Typography } from '@mui/material';
import { useEffect, useRef, useState } from 'react';
import { flushSync } from 'react-dom';
import type { Session } from './api';
import { boardPost, delay, requestID, responseMessage, verificationLink } from './session';

type DeviceCode = {
  user_code: string; verification_uri: string; verification_uri_complete?: string; interval: number; expires_in: number;
};

type Mode = 'device' | 'redirect' | undefined;

export function SignIn({ complete, disabled, mode, ensureConfig, start: onStart }: {
  start: () => void; complete: (session: Session) => void; disabled?: boolean; mode: Mode; ensureConfig: () => Promise<Mode>;
}) {
  const flow = useRef<AbortController>(null);
  const navigating = useRef(false);
  const [busy, setBusy] = useState(false);
  const [redirecting, setRedirecting] = useState(false);
  const [code, setCode] = useState<DeviceCode>();
  const [deadline, setDeadline] = useState(0);
  const [error, setError] = useState('');
  useEffect(() => () => flow.current?.abort(), []);
  useEffect(() => {
    // Coming back to this page from the issuer through the back/forward cache restores it mid-navigation.
    function restored(event: PageTransitionEvent) {
      if (!event.persisted || !navigating.current) return;
      navigating.current = false;
      setRedirecting(false);
      cancel();
    }
    window.addEventListener('pageshow', restored);
    return () => window.removeEventListener('pageshow', restored);
  }, []);

  function cancel() {
    flow.current?.abort();
    flow.current = null;
    setCode(undefined);
    setBusy(false);
  }
  async function runDevice(device: DeviceCode, controller: AbortController) {
    const { signal } = controller;
    if (signal.aborted) return;
    setCode(device);
    setDeadline(Date.now() + device.expires_in * 1000);
    const timer = window.setTimeout(() => controller.abort(new Error('Sign-in expired or was denied.')), device.expires_in * 1000);
    try {
      while (!signal.aborted) {
        await delay(Math.max(1, device.interval) * 1000, signal);
        const poll = await boardPost('/v1/session/poll', undefined, requestID(), signal);
        if (poll.status === 202) continue;
        if (poll.status === 200) {
          const session: Session = await poll.json();
          if (!signal.aborted) complete(session);
          return;
        }
        if (poll.status === 401) throw new Error('Sign-in expired or was denied.');
        if (poll.status === 403) throw new Error('This sign-in is not an operator or workstream owner.');
        throw new Error(await responseMessage(poll, `Sign-in failed (${poll.status}).`));
      }
    } finally {
      window.clearTimeout(timer);
    }
  }
  async function start() {
    if (flow.current || navigating.current) return;
    onStart();
    const controller = new AbortController();
    flow.current = controller;
    const { signal } = controller;
    setBusy(true);
    setError('');
    try {
      const resolved = mode ?? await ensureConfig();
      if (signal.aborted) return;
      if (resolved === undefined) throw new Error('Sign-in settings could not be loaded. Try again.');
      const body = resolved === 'redirect' ? JSON.stringify({ return_to: location.pathname + location.search }) : undefined;
      const response = await boardPost('/v1/session/start', body, requestID(), signal);
      if (!response.ok) throw new Error(await responseMessage(response, `Sign-in could not start (${response.status}).`));
      if (resolved === 'device') return await runDevice(await response.json(), controller);
      let started: unknown;
      try {
        started = await response.json();
      } catch {
        throw new Error('Sign-in could not start.');
      }
      if (signal.aborted) return;
      const fields = typeof started === 'object' && started !== null ? started as Record<string, unknown> : {};
      if (typeof fields.authorization_url === 'string') {
        const target = verificationLink(fields.authorization_url);
        if (!target) throw new Error('Sign-in could not start.');
        navigating.current = true;
        // Commit the busy button before navigating: this runs after an await, where React would otherwise
        // render later, and the page can unload first.
        flushSync(() => setRedirecting(true));
        window.location.assign(target);
        return;
      }
      if (typeof fields.user_code === 'string') return await runDevice(started as DeviceCode, controller);
      throw new Error('Sign-in could not start.');
    } catch (failure) {
      if (flow.current === controller) setError(failure instanceof Error ? failure.message : 'Sign-in failed.');
    } finally {
      if (!navigating.current && flow.current === controller) cancel();
    }
  }

  const verification = verificationLink(code?.verification_uri);
  const completeLink = verificationLink(code?.verification_uri_complete);
  return <Stack spacing={1} alignItems="flex-start">
    {redirecting ? <Button disabled>Signing in…</Button> : busy ? <Button onClick={cancel}>Cancel sign-in</Button> : <Button onClick={start} disabled={disabled}>{error ? 'Retry sign-in' : 'Sign in'}</Button>}
    {code && <Stack spacing={0.5} data-device-code>
      <Typography>Enter code <strong>{code.user_code}</strong> to sign in.</Typography>
      {verification && <Link href={verification} target="_blank" rel="noopener noreferrer">{verification}</Link>}
      {completeLink && <Link href={completeLink} target="_blank" rel="noopener noreferrer">Open the complete link</Link>}
      <Typography role="status">Waiting for sign-in until {new Date(deadline).toLocaleTimeString()}.</Typography>
    </Stack>}
    {error && <Typography role="alert" color="error">{error}</Typography>}
  </Stack>;
}

import { Button, Link, Stack, Typography } from '@mui/material';
import { useEffect, useRef, useState } from 'react';
import type { Session } from './api';
import { boardPost, delay, requestID, responseMessage } from './session';

type DeviceCode = {
  user_code: string; verification_uri: string; verification_uri_complete?: string; interval: number; expires_in: number;
};

function verificationLink(value?: string) {
  try {
    const url = new URL(value ?? '');
    if (url.protocol === 'https:' || url.protocol === 'http:') return url.href;
  } catch {}
}

export function SignIn({ complete, disabled }: { complete: (session: Session) => void; disabled?: boolean }) {
  const flow = useRef<AbortController>(null);
  const [busy, setBusy] = useState(false);
  const [code, setCode] = useState<DeviceCode>();
  const [deadline, setDeadline] = useState(0);
  const [error, setError] = useState('');
  useEffect(() => () => flow.current?.abort(), []);

  function cancel() {
    flow.current?.abort();
    flow.current = null;
    setCode(undefined);
    setBusy(false);
  }
  async function start() {
    if (flow.current) return;
    const controller = new AbortController();
    flow.current = controller;
    const { signal } = controller;
    setBusy(true);
    setError('');
    let timer: number | undefined;
    try {
      const response = await boardPost('/v1/session/start', undefined, requestID(), signal);
      if (!response.ok) throw new Error(await responseMessage(response, `Sign-in could not start (${response.status}).`));
      const device: DeviceCode = await response.json();
      if (signal.aborted) return;
      setCode(device);
      setDeadline(Date.now() + device.expires_in * 1000);
      timer = window.setTimeout(() => controller.abort(new Error('Sign-in expired or was denied.')), device.expires_in * 1000);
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
    } catch (failure) {
      if (flow.current === controller) setError(failure instanceof Error ? failure.message : 'Sign-in failed.');
    } finally {
      window.clearTimeout(timer);
      if (flow.current === controller) cancel();
    }
  }

  const verification = verificationLink(code?.verification_uri);
  const completeLink = verificationLink(code?.verification_uri_complete);
  return <Stack spacing={1} alignItems="flex-start">
    {busy ? <Button onClick={cancel}>Cancel sign-in</Button> : <Button onClick={start} disabled={disabled}>{error ? 'Retry sign-in' : 'Sign in'}</Button>}
    {code && <Stack spacing={0.5} data-device-code>
      <Typography>Enter code <strong>{code.user_code}</strong> to sign in.</Typography>
      {verification && <Link href={verification} target="_blank" rel="noopener noreferrer">{verification}</Link>}
      {completeLink && <Link href={completeLink} target="_blank" rel="noopener noreferrer">Open the complete link</Link>}
      <Typography role="status">Waiting for sign-in until {new Date(deadline).toLocaleTimeString()}.</Typography>
    </Stack>}
    {error && <Typography role="alert" color="error">{error}</Typography>}
  </Stack>;
}

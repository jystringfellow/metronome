import { Box, Button, Stack, TextField, Typography } from '@mui/material';
import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from 'react';
import type { Proposal } from './api';
import { postAction, requestID, responseMessage } from './session';

export type BoardActions = {
  actor: string; operator?: boolean; proposal?: Proposal; refresh: () => void; expired: () => void; checkSession: () => Promise<void>;
};
type Action = { name: string; path: string; body?: string; onSaved?: () => void };
type Attempt = Action & { id: string };
type Status = { text: string; error?: boolean; retry?: Attempt };
type ActionState = { busy: boolean; status: Status; submit: (action: Action, retry?: string) => void; clearRetry: () => void };
const ActionContext = createContext<ActionState | null>(null);

export function ActionScope({ actions, children, workstream }: { actions?: BoardActions; children: ReactNode; workstream?: boolean }) {
  const running = useRef<AbortController>(null);
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState<Status>({ text: '' });
  const actor = actions?.actor;
  useEffect(() => {
    setBusy(false);
    setStatus({ text: '' });
    return () => running.current?.abort();
  }, [actor]);

  async function submit(action: Action, retry?: string) {
    if (!actions || running.current) return;
    const attempt = { ...action, id: retry ?? requestID() };
    const controller = new AbortController();
    running.current = controller;
    setBusy(true);
    setStatus({ text: '' });
    try {
      const response = await postAction(action.path, action.body, attempt.id, controller.signal);
      if (controller.signal.aborted) return;
      if (response.ok) {
        const result = await response.json();
        if (controller.signal.aborted) return;
        setStatus({ text: result.events?.length ? 'Saved.' : result.notes?.join(' ') || 'Already up to date.' });
        actions.refresh();
        action.onSaved?.();
        return;
      }
      const text = await responseMessage(response, `Action failed (${response.status}).`);
      if (controller.signal.aborted) return;
      setStatus({ text, error: true, retry: response.status >= 500 ? attempt : undefined });
      if (response.status === 401) actions.expired();
      if (response.status === 403) await actions.checkSession();
      if (response.status === 409 && ['approve', 'send-back', 'veto'].includes(action.name)) actions.refresh();
    } catch {
      if (!controller.signal.aborted) setStatus({ text: 'Could not confirm the action. Retry to check its result.', error: true, retry: attempt });
    } finally {
      running.current = null;
      if (!controller.signal.aborted) setBusy(false);
    }
  }

  return <ActionContext.Provider value={actions ? { busy, status, submit, clearRetry: () => setStatus(previous => ({ ...previous, retry: undefined })) } : null}>
    {actions && <Typography data-action-status={workstream ? undefined : true} data-workstream-status={workstream || undefined} aria-live="polite" color={status.error ? 'error' : 'text.secondary'}
      sx={{ position: 'sticky', top: 0, zIndex: 1, bgcolor: 'background.paper' }}>{status.text}</Typography>}
    {children}
  </ActionContext.Provider>;
}

export function ActionForm({ name, path, label, field, args, onSaved, optional }: {
  name: string; path: string; label: string; field?: 'reason' | 'runner' | 'answer' | 'name' | 'actor' | 'message'; args?: Record<string, number>; onSaved?: (value: string) => void;
  optional?: boolean;
}) {
  const actions = useContext(ActionContext);
  const [value, setValue] = useState('');
  if (!actions) return null;
  const text = value.trim();
  const action: Action = { name, path, onSaved: () => onSaved?.(text), body: field || args ? JSON.stringify({ ...args, ...(field ? { [field]: text } : {}) }) : undefined };
  const retry = actions.status.retry;
  const matchingRetry = retry && retry.name === name && retry.path === path && retry.body === action.body ? retry : undefined;
  return <Box component="form" onSubmit={event => {
    event.preventDefault();
    if (!field || text || optional) actions.submit(action, matchingRetry?.id);
  }}>
    <Stack direction="row" gap={1} alignItems="center" flexWrap="wrap" mt={1}>
      {field && <TextField name={field} label={{ reason: 'Reason', runner: 'Runner name', answer: 'Answer', name: 'Workstream name', actor: 'Collaborator', message: 'Message' }[field]}
        size="small" multiline={field === 'answer' || field === 'reason' || field === 'message'} required={!optional} value={value} disabled={actions.busy}
        onChange={event => { setValue(event.target.value); if (retry?.name === name) actions.clearRetry(); }} />}
      <Button type="submit" disabled={actions.busy || (!!field && !text && !optional)} data-action={name}>{matchingRetry ? `Retry: ${label}` : label}</Button>
    </Stack>
  </Box>;
}

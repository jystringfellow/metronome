import { Box, Button, Stack, TextField, Typography } from '@mui/material';
import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from 'react';
import type { Proposal } from './api';
import { postAction, requestID, responseMessage } from './session';

export type BoardActions = {
  actor: string; operator?: boolean; proposal?: Proposal; refresh: () => void; expired: () => void; checkSession: () => Promise<void>;
};
export type ActionStep = { path: string; body?: string; undo?: { path: string; body?: string } };
export type Action = { name: string; path: string; body?: string; onSaved?: () => void; steps?: ActionStep[]; success?: string };
type Attempt = Action & { id: string };
type Status = { text: string; error?: boolean; retry?: Attempt };
type ActionState = { busy: boolean; status: Status; submit: (action: Action, retry?: string) => void; clearRetry: () => void };
const ActionContext = createContext<ActionState | null>(null);

export const useActionScope = () => useContext(ActionContext);

export const sameAction = (a: Action, b: Action) =>
  a.name === b.name && a.path === b.path && a.body === b.body && JSON.stringify(a.steps) === JSON.stringify(b.steps);

export function useRetry(action?: Action) {
  const retry = useContext(ActionContext)?.status.retry;
  return retry && action && sameAction(retry, action) ? retry : undefined;
}

export function ActionScope({ actions, children, workstream, statusAtEnd, scope, toast }: {
  actions?: BoardActions; children: ReactNode; workstream?: boolean; statusAtEnd?: boolean; scope?: string; toast?: (text: string) => void;
}) {
  const running = useRef<AbortController>(null);
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState<Status>({ text: '' });
  const actor = actions?.actor;
  useEffect(() => {
    setBusy(false);
    setStatus({ text: '' });
    return () => running.current?.abort();
  }, [actor, scope]);

  async function submit(action: Action, retry?: string) {
    if (!actions || running.current) return;
    const attempt = { ...action, id: retry ?? requestID() };
    const controller = new AbortController();
    running.current = controller;
    setBusy(true);
    setStatus({ text: '' });
    try {
      const steps = action.steps ?? [{ path: action.path, body: action.body }];
      const done: ActionStep[] = [];
      const mutated: ActionStep[] = [];
      let changed = false;
      const notes: string[] = [];
      let response: Response | undefined;
      for (const [index, step] of steps.entries()) {
        response = await postAction(step.path, step.body, index === 0 ? attempt.id : requestID(), controller.signal);
        if (controller.signal.aborted) return;
        if (!response.ok) break;
        const result = await response.json();
        if (controller.signal.aborted) return;
        if (result.events?.length) {
          changed = true;
          mutated.push(step);
        }
        notes.push(...(result.notes ?? []));
        done.push(step);
        response = undefined;
      }
      if (!response) {
        const text = changed ? action.success ?? 'Saved.' : notes.join(' ') || 'Already up to date.';
        if (toast) {
          toast(text);
        } else {
          setStatus({ text });
        }
        actions.refresh();
        action.onSaved?.();
        return;
      }
      for (const step of mutated.reverse()) {
        if (step.undo) await postAction(step.undo.path, step.undo.body, requestID(), controller.signal).catch(() => undefined);
      }
      if (done.length) actions.refresh();
      const text = await responseMessage(response, `Action failed (${response.status}).`);
      if (controller.signal.aborted) return;
      setStatus({ text, error: true, retry: response.status >= 500 && !done.length ? attempt : undefined });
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

  const line = actions && <Typography data-action-status={workstream ? undefined : true} data-workstream-status={workstream || undefined} aria-live="polite" color={status.error ? 'error' : 'text.secondary'}
    sx={statusAtEnd ? undefined : { position: 'sticky', top: 0, zIndex: 1, bgcolor: 'background.paper' }}>{status.text}</Typography>;
  return <ActionContext.Provider value={actions ? { busy, status, submit, clearRetry: () => setStatus(previous => ({ ...previous, retry: undefined })) } : null}>
    {!statusAtEnd && line}
    {children}
    {statusAtEnd && line}
  </ActionContext.Provider>;
}

// Reports whether the enclosing ActionScope has a submit in flight, so a container outside it (such as a dialog) can refuse to close meanwhile.
export function ActionBusy({ onChange }: { onChange: (busy: boolean) => void }) {
  const busy = useContext(ActionContext)?.busy ?? false;
  useEffect(() => {
    onChange(busy);
    return () => onChange(false);
  }, [busy, onChange]);
  return null;
}

export function ActionForm({ name, path, label, field, args, onSaved, optional, accessibleName, fieldLabel, autoFocus, clearOnSave, after, success }: {
  name: string; path: string; label: string; field?: 'reason' | 'runner' | 'answer' | 'name' | 'actor' | 'message'; args?: Record<string, number | string>; onSaved?: (value: string) => void;
  optional?: boolean; accessibleName?: string; fieldLabel?: string; autoFocus?: boolean; clearOnSave?: boolean; after?: ReactNode; success?: string;
}) {
  const actions = useContext(ActionContext);
  const [value, setValue] = useState('');
  if (!actions) return null;
  const text = value.trim();
  const action: Action = {
    name, path, success, body: field || args ? JSON.stringify({ ...args, ...(field ? { [field]: text } : {}) }) : undefined,
    onSaved: () => { if (clearOnSave) setValue(''); onSaved?.(text); },
  };
  const retry = actions.status.retry;
  const matchingRetry = retry && sameAction(retry, action) ? retry : undefined;
  return <Box component="form" onSubmit={event => {
    event.preventDefault();
    if (!field || text || optional) actions.submit(action, matchingRetry?.id);
  }}>
    <Stack direction="row" gap={1} alignItems="center" flexWrap="wrap" mt={1}>
      {field && <TextField name={field} label={fieldLabel ?? { reason: 'Reason', runner: 'Runner name', answer: 'Answer', name: 'Workstream name', actor: 'Collaborator', message: 'Message' }[field]}
        size="small" multiline={field === 'answer' || field === 'reason' || field === 'message'} required={!optional} value={value} disabled={actions.busy}
        autoFocus={autoFocus}
        onChange={event => { setValue(event.target.value); if (retry?.name === name) actions.clearRetry(); }} />}
      <Button type="submit" disabled={actions.busy || (!!field && !text && !optional)} data-action={name} autoFocus={autoFocus && !field}
        aria-label={accessibleName && (matchingRetry ? `Retry: ${accessibleName}` : accessibleName)}>{matchingRetry ? `Retry: ${label}` : label}</Button>
      {after}
    </Stack>
  </Box>;
}

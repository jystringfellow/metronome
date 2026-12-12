import { Autocomplete, Box, Button, Dialog, DialogActions, DialogContent, DialogTitle, IconButton, Stack, TextField, Typography } from '@mui/material';
import { useEffect, useId, useRef, useState } from 'react';
import { readAccess, readPeopleSuggestions, type AccessRequest, type AccessRequests, type Workstream } from './api';
import { addedBy, type BoardEvent } from './events';
import { ActionBusy, ActionForm, ActionScope, sameAction, useActionScope, useRetry, type Action, type ActionStep, type BoardActions } from './BoardActions';
import { useToast } from './Toast';

const canManage = (workstream: Workstream, actions?: BoardActions) =>
  !!actions && !workstream.archived && (!!actions.operator || !!workstream.owners?.includes(actions.actor));

const accessPath = (workstream: Workstream) => `/v1/workstreams/${encodeURIComponent(workstream.name)}/access`;

function useAccess(workstream: Workstream, actor: string | undefined, enabled: boolean, revision?: number) {
  const [access, setAccess] = useState<AccessRequests & { key: string }>();
  const key = `${workstream.name}:${actor ?? ''}`;
  useEffect(() => {
    if (!enabled) {
      setAccess(undefined);
      return;
    }
    const controller = new AbortController();
    readAccess(workstream.name, controller.signal).then(result => setAccess({ ...result, key }), () => {});
    return () => controller.abort();
  }, [workstream.name, key, revision, enabled]);
  return enabled && access?.key === key ? access : undefined;
}

export function NewWorkstream({ actions, created }: { actions: BoardActions; created: (name: string) => void }) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const title = useId();
  // Closing unmounts the ActionScope, which aborts the in-flight request and drops its result, so stay open until it settles.
  const close = () => { if (!busy) setOpen(false); };
  return <>
    <Button id="new-workstream" variant="outlined" size="small" aria-haspopup="dialog" onClick={() => setOpen(true)}
      sx={{ alignSelf: 'flex-start' }}><span aria-hidden="true">+&nbsp;</span>New workstream</Button>
    <Dialog open={open} onClose={close} aria-labelledby={title} data-dialog="new-workstream" fullWidth maxWidth="xs">
      <Stack direction="row" alignItems="center" justifyContent="space-between" pr={1}>
        <DialogTitle id={title}>New workstream</DialogTitle>
        <IconButton aria-label="Close" disabled={busy} onClick={close}><span aria-hidden="true">×</span></IconButton>
      </Stack>
      <DialogContent>
        <ActionScope workstream actions={actions} statusAtEnd>
          <ActionBusy onChange={setBusy} />
          <ActionForm name="create-workstream" path="/v1/workstreams" field="name" fieldLabel="Name" label="Create" accessibleName="Create workstream" autoFocus
            onSaved={name => { setOpen(false); created(name); }}
            after={<Button disabled={busy} onClick={close}>Cancel</Button>} />
        </ActionScope>
      </DialogContent>
    </Dialog>
  </>;
}

export function HeaderAccess({ workstream, actions, revision }: { workstream: Workstream; actions?: BoardActions; revision?: number }) {
  const actor = actions?.actor;
  const eligible = !!actions && !workstream.archived && !canManage(workstream, actions) && !workstream.collaborators?.includes(actions.actor);
  const requested = eligible && !!actor && !!workstream.access_requesters?.includes(actor);
  const access = useAccess(workstream, actor, requested, revision);
  const [asking, setAsking] = useState(false);
  const [busy, setBusy] = useState(false);
  const title = useId();
  const toast = useToast();
  if (!actions || !eligible || (requested && !access) || access?.can_decide) return null;
  const mine = access?.requests.filter(request => request.requester === actions.actor).at(-1);
  const closeSaved = () => setAsking(false);
  // Closing unmounts the ActionScope, which aborts the in-flight request and drops its result, so stay open until it settles.
  const close = () => { if (!busy) setAsking(false); };
  return <Box data-header-access={workstream.name}>
    {mine?.status === 'pending' ? <Stack direction="row" alignItems="center" gap={1} flexWrap="wrap">
      <Typography data-access-mine="pending" variant="body2" sx={{ fontWeight: 600 }}>Request pending</Typography>
      <Typography aria-hidden="true" color="text.secondary">·</Typography>
      <ActionForm name="withdraw-access" path={`${accessPath(workstream)}/${encodeURIComponent(mine.id)}/withdraw`} label="Withdraw"
        accessibleName="Withdraw access request" success="Request withdrawn." />
    </Stack> : <Stack spacing={0.5} alignItems="flex-start">
      {mine && <Typography data-access-mine={mine.status} variant="body2" color="text.secondary">
        Access request {mine.status}{mine.decided_by && mine.status !== 'withdrawn' ? ` by ${mine.decided_by}` : ''}{mine.reason ? ` (${mine.reason})` : ''}
      </Typography>}
      <Button variant="outlined" data-key="request-access" aria-haspopup="dialog" onClick={() => setAsking(true)}>Request access</Button>
      <Dialog open={asking} onClose={close} aria-labelledby={title} data-dialog="request-access" fullWidth maxWidth="xs">
        <Stack direction="row" alignItems="center" justifyContent="space-between" pr={1}>
          <DialogTitle id={title}>Request collaborator access</DialogTitle>
          <IconButton aria-label="Close" disabled={busy} onClick={close}><span aria-hidden="true">×</span></IconButton>
        </Stack>
        <DialogContent>
          <ActionScope workstream actions={actions} statusAtEnd toast={toast}>
            <ActionBusy onChange={setBusy} />
            <ActionForm name="request-access" path={`${accessPath(workstream)}/request`} field="message" optional fieldLabel="Message (optional)"
              label="Send request" accessibleName="Send access request" autoFocus onSaved={closeSaved} success="Access requested."
              after={<Button disabled={busy} onClick={close}>Cancel</Button>} />
          </ActionScope>
        </DialogContent>
      </Dialog>
    </Stack>}
  </Box>;
}

type Role = 'owner' | 'collaborator';
type Person = { actor: string; owner: boolean; collaborator: boolean; member: boolean; inactive?: string };

function people(workstream: Workstream): Person[] {
  const byActor = new Map<string, Person>();
  const get = (actor: string) => {
    const person = byActor.get(actor) ?? { actor, owner: false, collaborator: false, member: false };
    byActor.set(actor, person);
    return person;
  };
  for (const actor of workstream.owners ?? []) get(actor).owner = true;
  for (const actor of workstream.collaborators ?? []) get(actor).collaborator = true;
  for (const member of workstream.members ?? []) {
    const person = get(member.actor);
    person.member = true;
    if (!member.active) person.inactive = member.reason;
  }
  const rank = (person: Person) => person.owner ? 0 : person.collaborator ? 1 : 2;
  return [...byActor.values()].sort((a, b) => rank(a) - rank(b));
}

const roleNames = (person: Person) => [person.owner && 'Owner', person.collaborator && 'Collaborator', person.member && 'Member'].filter(name => !!name) as string[];
const plural = (count: number, word: string) => `${count} ${word}${count === 1 ? '' : 's'}`;
const article = (role: Role) => role === 'owner' ? 'an owner' : 'a collaborator';
const workstreamPath = (workstream: Workstream) => `/v1/workstreams/${encodeURIComponent(workstream.name)}`;
const addPersonField = '[data-add-person] input[name="actor"]';
// The board refresh after an action re-sorts and re-renders the rows asynchronously, so focus must follow the
// element the selector names once that settles, not a node captured before the move. Re-query each frame until the
// target holds focus across two consecutive frames (the re-render has landed) or the window ends. Don't reclaim once
// focus has left the people dialog (a close restoring focus to its trigger must win); body, the dialog's focus
// sentinel, or the removed submit control all read as "nobody holds it yet", so those still refocus the target.
const refocus = (selector: string, fallback?: string) => {
  let held = 0;
  let frames = 0;
  const settle = () => {
    const target = document.querySelector<HTMLElement>(selector) ?? (fallback ? document.querySelector<HTMLElement>(fallback) : null);
    const active = document.activeElement;
    if (target && target === active) {
      if (++held >= 2) return;
    } else {
      held = 0;
      const dialog = document.querySelector('[data-dialog="people"]');
      const leftDialog = !!active && active !== document.body && !!dialog && !dialog.contains(active);
      if (target && !leftDialog) target.focus();
    }
    if (++frames < 20) requestAnimationFrame(settle);
  };
  requestAnimationFrame(settle);
};

function Avatar({ actor }: { actor: string }) {
  return <Box component="span" aria-hidden="true" sx={{
    width: 24, height: 24, borderRadius: '50%', display: 'inline-flex', alignItems: 'center', justifyContent: 'center', flexShrink: 0,
    bgcolor: 'var(--accent)', color: 'var(--accent-text)', border: '1px solid var(--surface)', fontSize: '0.75rem', fontWeight: 700,
  }}>{actor.slice(0, 1).toUpperCase()}</Box>;
}

function ActionButton({ action, label, accessibleName, autoFocus, variant, color }: {
  action: Action; label: string; accessibleName?: string; autoFocus?: boolean; variant?: 'text' | 'outlined' | 'contained'; color?: 'error' | 'primary';
}) {
  const scope = useActionScope();
  const retry = useRetry(action);
  if (!scope) return null;
  return <Button data-action={action.name} disabled={scope.busy} aria-label={accessibleName && (retry ? `Retry: ${accessibleName}` : accessibleName)} autoFocus={autoFocus}
    variant={variant} color={color} onClick={() => scope.submit(action, retry?.id)}>{retry ? `Retry: ${label}` : label}</Button>;
}

export function PeopleSummary({ workstream, actions, revision, events }: { workstream: Workstream; actions?: BoardActions; revision?: number; events: BoardEvent[] }) {
  const [open, setOpen] = useState(false);
  const manage = canManage(workstream, actions);
  const rows = people(workstream);
  const owners = rows.filter(person => person.owner).length;
  const collaborators = rows.filter(person => person.collaborator && !person.owner).length;
  const pending = manage ? workstream.access_pending ?? 0 : 0;
  const counts = `${plural(owners, 'owner')} · ${plural(collaborators, 'collaborator')}`;
  const name = `${manage ? 'Manage people' : 'View people'}: ${plural(owners, 'owner')}, ${plural(collaborators, 'collaborator')}${pending ? `, ${plural(pending, 'pending access request')}` : ''}`;
  return <>
    <Button data-people-summary={workstream.name} variant="outlined" size="small" aria-haspopup="dialog" aria-label={name} onClick={() => setOpen(true)}
      sx={{ textTransform: 'none', borderRadius: '999px', gap: 1, color: 'var(--text)', borderColor: 'var(--border)', bgcolor: 'var(--surface)' }}>
      {rows.length > 0 && <Stack direction="row" aria-hidden="true" sx={{ '& > * + *': { ml: -0.75 } }}>
        {rows.slice(0, 3).map(person => <Avatar key={person.actor} actor={person.actor} />)}
      </Stack>}
      <span data-people-counts>{counts}</span>
      {pending > 0 && <Box component="span" data-people-pending={pending} sx={{
        px: 1, borderRadius: '999px', fontSize: '0.75rem', fontWeight: 700, bgcolor: 'var(--warn-bg)', color: 'var(--warn)', border: '1px solid var(--warn)',
      }}>{plural(pending, 'request')}</Box>}
      <span aria-hidden="true">▾</span>
    </Button>
    <PeopleDialog workstream={workstream} actions={actions} revision={revision} events={events} open={open} onClose={() => setOpen(false)} />
  </>;
}

function PeopleDialog({ workstream, actions, revision, events, open, onClose }: {
  workstream: Workstream; actions?: BoardActions; revision?: number; events: BoardEvent[]; open: boolean; onClose: () => void;
}) {
  const manage = canManage(workstream, actions);
  const access = useAccess(workstream, actions?.actor, open && manage && !!workstream.access_pending, revision);
  const pending = access?.can_decide ? access.requests.filter(request => request.status === 'pending' && request.requester !== actions?.actor) : [];
  const [busy, setBusy] = useState(false);
  const toast = useToast();
  const title = useId();
  const list = useId();
  const rows = people(workstream);
  const lastOwner = rows.filter(person => person.owner).length === 1;
  // Closing unmounts the ActionScope, which aborts the in-flight request and drops its result, so stay open until it settles.
  const close = () => { if (!busy) onClose(); };
  const managed = useRef(manage);
  // Losing management (demoting or removing yourself) unmounts the control that held focus, so land on your row's
  // role text, or the heading once your row is gone, rather than leaving focus on the page body.
  useEffect(() => {
    const lost = managed.current && !manage;
    managed.current = manage;
    const active = document.activeElement;
    if (!lost || !open || !actions || (active && active !== document.body && !active.matches('[role="dialog"]'))) return;
    refocus(`[data-dialog="people"] [data-person="${CSS.escape(actions.actor)}"] [data-role-text]`, `#${CSS.escape(title)}`);
  }, [manage, open, actions, title]);
  return <Dialog open={open} onClose={close} aria-labelledby={title} data-dialog="people" fullWidth maxWidth="sm">
    <Stack direction="row" alignItems="center" justifyContent="space-between" pr={1}>
      <DialogTitle id={title} tabIndex={-1}>People in <span className="mono">{workstream.name}</span></DialogTitle>
      <IconButton aria-label="Close" disabled={busy} onClick={close}><span aria-hidden="true">×</span></IconButton>
    </Stack>
    <DialogContent>
      <ActionScope workstream actions={manage ? actions : undefined} toast={toast} scope={workstream.name}>
        <ActionBusy onChange={setBusy} />
        {manage && <Typography data-operators-note variant="body2" color="text.secondary">
          Instance operators can also manage this workstream.
        </Typography>}
        {manage && <AddPerson workstream={workstream} />}
        <Typography id={list} component="h3" variant="subtitle2" sx={{ mt: manage ? 2 : 0, pb: 0.5 }}>People ({rows.length})</Typography>
        {rows.length ? <Stack component="ul" aria-labelledby={list} spacing={0} sx={{ listStyle: 'none', m: 0, p: 0 }}>
          {rows.map(person => <PersonRow key={person.actor} person={person} workstream={workstream} you={person.actor === actions?.actor}
            manage={manage} lastOwner={person.owner && lastOwner} operator={!!actions?.operator} added={addedBy(events, workstream.name, person)} />)}
        </Stack> : <Typography variant="body2" color="text.secondary">No owners or collaborators</Typography>}
        {pending.length > 0 && <Box component="section" aria-label="Access requests" data-access={workstream.name} sx={{ mt: 2 }}>
          <Typography variant="subtitle2" component="h3">Access requests ({pending.length})</Typography>
          <Stack component="ul" spacing={1} sx={{ listStyle: 'none', m: 0, p: 0, mt: 1 }}>
            {pending.map(request => <AccessRequestRow key={request.id} request={request} workstream={workstream} />)}
          </Stack>
        </Box>}
      </ActionScope>
    </DialogContent>
    <DialogActions><Button data-key="people-done" disabled={busy} onClick={close}>Done</Button></DialogActions>
  </Dialog>;
}

function AddPerson({ workstream }: { workstream: Workstream }) {
  const scope = useActionScope();
  const [value, setValue] = useState('');
  const [picked, setPicked] = useState<string | null>(null);
  const [role, setRole] = useState<Role>('collaborator');
  const [options, setOptions] = useState<string[]>([]);
  const query = value.trim();
  useEffect(() => {
    if (!query) {
      setOptions([]);
      return;
    }
    const controller = new AbortController();
    const timer = window.setTimeout(() => readPeopleSuggestions(workstream.name, query, controller.signal).then(setOptions, () => {}), 150);
    return () => { window.clearTimeout(timer); controller.abort(); };
  }, [workstream.name, query]);
  const action: Action = {
    name: 'add-person', path: `${workstreamPath(workstream)}/${role === 'owner' ? 'owners' : 'collaborators'}/add`, body: JSON.stringify({ actor: query }),
    success: `Added ${query} as ${article(role)}.`, onSaved: () => { setValue(''); setPicked(null); },
  };
  const retry = useRetry(action);
  if (!scope) return null;
  const add = () => {
    if (!query || scope.busy) return;
    scope.submit(action, retry?.id);
  };
  return <Box component="form" data-add-person onSubmit={event => { event.preventDefault(); add(); }}>
    <Stack direction="row" gap={1} alignItems="center" flexWrap="wrap" mt={2}>
      <Autocomplete freeSolo options={options} filterOptions={options => options} value={picked} inputValue={value}
        onChange={(_, next) => setPicked(next)} onInputChange={(_, next) => setValue(next)} sx={{ flex: 1, minWidth: 220 }}
        renderInput={params => <TextField {...params} name="actor" size="small" label="Search people or enter an address" />} />
      <TextField select size="small" label="Add as" name="add-role" value={role} sx={{ minWidth: 150 }}
        onChange={event => setRole(event.target.value as Role)} slotProps={{ select: { native: true } }}>
        <option value="collaborator">Collaborator</option>
        <option value="owner">Owner</option>
      </TextField>
      <Button type="submit" variant="contained" data-action="add-person" disabled={!query} aria-disabled={scope.busy || undefined} aria-label={`${retry ? 'Retry: ' : ''}Add person as ${role}`}>{retry ? 'Retry: Add' : 'Add'}</Button>
    </Stack>
  </Box>;
}

function PersonRow({ person, workstream, you, manage, lastOwner, operator, added }: {
  person: Person; workstream: Workstream; you: boolean; manage: boolean; lastOwner: boolean; operator: boolean; added?: { by: string; at: string };
}) {
  const scope = useActionScope();
  const [removing, setRemoving] = useState(false);
  const [confirmSelf, setConfirmSelf] = useState(false);
  const note = useId();
  const editable = manage && !!scope && (person.owner || person.collaborator);
  const base = workstreamPath(workstream);
  const body = JSON.stringify({ actor: person.actor });
  const roles = roleNames(person);
  const roleSelector = `[data-role-select="${CSS.escape(person.actor)}"]`;
  // Demoting or removing yourself drops your own management access unless an operator role still covers it.
  const selfLosesManage = you && !operator;
  const roleRetry = scope?.status.retry?.name === `role:${person.actor}` ? scope.status.retry : undefined;
  const changeRole = (role: Role) => {
    if (!scope || scope.busy || role === (person.owner ? 'owner' : 'collaborator')) return;
    const steps: ActionStep[] = role === 'owner'
      ? [{ path: `${base}/owners/add`, body }, ...(person.collaborator ? [{ path: `${base}/collaborators/remove`, body }] : [])]
      : [...(person.collaborator ? [] : [{ path: `${base}/collaborators/add`, body, undo: { path: `${base}/collaborators/remove`, body } }]), { path: `${base}/owners/remove`, body }];
    const action: Action = { name: `role:${person.actor}`, path: steps[0].path, body: steps[0].body, steps, success: `${person.actor} is now ${article(role)}.`,
      onSaved: () => refocus(roleSelector) };
    scope.submit(action, roleRetry && sameAction(roleRetry, action) ? roleRetry.id : undefined);
  };
  const requestRole = (role: Role) => {
    if (selfLosesManage && person.owner && role === 'collaborator') {
      setConfirmSelf(true);
      return;
    }
    changeRole(role);
  };
  const removeSteps: ActionStep[] = [
    ...(person.collaborator ? [{ path: `${base}/collaborators/remove`, body, undo: { path: `${base}/collaborators/add`, body } }] : []),
    ...(person.owner ? [{ path: `${base}/owners/remove`, body }] : []),
  ];
  return <Stack component="li" data-person={person.actor} data-role={roles.join(' ')} direction="row" alignItems="center" gap={1.5} flexWrap="wrap"
    sx={{ borderTop: '1px solid var(--border)', py: 1 }}>
    <Avatar actor={person.actor} />
    <Box sx={{ flex: 1, minWidth: 160 }}>
      <Typography variant="body2" className="mono" sx={{ overflowWrap: 'anywhere' }}>
        {person.actor}{you && <Box component="span" sx={{ fontFamily: 'var(--font)', color: 'text.secondary' }}> (you)</Box>}
      </Typography>
      {added && <Typography data-added-by variant="caption" color="text.secondary" sx={{ display: 'block', fontFamily: 'var(--font)' }}>
        added by {added.by} on {new Date(added.at).toLocaleDateString()}
      </Typography>}
      {lastOwner && editable && <Typography id={note} data-last-owner variant="caption" color="text.secondary">
        The last owner cannot be demoted or removed. Make someone else an owner first.
      </Typography>}
    </Box>
    {editable ? <TextField select size="small" label="Role" value={person.owner ? 'owner' : 'collaborator'} disabled={lastOwner || confirmSelf}
      onChange={event => requestRole(event.target.value as Role)} sx={{ minWidth: 150 }}
      slotProps={{ select: { native: true }, htmlInput: { 'aria-label': `Role for ${person.actor}`, 'aria-describedby': lastOwner ? note : undefined, 'data-role-select': person.actor } }}>
      <option value="owner">Owner</option>
      <option value="collaborator">Collaborator</option>
    </TextField> : <Typography variant="body2" data-role-text tabIndex={-1}>{roles.join(', ')}{person.inactive && ` (inactive: ${person.inactive})`}</Typography>}
    {editable && roleRetry && <ActionButton action={roleRetry} label="Change role" accessibleName={`Change role for ${person.actor}`} variant="outlined" />}
    {editable && confirmSelf &&
      <Stack role="group" aria-label="Confirm demoting yourself" data-confirm-self={person.actor} direction="row" alignItems="center" gap={1} flexWrap="wrap" sx={{ width: '100%' }}>
        <Typography variant="body2">Demote yourself to collaborator? You will lose access to managing people in {workstream.name}.</Typography>
        <Button variant="contained" data-confirm-self-apply autoFocus onClick={() => { setConfirmSelf(false); changeRole('collaborator'); }}>Demote</Button>
        <Button onClick={() => { setConfirmSelf(false); refocus(roleSelector); }}>Cancel</Button>
      </Stack>}
    {editable && !lastOwner && (removing ?
      <Stack role="group" aria-label={`Confirm removing ${person.actor}`} data-confirm-remove={person.actor} direction="row" alignItems="center" gap={1} flexWrap="wrap" sx={{ width: '100%' }}>
        <Typography variant="body2">{selfLosesManage
          ? `Remove yourself from ${workstream.name}? You will lose access to managing people here.`
          : `Remove ${person.actor} from this workstream?`}</Typography>
        <ActionButton action={{ name: 'remove-person', path: removeSteps[0].path, body, steps: removeSteps, success: `Removed ${person.actor}.`,
          onSaved: () => { setRemoving(false); refocus(addPersonField); } }} label="Remove" accessibleName={`Remove ${person.actor}`} variant="contained" color="error" autoFocus />
        <Button onClick={() => { setRemoving(false); refocus(`[data-remove="${CSS.escape(person.actor)}"]`); }}>Cancel</Button>
      </Stack> :
      <Button size="small" variant="outlined" color="error" data-remove={person.actor} aria-label={`Remove ${person.actor}…`} disabled={scope.busy}
        onClick={() => setRemoving(true)}>Remove…</Button>)}
  </Stack>;
}

function AccessRequestRow({ request, workstream }: { request: AccessRequest; workstream: Workstream }) {
  const scope = useActionScope();
  const [grant, setGrant] = useState<Role>('collaborator');
  const [declining, setDeclining] = useState(false);
  if (!scope) return null;
  const path = `${accessPath(workstream)}/${encodeURIComponent(request.id)}`;
  const body = JSON.stringify({ actor: request.requester });
  const base = workstreamPath(workstream);
  const steps: ActionStep[] = [{ path: `${path}/approve` },
    ...(grant === 'owner' ? [{ path: `${base}/owners/add`, body }, { path: `${base}/collaborators/remove`, body }] : [])];
  return <Box component="li" data-access-request={request.id} sx={{ borderTop: '1px solid var(--border)', pt: 1 }}>
    <Typography variant="body2"><span className="mono">{request.requester}</span> asks to collaborate{request.message ? `: “${request.message}”` : ''}</Typography>
    {declining ? <Stack role="group" aria-label={`Confirm declining ${request.requester}`} data-confirm-decline={request.id} mt={1}>
      <Typography variant="body2">Decline {request.requester}’s request? A reason is optional and is shown to them.</Typography>
      <ActionForm name={`decline-access:${request.id}`} path={`${path}/decline`} field="reason" optional success={`Declined ${request.requester}’s request.`}
        fieldLabel="Reason (optional)" label="Decline" accessibleName={`Decline ${request.requester}`} autoFocus onSaved={() => { setDeclining(false); refocus(addPersonField); }}
        after={<Button onClick={() => { setDeclining(false); refocus(`[data-decline="${CSS.escape(request.id)}"]`); }}>Cancel</Button>} />
    </Stack> : <Stack direction="row" gap={1} justifyContent="flex-end" alignItems="center" flexWrap="wrap" mt={1}>
      <TextField select size="small" label="Role to grant" value={grant} sx={{ minWidth: 150 }}
        onChange={event => setGrant(event.target.value as Role)}
        slotProps={{ select: { native: true }, htmlInput: { 'aria-label': `Role to grant ${request.requester}`, 'data-grant': request.id } }}>
        <option value="collaborator">Collaborator</option>
        <option value="owner">Owner</option>
      </TextField>
      <ActionButton action={{ name: `approve-access:${request.id}`, path: steps[0].path, steps, success: `Approved ${request.requester} as ${article(grant)}.`,
        onSaved: () => refocus(addPersonField) }} label={`Approve as ${grant}`} accessibleName={`Approve ${request.requester} as ${grant}`} variant="outlined" />
      <Button data-decline={request.id} aria-label={`Decline ${request.requester}…`} disabled={scope.busy} onClick={() => setDeclining(true)}>Decline…</Button>
    </Stack>}
  </Box>;
}

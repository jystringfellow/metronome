import { Box, Button, Dialog, DialogContent, DialogTitle, IconButton, Stack, Table, TableBody, TableCell, TableHead, TableRow, Typography } from '@mui/material';
import { useEffect, useId, useState } from 'react';
import { readAccess, type AccessRequests, type Workstream } from './api';
import { ActionBusy, ActionForm, ActionScope, type BoardActions } from './BoardActions';

const visuallyHidden = {
  position: 'absolute', width: 1, height: 1, p: 0, m: -1, overflow: 'hidden', clip: 'rect(0 0 0 0)', whiteSpace: 'nowrap', border: 0,
} as const;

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
        accessibleName="Withdraw access request" />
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
          <ActionScope workstream actions={actions} statusAtEnd>
            <ActionBusy onChange={setBusy} />
            <ActionForm name="request-access" path={`${accessPath(workstream)}/request`} field="message" optional fieldLabel="Message (optional)"
              label="Send request" accessibleName="Send access request" autoFocus onSaved={closeSaved}
              after={<Button disabled={busy} onClick={close}>Cancel</Button>} />
          </ActionScope>
        </DialogContent>
      </Dialog>
    </Stack>}
  </Box>;
}

type Person = { actor: string; roles: string[]; collaborator: boolean; owner: boolean; inactive?: string };

function people(workstream: Workstream): Person[] {
  const byActor = new Map<string, Person>();
  const add = (actor: string, role: string) => {
    const person = byActor.get(actor) ?? { actor, roles: [], collaborator: false, owner: false };
    if (!person.roles.includes(role)) person.roles.push(role);
    byActor.set(actor, person);
    return person;
  };
  for (const actor of workstream.owners ?? []) add(actor, 'Owner').owner = true;
  for (const actor of workstream.collaborators ?? []) add(actor, 'Collaborator').collaborator = true;
  for (const member of workstream.members ?? []) {
    const person = add(member.actor, 'Member');
    if (!member.active) person.inactive = member.reason;
  }
  return [...byActor.values()];
}

export function People({ workstream, actions, revision }: { workstream: Workstream; actions?: BoardActions; revision?: number }) {
  const manage = canManage(workstream, actions);
  const access = useAccess(workstream, actions?.actor, manage && !!workstream.access_pending, revision);
  const [removing, setRemoving] = useState<string>();
  const [declining, setDeclining] = useState<string>();
  const heading = useId();
  const rows = people(workstream);
  const path = `/v1/workstreams/${encodeURIComponent(workstream.name)}/collaborators`;
  const pending = access?.can_decide ? access.requests.filter(request => request.status === 'pending' && request.requester !== actions?.actor) : [];
  const refocus = (selector: string) => requestAnimationFrame(() => document.querySelector<HTMLElement>(selector)?.focus());
  const addPersonField = '[data-add-person] input[name="actor"]';
  return <Box component="section" aria-labelledby={heading} data-people={workstream.name}
    sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-m)', bgcolor: 'var(--surface)', px: 2, py: 1.5 }}>
    <Typography id={heading} variant="subtitle1" component="h2" fontWeight={700}>People</Typography>
    {rows.length ? <Table size="small" aria-labelledby={heading} sx={{ mt: 1 }}>
      <TableHead>
        <TableRow>
          <TableCell scope="col">Person</TableCell>
          <TableCell scope="col">Role</TableCell>
          {manage && <TableCell scope="col"><Box component="span" sx={visuallyHidden}>Actions</Box></TableCell>}
        </TableRow>
      </TableHead>
      <TableBody>
        {rows.map(person => <TableRow key={person.actor} data-person={person.actor} data-role={person.roles.join(' ')}>
          <TableCell className="mono" sx={{ overflowWrap: 'anywhere' }}>{person.actor}</TableCell>
          <TableCell>{person.roles.join(', ')}{person.inactive && ` (inactive: ${person.inactive})`}</TableCell>
          {manage && <TableCell align="right">
            {person.collaborator && !person.owner && (removing === person.actor ?
              <Stack role="group" aria-label={`Confirm removing ${person.actor}`} alignItems="flex-end" data-confirm-remove={person.actor}>
                <Typography variant="body2">Remove {person.actor} as a collaborator?</Typography>
                <ActionForm name="remove-collaborator" path={`${path}/remove`} args={{ actor: person.actor }} label="Remove"
                  accessibleName={`Remove ${person.actor}`} autoFocus onSaved={() => { setRemoving(undefined); refocus(addPersonField); }}
                  after={<Button onClick={() => { setRemoving(undefined); refocus(`[data-remove="${CSS.escape(person.actor)}"]`); }}>Cancel</Button>} />
              </Stack> :
              <Button size="small" variant="outlined" data-remove={person.actor} aria-label={`Remove ${person.actor}…`}
                onClick={() => setRemoving(person.actor)}>Remove…</Button>)}
          </TableCell>}
        </TableRow>)}
      </TableBody>
    </Table> : <Typography variant="body2" color="text.secondary">No owners or collaborators</Typography>}
    {manage && <Box data-add-person>
      <ActionForm name="add-collaborator" path={`${path}/add`} field="actor" label="Add person" accessibleName="Add person as collaborator" clearOnSave />
    </Box>}
    {pending.length > 0 && <Box component="section" aria-label="Access requests" data-access={workstream.name} sx={{ mt: 2 }}>
      <Typography variant="subtitle2" component="h3">Access requests ({pending.length})</Typography>
      <Stack component="ul" spacing={1} sx={{ listStyle: 'none', m: 0, p: 0, mt: 1 }}>
        {pending.map(request => <Box component="li" key={request.id} data-access-request={request.id}
          sx={{ borderTop: '1px solid var(--border)', pt: 1 }}>
          <Typography variant="body2"><span className="mono">{request.requester}</span> asks to collaborate{request.message ? `: “${request.message}”` : ''}</Typography>
          {declining === request.id ? <Stack role="group" aria-label={`Confirm declining ${request.requester}`} data-confirm-decline={request.id} mt={1}>
            <Typography variant="body2">Decline {request.requester}’s request? A reason is optional and is shown to them.</Typography>
            <ActionForm name={`decline-access:${request.id}`} path={`${accessPath(workstream)}/${encodeURIComponent(request.id)}/decline`} field="reason" optional
              fieldLabel="Reason (optional)" label="Decline" accessibleName={`Decline ${request.requester}`} autoFocus onSaved={() => { setDeclining(undefined); refocus(addPersonField); }}
              after={<Button onClick={() => { setDeclining(undefined); refocus(`[data-decline="${CSS.escape(request.id)}"]`); }}>Cancel</Button>} />
          </Stack> : <Stack direction="row" gap={1} justifyContent="flex-end" alignItems="center">
            <ActionForm name={`approve-access:${request.id}`} path={`${accessPath(workstream)}/${encodeURIComponent(request.id)}/approve`} label="Approve"
              accessibleName={`Approve ${request.requester}`} onSaved={() => refocus(addPersonField)} />
            <Button sx={{ mt: 1 }} data-decline={request.id} aria-label={`Decline ${request.requester}…`} onClick={() => setDeclining(request.id)}>Decline…</Button>
          </Stack>}
        </Box>)}
      </Stack>
    </Box>}
  </Box>;
}

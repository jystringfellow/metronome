import { Stack, Typography } from '@mui/material';
import { useEffect, useState } from 'react';
import { readAccess, type AccessRequests, type Workstream } from './api';
import { ActionForm, ActionScope, type BoardActions } from './BoardActions';

export function WorkstreamControls({ workstream, actions, canCreate, created, revision }: {
  workstream?: Workstream; actions?: BoardActions; canCreate: boolean; created: (name: string) => void; revision?: number;
}) {
  const manage = actions && !workstream?.archived && (actions.operator || workstream?.owners?.includes(actions.actor));
  const path = `/v1/workstreams/${encodeURIComponent(workstream?.name ?? '')}/collaborators`;
  return <ActionScope workstream key={workstream?.name ?? ''} actions={actions}>
    <Stack spacing={1} aria-label="Workstream people and creation">
      {actions && canCreate && <ActionForm name="create-workstream" path="/v1/workstreams" field="name" label="Create workstream" onSaved={created} />}
      {workstream && <>
        <Typography>Owners: {workstream.owners?.join(', ') || 'none'}</Typography>
        <Typography>Collaborators: {workstream.collaborators?.join(', ') || 'none'}</Typography>
        {manage && <>
          <ActionForm name="add-collaborator" path={`${path}/add`} field="actor" label="Add collaborator" />
          <ActionForm name="remove-collaborator" path={`${path}/remove`} field="actor" label="Remove collaborator" />
        </>}
        {actions && !workstream.archived && !manage && !workstream.collaborators?.includes(actions.actor) && !workstream.access_requesters?.includes(actions.actor) &&
          <AccessRequestForm workstream={workstream} />}
        {actions && !workstream.archived && (manage ? !!workstream.access_pending : workstream.access_requesters?.includes(actions.actor)) &&
          <AccessControls workstream={workstream} actor={actions.actor} revision={revision} />}
      </>}
    </Stack>
  </ActionScope>;
}

function AccessRequestForm({ workstream }: { workstream: Workstream }) {
  return <ActionForm name="request-access" path={`/v1/workstreams/${encodeURIComponent(workstream.name)}/access/request`} field="message" optional label="Request collaborator access" />;
}

function AccessControls({ workstream, actor, revision }: { workstream: Workstream; actor: string; revision?: number }) {
  const [access, setAccess] = useState<AccessRequests & { key: string }>();
  const key = `${workstream.name}:${actor}`;
  useEffect(() => {
    const controller = new AbortController();
    readAccess(workstream.name, controller.signal).then(result => setAccess({ ...result, key }), () => {});
    return () => controller.abort();
  }, [workstream.name, key, revision]);
  if (access?.key !== key) return null;
  const base = `/v1/workstreams/${encodeURIComponent(workstream.name)}/access`;
  const hasRole = access.can_decide || workstream.collaborators?.includes(actor);
  const mine = access.requests.filter(request => request.requester === actor).at(-1);
  const pending = access.can_decide ? access.requests.filter(request => request.status === 'pending' && request.requester !== actor) : [];
  return <Stack spacing={1} data-access={workstream.name}>
    {mine && <Typography data-access-mine={mine.status}>
      Your access request: {mine.status}{mine.decided_by && mine.status !== 'withdrawn' ? ` by ${mine.decided_by}` : ''}{mine.reason ? ` (${mine.reason})` : ''}
    </Typography>}
    {!hasRole && mine?.status === 'pending' &&
      <ActionForm name="withdraw-access" path={`${base}/${encodeURIComponent(mine.id)}/withdraw`} label="Withdraw request" />}
    {!hasRole && mine && mine.status !== 'pending' && <AccessRequestForm workstream={workstream} />}
    {access.can_decide && <Typography>Access requests: {pending.length ? '' : 'none pending'}</Typography>}
    {pending.map(request => <Stack key={request.id} data-access-request={request.id} spacing={0.5}>
      <Typography>{request.requester} asks to collaborate{request.message ? `: “${request.message}”` : ''}</Typography>
      <ActionForm name={`approve-access:${request.id}`} path={`${base}/${encodeURIComponent(request.id)}/approve`} label={`Approve ${request.requester}`} />
      <ActionForm name={`decline-access:${request.id}`} path={`${base}/${encodeURIComponent(request.id)}/decline`} field="reason" optional label={`Decline ${request.requester}`} />
    </Stack>)}
  </Stack>;
}

import { Stack, Typography } from '@mui/material';
import type { Workstream } from './api';
import { ActionForm, ActionScope, type BoardActions } from './BoardActions';

export function WorkstreamControls({ workstream, actions, canCreate, created }: {
  workstream?: Workstream; actions?: BoardActions; canCreate: boolean; created: (name: string) => void;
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
      </>}
    </Stack>
  </ActionScope>;
}

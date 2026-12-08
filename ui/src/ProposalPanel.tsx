import { Alert, Button, Paper, Stack, Typography } from '@mui/material';
import { useEffect, useRef, useState } from 'react';
import type { PendingAction } from './api';
import { postAction, requestID, responseMessage } from './session';

export function ProposalPanel({ id, actor, active, refreshRevision, refresh, expired }: {
  id: string; actor?: string; active: boolean; refreshRevision: number; refresh: () => void; expired: () => void;
}) {
  const [proposal, setProposal] = useState<PendingAction>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [failure, setFailure] = useState('');
  const [reload, setReload] = useState(0);
  const [busy, setBusy] = useState(false);
  const write = useRef<AbortController>(null);
  const onExpired = useRef(expired);
  useEffect(() => { onExpired.current = expired; }, [expired]);
  useEffect(() => () => write.current?.abort(), []);
  const valid = /^P[1-9]\d*$/.test(id);
  const path = `/v1/proposals/${encodeURIComponent(id)}`;

  useEffect(() => {
    if (!active || !actor || !valid) return;
    const controller = new AbortController();
    async function load() {
      setLoading(true);
      try {
        const response = await fetch(path, { credentials: 'same-origin', cache: 'no-store',
          signal: AbortSignal.any([controller.signal, AbortSignal.timeout(15000)]) });
        if (controller.signal.aborted) return;
        if (response.status === 401) return onExpired.current();
        if (!response.ok) throw new Error(response.status === 404 || response.status === 403 ?
          'Proposal is unavailable to this account.' : 'Could not load the proposal.');
        const result: PendingAction = await response.json();
        if (!controller.signal.aborted) {
          setProposal(result.id === id ? result : undefined);
          setError('');
        }
      } catch (problem) {
        if (!controller.signal.aborted) {
          setProposal(undefined);
          setError(problem instanceof Error ? problem.message : 'Could not load the proposal.');
        }
      } finally {
        if (!controller.signal.aborted) setLoading(false);
      }
    }
    void load();
    return () => controller.abort();
  }, [active, actor, id, path, reload, refreshRevision, valid]);

  const canDecide = active && actor && proposal?.addressee === actor && proposal.status === 'pending' &&
    !proposal.redacted && !!proposal.target && (proposal.kind === 'answer' ? typeof proposal.args?.answer === 'string' :
      proposal.kind === 'plan_approve' && !!proposal.plan_seq && !!proposal.target.slices?.length && typeof proposal.args?.tier === 'number');

  async function decide(action: 'confirm' | 'decline') {
    if (!canDecide || loading || write.current) return;
    const controller = new AbortController();
    write.current = controller;
    setBusy(true);
    setFailure('');
    try {
      const response = await postAction(`${path}/${action}`, '{}', requestID(), controller.signal);
      if (controller.signal.aborted) return;
      if (response.status === 401) return onExpired.current();
      if (!response.ok) throw new Error(await responseMessage(response, 'The proposal could not be changed.'));
      setProposal(undefined);
      refresh();
    } catch (problem) {
      if (!controller.signal.aborted) setFailure(problem instanceof Error ? problem.message : 'The proposal could not be changed.');
    } finally {
      if (!controller.signal.aborted) {
        write.current = null;
        setBusy(false);
        setLoading(true);
        setReload(count => count + 1);
      }
    }
  }

  const status = proposal?.stale_reason === 'timed_out' ? 'expired' : proposal?.status;
  return <Paper variant="outlined" sx={{ p: 2 }}><Stack spacing={1.5}>
    <Typography component="h1" variant="h5">Metronome proposal</Typography>
    {!valid ? <Alert severity="warning">Invalid proposal link.</Alert> : !actor || !active ?
      <Typography>Sign in to the board to review this proposal.</Typography> : error ?
        <Alert severity="warning">{error}</Alert> : !proposal ?
          <Typography role="status">{loading ? 'Loading proposal…' : 'Proposal not available.'}</Typography> : <>
            <Typography role="status">Status: {status}</Typography>
            {proposal.redacted ? <Typography>Proposal details are unavailable to this account.</Typography> : <>
              <Typography>{proposal.kind === 'answer' ? 'Proposed ask answer' : 'Proposed plan approval'} · {proposal.id}</Typography>
              <Typography>Target: {proposal.flag_id}{proposal.plan_seq ? ` · plan revision ${proposal.plan_seq}` : ''}</Typography>
              {proposal.target?.question && <Typography sx={{ whiteSpace: 'pre-wrap' }}>{proposal.target.question}</Typography>}
              {proposal.kind === 'answer' && <Typography sx={{ whiteSpace: 'pre-wrap' }}>{proposal.args?.answer}</Typography>}
              {proposal.kind === 'plan_approve' && typeof proposal.args?.tier === 'number' && <Typography>Proposed tier: {proposal.args.tier}</Typography>}
              {proposal.target?.slices && <ol>{proposal.target.slices.map((slice, index) => <li key={index}>
                <Typography>{slice.title} · {slice.repo}</Typography>
                {slice.criteria?.length ? <ul>{slice.criteria.map((criterion, position) => <li key={position}>{criterion}</li>)}</ul> : null}
                {slice.notes && <Typography sx={{ whiteSpace: 'pre-wrap' }}>{slice.notes}</Typography>}
                {slice.approvers?.length ? <Typography>Approvers: {slice.approvers.join(', ')}</Typography> : null}
                {slice.after?.length || slice.after_items?.length ?
                  <Typography>After: {[...(slice.after ?? []), ...(slice.after_items ?? [])].join(', ')}</Typography> : null}
              </li>)}</ol>}
              {proposal.target?.decisions?.length ? <>
                <Typography component="h2" variant="subtitle1">Assumed answers accepted on confirmation</Typography>
                <ol>{proposal.target.decisions.map((decision, index) => <li key={index}>
                  <Typography sx={{ whiteSpace: 'pre-wrap' }}>{decision.question}</Typography>
                  <Typography sx={{ whiteSpace: 'pre-wrap' }}>Assumed: {decision.assumed}</Typography>
                </li>)}</ol>
              </> : null}
              {proposal.note && <Typography sx={{ whiteSpace: 'pre-wrap' }}>{proposal.note}</Typography>}
              {failure && <Alert severity="warning">{failure}</Alert>}
              {canDecide && <Stack direction="row" spacing={1}>
                <Button variant="contained" disabled={loading || busy} onClick={() => void decide('confirm')}>Confirm</Button>
                <Button variant="outlined" disabled={loading || busy} onClick={() => void decide('decline')}>Decline</Button>
              </Stack>}
            </>}
          </>}
  </Stack></Paper>;
}

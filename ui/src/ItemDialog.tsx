import { Accordion, AccordionDetails, AccordionSummary, Alert, Box, Button, Chip, Dialog, DialogTitle, Link, Stack, Tab, Tabs, Typography } from '@mui/material';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import { criteriaAskText, criteriaBodyRevision, criteriaSyncPending } from './criteria';
import type { CriteriaMetadata, Item, Slice } from './api';
import type { Tone } from './theme';
import { ActionForm, ActionScope, type BoardActions } from './BoardActions';
import { useNow } from './clock';
import { PRLink, RelativeTime, ReleaseReport, RunView, SliceState, statusText, threadLocation } from './Columns';
import { canVetoAutoMerge, active, itemAsks, canAnswerAsk, planGateText, skillRef, skillText, type Lookup } from './derive';
import { eventLimit, eventPlacement, eventSentence, type BoardEvent } from './events';
import { amendActions, mergeHoldText, nextStep, proposalText, shellArg } from './nextStep';
import { BoardLink } from './Rail';
import { Journey } from './Journey';
import type { Selection } from './route';


function sliceTone(slice: Slice): Tone | undefined {
  if (slice.rework) return 'warn';
  switch (slice.status) {
    case 'merged': return 'ok';
    case 'dropped': case 'queued': return undefined;
    default: return 'info';
  }
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return <Box component="section" mt={2}>
    <Typography component="h3" variant="subtitle1" fontWeight={700}
      sx={{ fontSize: '0.75rem', textTransform: 'uppercase', letterSpacing: '0.06em', color: 'var(--muted)', mb: 0.75 }}>
      {title}
    </Typography>
    {children}
  </Box>;
}

function CriteriaList({ criteria }: { criteria?: string[] | null }) {
  return criteria?.length ? <ul>{criteria.map((text, index) => <li key={index} style={{ whiteSpace: 'pre-wrap' }}>{text}</li>)}</ul> :
    <Typography color="text.secondary">No acceptance criteria.</Typography>;
}

function criteriaAttribution(origin: string) {
  switch (origin) {
    case 'criteria_revised': return 'Revised by';
    case 'amend_approved': return 'Plan amend by';
    case 'plan_approved': return 'Plan approved by';
    default: return `${statusText(origin)} by`;
  }
}

function Criteria({ target }: { target: CriteriaMetadata & { id: string; criteria?: string[] | null } }) {
  const revision = target.criteria_revision ?? 0;
  const latest = target.criteria_history?.slice().reverse().find(change => change.revision === revision);
  const planChange = latest && latest.origin !== 'criteria_revised';
  return <Box component="section" aria-label={`${target.id} acceptance criteria`} sx={{ whiteSpace: 'pre-wrap', mt: 1 }}>
    <Typography fontWeight={700}>Acceptance criteria · revision {revision}</Typography>
    {planChange ? <Typography>{criteriaAttribution(latest.origin)} {latest.actor}{latest.at && <> · <RelativeTime at={latest.at} /></>}</Typography> :
      target.criteria_revised_by && <Typography>Revised by {target.criteria_revised_by}{target.criteria_revised_reason && `: ${target.criteria_revised_reason}`}
        {target.criteria_revised_at && <> · <RelativeTime at={target.criteria_revised_at} /></>}</Typography>}
    <Box data-current-criteria><CriteriaList criteria={target.criteria} /></Box>
    {!!target.criteria_history?.length && <details>
      <summary>Criteria revision history for {target.id}</summary>
      <ol>{target.criteria_history.map((change, index) => <li key={change.event_id ?? index}>
        <Typography>Revision {change.previous_revision}</Typography>
        <CriteriaList criteria={change.previous_criteria} />
        <Typography>Revision {change.revision} · {criteriaAttribution(change.origin)} {change.actor}{change.reason && `: ${change.reason}`}
          {change.at && <> · <RelativeTime at={change.at} /></>}</Typography>
        <CriteriaList criteria={change.criteria} />
      </li>)}</ol>
    </details>}
  </Box>;
}

export function EventRow({ event, lookup, prefix = '', text }: { event: BoardEvent; lookup: Lookup; prefix?: string; text?: string }) {
  return <li><Typography component="span" color="text.secondary"><RelativeTime at={event.at} /></Typography> · {prefix}{text ?? eventSentence(event, lookup)}</li>;
}

function Command({ command, alternative, release }: { command: string; alternative?: string | false; release?: boolean }) {
  const code = useRef<HTMLElement>(null);
  const [announcement, setAnnouncement] = useState('');
  async function copy() {
    try {
      await navigator.clipboard.writeText(command);
      setAnnouncement('Copied');
    } catch {
      const range = document.createRange();
      range.selectNodeContents(code.current!);
      const selection = window.getSelection();
      selection?.removeAllRanges();
      selection?.addRange(range);
      setAnnouncement('Press Ctrl+C to copy');
    }
  }
  return <>
    <pre><code ref={code}>{command}</code></pre>
    <Button onClick={() => void copy()} data-key="detail:copy">Copy command</Button>
    <Typography color="text.secondary" aria-live="polite">{announcement}</Typography>
    {alternative && <>
      <Typography>{release ? 'Or finish the release by hand:' : 'Or assign it to a runner:'}</Typography>
      <pre><code>{alternative}</code></pre>
    </>}
  </>;
}

const feedbackMoveStatuses = ['submitted', 'pr_open', 'in_review', 'approved'];

function Details({ item, lookup, events, selection, actions }: {
  item: Item; lookup: Lookup; events: BoardEvent[]; selection: Selection; actions?: BoardActions;
}) {
  const now = useNow();
  const slices = lookup.itemSlices.get(item.id) ?? [];
  const asks = itemAsks(lookup, item.id);
  const droppedIDs = [...new Set([...(item.dropped_slices ?? []), ...slices.filter(slice => slice.status === 'dropped').map(slice => slice.id)])];
  const history = events.slice().reverse().filter(event => eventPlacement(event, lookup).item?.id === item.id || event.data?.dropped_items?.includes(item.id)).slice(0, 50);
  const [command, explanation, alternative, pr, prAsk] = nextStep(item, slices, asks, lookup, now, actions?.actor);
  const planRun = lookup.openPlans.get(item.id);
  const releaseRun = lookup.openReleases.get(item.id);
  const sendBack = `metronome plan send-back ${shellArg(item.id)} --reason TEXT`;
  const authored = !!item.planned_slices?.length && !item.started;
  const untouched = item.status === 'executing' && !!slices.length && slices.every(slice => slice.status === 'queued' && !slice.last_run_id);
  const noPR = slices.every(slice => !slice.pr && !slice.adopted);
  const canWithdraw = untouched && noPR && !authored && !item.amend?.revision;
  const canWithdrawAuto = canWithdraw && (!actions || actions.actor === item.owner);
  const proposal = actions?.proposal;
  const proposalRevision = proposal?.revision ?? item.proposal_revision;
  const itemPath = `/v1/items/${encodeURIComponent(item.id)}`;
  const amend = item.amend;
  const amendRevision = amend?.revision;
  const amendAccess = amendActions(item, actions?.actor);
  const sendBackForm = <ActionForm name="send-back" path={`${itemPath}/plan/send-back`} field="reason" label="Send back plan"
    args={proposal && { revision: proposal.revision }} />;
  const [showAllDetails, setShowAllDetails] = useState(false);
  const detailLines = (item.details ?? '').split('\n');
  const detailsCut = detailLines.length > 10 && !showAllDetails;
  const hasPlan = !!item.proposal?.length || !!item.decisions?.length || !!amend || !!item.auto_approval || !!item.plan_approved_by || !!planRun || !!item.last_plan_run_id;
  const planPending = (item.status === 'planning' && !!item.proposal?.length) || !!amend;
  const [tab, setTab] = useState<'overview' | 'plan' | 'slices' | 'journey' | 'activity'>(() => planPending || (!!item.auto_approval && canWithdraw) ? 'plan' : slices.length ? 'slices' : 'overview');
  const shownTab = tab === 'plan' && !hasPlan ? slices.length ? 'slices' : 'overview' : tab;
  const pane = { flex: 1, minHeight: 0, overflowY: 'auto', px: 3, py: 2.5, overflowWrap: 'anywhere', scrollbarWidth: 'thin',
    '& pre': { whiteSpace: 'pre-wrap', p: 1.25, my: 1, bgcolor: 'var(--surface-2)', border: '1px solid var(--border)', borderRadius: 'var(--radius-s)', fontSize: '0.8125rem' } } as const;
  return <Box sx={{ display: 'flex', flexDirection: 'column', flex: 1, minHeight: 0 }}>
    <ActionScope actions={actions}>
    <Tabs value={shownTab} onChange={(_, next) => setTab(next)} aria-label="Item sections" TabIndicatorProps={{ sx: { bgcolor: 'var(--focus)' } }}
      sx={{ flex: 'none', px: 2, borderBottom: '1px solid var(--border)', minHeight: 44,
        '& .MuiTab-root': { textTransform: 'none', fontSize: '0.8125rem', fontWeight: 600, minHeight: 44, px: 1.5, color: 'var(--muted)' },
        '& .MuiTab-root.Mui-selected': { bgcolor: 'transparent', color: 'var(--text)' } }}>
      <Tab value="overview" label="Overview" data-key="tab:overview" sx={{ minHeight: 44 }} />
      <Tab value="slices" label={`Slices ${slices.length}`} data-key="tab:slices" sx={{ minHeight: 44 }} />
      <Tab value="plan" label={planPending ? 'Plan · needs a person' : `Plan and decisions${item.decisions?.length ? ` ${item.decisions.length}` : ''}`} data-key="tab:plan" disabled={!hasPlan} sx={{ minHeight: 44 }} />
      <Tab value="journey" label="Journey" data-key="tab:journey" sx={{ minHeight: 44 }} />
      <Tab value="activity" label="Activity" data-key="tab:activity" sx={{ minHeight: 44 }} />
    </Tabs>
    <Box sx={{ display: 'flex', flex: 1, minHeight: 0, '@media (max-width: 767px)': { flexDirection: 'column', overflowY: 'auto' } }}>
      <Box sx={{ ...pane, '@media (max-width: 767px)': { flex: 'none', overflowY: 'visible' } }}>
        <Box role="tabpanel" hidden={shownTab !== 'overview'} data-tab-panel="overview"><>
    {lookup.workstreams.get(item.workstream)?.archived && <Alert severity="info">Archived workstream · read-only</Alert>}
    {!!item.labels?.length && <Stack direction="row" gap={0.75} flexWrap="wrap" mt={1}>{item.labels.map(label => <BoardLink key={label}
      underline="none"
      sx={{
        px: 1, py: 0.25, borderRadius: '999px', fontSize: '0.75rem', fontWeight: 600,
        border: '1px solid var(--border)', bgcolor: 'var(--surface-2)', color: 'var(--text)',
        '&:hover': { borderColor: 'var(--focus)', color: 'var(--accent-text)' },
      }}
      selection={{ ...selection, item: undefined, workstream: item.workstream, label }}>{label}</BoardLink>)}</Stack>}

          {item.intent && <Section title="Intent"><Typography>{item.intent}</Typography></Section>}
          {item.details && <Section title="Details">
            <Typography sx={{ whiteSpace: 'pre-wrap' }}>{detailsCut ? detailLines.slice(0, 8).join('\n') : item.details}</Typography>
            {detailLines.length > 10 && <Button size="small" onClick={() => setShowAllDetails(!showAllDetails)} sx={{ mt: 1, px: 0, border: 0, color: 'var(--accent-text)' }}>
              {showAllDetails ? 'Show less' : `Show full details (${detailLines.length - 8} more lines)`}
            </Button>}
          </Section>}
    {item.send_back_reason && (item.status === 'planning' || item.status === 'ready') && <Section title="Send-back">
      <Typography sx={{ whiteSpace: 'pre-wrap' }}>{item.send_back_reason}</Typography>
      {item.send_back_reason_stale && <Typography>Refreshed since send-back</Typography>}
    </Section>}
    <Criteria target={item} />
    {!!item.release_attempts && <Section title="Release">
      <Typography>Attempts: {item.release_attempts}</Typography>
      {releaseRun && <RunView run={releaseRun} state="release" now={now} leaseSeconds={lookup.leaseSeconds} full />}
      <ReleaseReport item={item} />
    </Section>}

        </></Box>
        <Box role="tabpanel" hidden={shownTab !== 'slices'} data-tab-panel="slices"><>
    <Section title="Slices">{slices.length ? <Box component="ul" sx={{ m: 0, p: 0, listStyle: 'none', display: 'flex', flexDirection: 'column', gap: 1 }}>{slices.map(slice => {
      const run = slice.status !== 'dropped' ? lookup.openRuns.get(slice.id) : undefined;
      return <Box component="li" key={slice.id} sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-s)', bgcolor: 'var(--surface-2)', py: '1px' }}><Accordion disableGutters elevation={0} defaultExpanded={slices.length === 1}
        sx={{ bgcolor: 'transparent', '&::before': { display: 'none' } }}>
        <AccordionSummary data-slice-row={slice.id} sx={{ minHeight: 52, '& .MuiAccordionSummary-content': { alignItems: 'center', gap: 1.5, flexWrap: 'wrap', my: 1 } }}>
          <Typography component="strong" variant="body2" fontWeight={700} className="mono" sx={{ flex: 'none' }}>{slice.id}</Typography>
          <Typography component="span" variant="body2" sx={{ flex: '1 1 260px', minWidth: 0 }}>{slice.title}</Typography>
          <Chip size="small" data-tone={sliceTone(slice)} label={statusText(slice.status)} />
          {slice.pr && slice.status !== 'dropped' && <Typography variant="caption" color="text.secondary" sx={{ flex: 'none' }}>
            <span onClick={event => event.stopPropagation()} onKeyDown={event => event.stopPropagation()}><PRLink pr={slice.pr} linkKey={`slice-row:${slice.id}:pr`} /></span>
            {' · '}{slice.pr.checks_recorded ? slice.pr.checks_green ? 'checks passed' : 'checks failed' : 'checks not recorded'}</Typography>}
        </AccordionSummary>
        <AccordionDetails sx={{ pt: 0 }}>
        <SliceState {...{ slice, lookup }} dialog />
        {actions && canVetoAutoMerge(item, slice, lookup.workstreams.get(item.workstream), actions.actor) && slice.auto_merge_hold && <ActionForm name="veto" path={`/v1/slices/${encodeURIComponent(slice.id)}/auto-merge/veto`} field="reason" label="Veto" />}
        {slice.pr?.approved_by && <Typography variant="body2">Approved by {slice.pr.approved_by}{slice.pr.approved_kind && ` (${slice.pr.approved_kind})`}</Typography>}
        <Criteria target={slice} />
        {slice.status !== 'dropped' && !!slice.review_hold?.threads?.length && <Box component="ul" sx={{ my: 0.5, pl: 2.5 }} aria-label="Review threads">
          {slice.review_hold.threads.map(thread => {
            const label = threadLocation(thread);
            const href = /^https?:\/\//i.test(thread.url) && URL.canParse(thread.url) ? new URL(thread.url).href : undefined;
            return <Typography component="li" variant="body2" key={thread.id}>
              {href ? <Link href={href} target="_blank" rel="noopener noreferrer">{label}</Link> : label}
              {!slice.review_hold?.threads_current && ' (stale evidence)'}
            </Typography>;
          })}
        </Box>}
        {slice.repo && <Typography variant="body2" color="text.secondary" className="mono">{slice.repo}</Typography>}
        {slice.pr && slice.status === 'dropped' && <Typography variant="body2">Historical PR: <PRLink pr={slice.pr} /> · excluded from review/rework; {slice.dropped_pr_merged ? 'merged on GitHub after the drop' : 'no merge observed'}</Typography>}
        {slice.pr && slice.status !== 'dropped' && <Typography variant="body2"><PRLink pr={slice.pr} ask={slice.merge_hold ? undefined : slice.merge_ask} /> · {slice.pr.checks_recorded ?
          slice.pr.checks_green ? 'Checks passed' : 'Checks failed' : 'Checks not recorded'}
          {slice.merge_hold ? ` · ${mergeHoldText(slice.merge_hold)}` : slice.merge_ask && ` · ${slice.merge_ask.criteria_out_of_date ? 'Merge ask' : 'Ready to merge'} · for @${slice.merge_ask.owner}`}</Typography>}
        {slice.pr && slice.status !== 'dropped' && slice.status !== 'merged' && slice.feedback_rule && (slice.feedback_rule === 'any_time' || feedbackMoveStatuses.includes(slice.status)) && <Typography variant="body2" color="text.secondary" data-feedback-rule={slice.feedback_rule}>Review feedback: {slice.feedback_rule === 'any_time' ? 'counted whenever it was posted' : 'old time floor (not yet moved to the any-time rule)'}</Typography>}
        {slice.status !== 'dropped' && slice.merge_ask?.criteria_out_of_date && <Typography data-criteria-ask sx={{ color: 'var(--warn)' }}>{criteriaAskText(slice.merge_ask)}</Typography>}
        {criteriaSyncPending(item, slice) &&
          <Typography data-criteria-sync sx={{ color: 'var(--warn)' }}>PR criteria sync pending · body revision {slice.criteria_pr_body_synced_rev ?? 0} · required owner revision {criteriaBodyRevision(slice)} · current revision {slice.criteria_revision ?? 0}</Typography>}
        {run ? <RunView run={run} state={statusText(slice.status)} now={now} leaseSeconds={lookup.leaseSeconds} full /> : slice.last_run_id && <Typography variant="body2" color="text.secondary">Last run: {slice.last_run_id}</Typography>}
        </AccordionDetails>
      </Accordion></Box>;
    })}</Box> : <Typography color="text.secondary">No slices yet.</Typography>}</Section>
    {!!droppedIDs.length && <Section title="Dropped slices"><Typography>{droppedIDs.join(', ')}</Typography></Section>}

        </></Box>
        <Box role="tabpanel" hidden={shownTab !== 'plan'} data-tab-panel="plan"><>
    {!!item.proposal?.length && <Section title="Proposed plan">
      <Typography>{proposalText(item)}</Typography>
      {item.proposal_skill && <Typography data-proposal-skill={skillRef(item.proposal_skill)}>Proposed by a run with {skillText(item.proposal_skill)}</Typography>}
      {proposalRevision && <Typography>Proposal revision {proposalRevision}{proposal && ` · ${proposal.source}`}{proposal?.hand_proposer && ` · proposed by ${proposal.hand_proposer}`}</Typography>}
      {actions && <ol>{item.proposal.map((slice, index) => <li key={index}>
        <strong>{slice.title}</strong>{slice.repo && ` · ${slice.repo}`}
        {slice.notes && <Typography sx={{ whiteSpace: 'pre-wrap' }}>{slice.notes}</Typography>}
        {!!slice.criteria?.length && <ul>{slice.criteria.map((criterion, position) => <li key={position}>{criterion}</li>)}</ul>}
        {!!slice.approvers?.length && <Typography>Approvers: {slice.approvers.join(', ')}</Typography>}
        {!!slice.after?.length && <Typography>After proposed slices: {slice.after.join(', ')}</Typography>}
        {!!slice.after_items?.length && <Typography>After items: {slice.after_items.join(', ')}</Typography>}
      </li>)}</ol>}
      {!!item.proposal_decisions?.length && <Section title="Decisions (assumed answers)"><ol>{item.proposal_decisions.map((decision, index) => <li key={index}>
        <Typography sx={{ whiteSpace: 'pre-wrap' }}>{decision.question}</Typography>
        {!!decision.options?.length && <ul>{decision.options.map((option, position) => <li key={position} style={{ whiteSpace: 'pre-wrap' }}>{option}</li>)}</ul>}
        <Typography sx={{ whiteSpace: 'pre-wrap' }}>Assumed: {decision.assumed}</Typography>
        {!!decision.affects?.length && <Typography>Affects slices {decision.affects.join(', ')}</Typography>}
      </li>)}</ol></Section>}
      {actions ? !authored && item.status === 'planning' && <>
        {proposal && <ActionForm name="approve" path={`${itemPath}/plan/approve`} args={{ proposal_revision: proposal.revision }}
          label={`Approve plan at revision ${proposal.revision} (confirms ${item.predicted_tier === undefined ? 'the predicted tier' : `tier ${item.predicted_tier}`}${item.proposal_decisions?.length ? ' and assumed answers' : ''})`} />}
        {sendBackForm}
      </> : !authored && <>
        <pre><code>metronome plan approve {shellArg(item.id)}</code></pre>
        <pre><code>{sendBack}</code></pre>
      </>}
    </Section>}
    {!!item.decisions?.length && <Section title="Decisions">
      {!!item.decision_revision && <Typography>Decision revision {item.decision_revision}</Typography>}
      <ol>{item.decisions.map((decision, index) => <li key={index}>
      <Typography sx={{ whiteSpace: 'pre-wrap' }}>{decision.question}</Typography>
      <Typography sx={{ whiteSpace: 'pre-wrap' }}>Answer: {decision.answer}</Typography>
      {decision.answer !== decision.assumed && <Typography sx={{ whiteSpace: 'pre-wrap' }}>Assumed: {decision.assumed}</Typography>}
      <Typography>Answered by {decision.answered_by} · <RelativeTime at={decision.answered_at} /></Typography>
    </li>)}</ol></Section>}
    {amend && <Section title="Plan amend">
      <Typography>{statusText(amend.phase)} · Affected positions: {amend.affected.join(', ')}</Typography>
      {!!amendRevision && <Typography>Amend revision {amendRevision}</Typography>}
      {amend.skill_pin && <Typography data-amend-skill={skillRef(amend.skill_pin)}>Proposed by a run with {skillText(amend.skill_pin)}</Typography>}
      {!!amend.patch?.length && <ul>{amend.patch.map((slice, index) => <li key={index}>
        <strong>{slice.replaces ? `Replace position ${slice.replaces}` : 'Append'}: {slice.title}</strong>{slice.repo && ` · ${slice.repo}`}
        {slice.notes && <Typography sx={{ whiteSpace: 'pre-wrap' }}>{slice.notes}</Typography>}
        {!!slice.criteria?.length && <ul>{slice.criteria.map((criterion, position) => <li key={position}>{criterion}</li>)}</ul>}
        {!!slice.approvers?.length && <Typography>Approvers: {slice.approvers.join(', ')}</Typography>}
        {!!slice.after?.length && <Typography>After slices: {slice.after.join(', ')}</Typography>}
        {!!slice.after_items?.length && <Typography>After items: {slice.after_items.join(', ')}</Typography>}
      </li>)}</ul>}
      {!!amendRevision && (actions ? <>
        {amendAccess.approve && <ActionForm name="approve" path={`${itemPath}/plan/approve`} args={{ proposal_revision: amendRevision }} label="Approve amend" />}
        {amendAccess.decline && <ActionForm name="send-back" path={`${itemPath}/plan/send-back`} args={{ revision: amendRevision }} field="reason" label="Decline amend" />}
      </> : <>
        <Typography>Only the eligible approver may approve. The owner or named approver may decline. A tokenless proposer may do neither.</Typography>
        <pre><code>{`metronome plan approve ${shellArg(item.id)} --revision ${amendRevision}\n${sendBack} --revision ${amendRevision}`}</code></pre>
      </>)}
    </Section>}
    {item.auto_approval ? <Section title="Plan approval">
      <Typography>Approved automatically by the workstream's plan gate ({planGateText(item.auto_approval.gate)}) at tier {item.auto_approval.tier}.</Typography>
      {canWithdrawAuto && (actions ? sendBackForm : <pre><code>{sendBack}</code></pre>)}
    </Section> : item.plan_approved_by && <Section title="Plan approval">
      <Typography>Approved by {item.plan_approved_by}.</Typography>
      {canWithdraw && (actions ? sendBackForm : <pre><code>{sendBack}</code></pre>)}
    </Section>}
    {(planRun || item.last_plan_run_id) && <Section title="Planning run">{planRun ? <RunView run={planRun} state="planning" now={now} leaseSeconds={lookup.leaseSeconds} full /> :
      <Typography>Last run: {item.last_plan_run_id}</Typography>}</Section>}

        </></Box>
        {shownTab === 'journey' && <Journey item={item} lookup={lookup} refreshKey={events.at(-1)?.seq} />}
        <Box role="tabpanel" hidden={shownTab !== 'activity'} data-tab-panel="activity"><>
    <Section title="History">{history.length ? <ol data-history>{history.map(event => <EventRow key={event.id} event={event} lookup={lookup} />)}</ol> :
      <Typography color="text.secondary">No recent events.</Typography>}
      {events.length === eventLimit && Date.parse(events[0].at) > Date.parse(item.added_at ?? '') &&
        <Typography color="text.secondary">Older events are not loaded. Run metronome events for the full log.</Typography>}
    </Section>

        </></Box>
      </Box>
      <Box sx={{ ...pane, flex: '0 0 300px', borderLeft: '1px solid var(--border)', bgcolor: 'var(--surface-2)', px: 2.5,
        '@media (max-width: 767px)': { flex: 'none', overflowY: 'visible', borderLeft: 0, borderTop: '1px solid var(--border)' } }}>
        <Typography color="text.secondary" className="mono" sx={{ fontSize: '0.8125rem', mb: 0.5 }}>{item.ref} · {item.owner} · {statusText(item.status)} · <BoardLink
          data-key="detail:workstream" underline="hover" selection={{ ...selection, item: undefined, workstream: item.workstream }}>{item.workstream}</BoardLink></Typography>
    <Typography variant="body2">Owner: {item.owner}{item.previous_owner && item.previous_owner !== item.owner ? ` (was ${item.previous_owner})` : ''}</Typography>
    {slices.some(slice => slice.pr && slice.status !== 'dropped') && <Section title="Pull requests">
      <Box component="ul" sx={{ m: 0, p: 0, listStyle: 'none', display: 'flex', flexDirection: 'column', gap: 0.5 }}>
        {slices.filter(slice => slice.pr && slice.status !== 'dropped').map(slice => <Box component="li" key={slice.id} sx={{ fontSize: '0.8125rem' }}>
          <PRLink pr={slice.pr!} linkKey={`pull-requests:${slice.id}`} /> <Typography component="span" variant="caption" color="text.secondary" className="mono">
            {slice.pr!.repo} · {slice.id} · {statusText(slice.status)}</Typography>
        </Box>)}
      </Box>
    </Section>}
    <Section title="Assignment"><Typography>{item.assignment ?
      `Assigned to ${item.assignment.runner} by ${item.assignment.by} · ${new Date(item.assignment.at ?? 0).toLocaleString()}` : 'Not assigned'}</Typography>
      {actions && active(item) && <ActionForm name="assign" path={`${itemPath}/assign`} field="runner" label="Assign" />}
      {actions && item.assignment && <ActionForm name="unassign" path={`${itemPath}/unassign`} label="Unassign" />}
    </Section>
    <Section title="Asks">{asks.length ? <Box component="ul" sx={{ m: 0, p: 0, listStyle: 'none', display: 'flex', flexDirection: 'column', gap: 1 }}>{asks.map(ask => {
      const slice = lookup.slices.get(ask.subject.id);
      return <Box component="li" key={ask.id}
        sx={{ p: 1.5, border: '1px solid var(--focus)', borderRadius: 'var(--radius-s)', bgcolor: 'var(--surface-2)' }}>
        <Typography component="strong" display="block" variant="body2" fontWeight={700} className="mono">{ask.id} · {ask.owner} · {ask.ask} · {ask.subject.id}</Typography>
        <Typography sx={{ whiteSpace: 'pre-wrap', mt: 0.5 }}>{ask.id === item.auto_approval?.notice_id && !canWithdrawAuto ?
          ask.question.replace(`Answer to acknowledge, or send it back before any slice is claimed or has a PR: metronome plan send-back ${item.id} --reason TEXT.`,
            'Answer to acknowledge.') : ask.ask === 'auto_merge_hold' &&
            (!slice || !canVetoAutoMerge(item, slice, lookup.workstreams.get(item.workstream), actions?.actor)) ?
            ask.question.replace(` Veto with metronome merge veto ${ask.subject.id} --reason TEXT.`, '') : ask.question}</Typography>
        {ask.ask === 'merge' && ask.criteria_out_of_date && <Typography data-criteria-ask sx={{ color: 'var(--warn)' }}>{criteriaAskText(ask)}</Typography>}
        {ask.raised_at && <Typography variant="body2" color="text.secondary" mt={0.5}>Waiting since <RelativeTime at={ask.raised_at} /></Typography>}
        {actions && canAnswerAsk(ask) && (ask.id === item.release_signoff
          ? actions.actor === item.owner && (actions.operator || lookup.workstreams.get(item.workstream)?.owners?.includes(actions.actor) || lookup.workstreams.get(item.workstream)?.collaborators?.includes(actions.actor))
          : actions.actor === ask.owner || actions.operator || lookup.workstreams.get(item.workstream)?.owners?.includes(actions.actor) || lookup.workstreams.get(item.workstream)?.collaborators?.includes(actions.actor)) &&
          <ActionForm name={`answer:${ask.id}`} path={`/v1/flags/${encodeURIComponent(ask.id)}/resolve`} field="answer" label="Answer ask" />}
      </Box>;
    })}</Box> : <Typography color="text.secondary">No open asks.</Typography>}</Section>

      </Box>
    </Box>
    <Box component="section" sx={{ flex: 'none', borderTop: '1px solid var(--border)', px: 3, py: 1.25, maxHeight: 160, overflowY: 'auto', bgcolor: 'var(--surface)',
      display: 'flex', alignItems: 'center', gap: 1.5, flexWrap: 'wrap',
      '& pre': { m: 0, p: '6px 12px', bgcolor: 'var(--surface-2)', border: '1px solid var(--border)', borderRadius: 'var(--radius-s)', fontSize: '0.8125rem', whiteSpace: 'pre-wrap', flex: '0 1 auto' } }}>
      <Typography component="h3" sx={{ fontSize: '0.6875rem', fontWeight: 700, textTransform: 'uppercase', letterSpacing: '0.06em', color: 'var(--muted)' }}>Next step</Typography>
      <Typography variant="body2" sx={{ flex: '1 1 260px', minWidth: 0 }}>{explanation}</Typography>
      {command && <Command key={command} command={command} alternative={alternative} release={item.holds_release} />}
      {pr && <PRLink pr={pr} ask={prAsk} linkKey="detail:next:pr" />}

    </Box>
    </ActionScope>
  </Box>;
}

export function ItemDialog({ selection, pending, item, lookup, events, close, restoreFocus, actions, readError }: {
  selection: Selection; pending: boolean; item?: Item; lookup?: Lookup; events: BoardEvent[];
  close: () => void; restoreFocus: () => void; actions?: BoardActions; readError?: string;
}) {
  const tier = item && (['ready', 'shelved', 'planning'].includes(item.status) ? item.predicted_tier : item.confirmed_tier);
  const slices = item && lookup ? (lookup.itemSlices.get(item.id) ?? []).filter(slice => slice.status !== 'dropped') : [];
  const reworking = slices.filter(slice => slice.rework && slice.status !== 'merged').length;
  const asks = item && lookup ? itemAsks(lookup, item.id).length : 0;
  const [linkNote, setLinkNote] = useState('');
  useEffect(() => setLinkNote(''), [selection.item]);
  async function copyLink() {
    try {
      await navigator.clipboard.writeText(location.href);
      setLinkNote('Link copied');
    } catch {
      setLinkNote('Could not copy. Copy the address from the browser bar.');
    }
  }
  return <Dialog open={!!selection.item} onClose={close} disableRestoreFocus aria-labelledby="detail-title"
    fullWidth maxWidth={false} slotProps={{ transition: { onExited: restoreFocus }, paper: { sx: {
      width: 'min(1180px, 96vw)', height: 'min(860px, 94vh)', maxWidth: 'none', display: 'flex', flexDirection: 'column', overflow: 'hidden', bgcolor: 'var(--surface)',
    } } }}>
    <Stack direction="row" alignItems="flex-start" justifyContent="space-between" px={3} pt={2.25} pb={1.25} gap={2} sx={{ flex: 'none' }}>
      <Stack gap={0.75} minWidth={0}>
        {item && <Typography variant="caption" color="text.secondary" className="mono">{item.workstream}</Typography>}
        <DialogTitle id="detail-title" sx={{ p: 0, fontSize: '1.25rem', lineHeight: 1.3, overflowWrap: 'anywhere' }}>
          {item ? `${item.ref} ${item.title}` : pending ? 'Loading item' : `No item ${selection.item} on this board`}
        </DialogTitle>
        {item && <Stack direction="row" gap={0.75} flexWrap="wrap" alignItems="center">
          <Chip size="small" data-tone="info" label={statusText(item.status)} />
          {!!tier && <Chip size="small" label={`Tier ${tier}`} />}
          <Chip size="small" label={`Owner: ${item.owner}`} />
          {item.auto_approval ? <Chip size="small" data-tone="ok" label="Plan approved by gate" /> : item.plan_approved_by && <Chip size="small" data-tone="ok" label="Plan approved" />}
          {reworking > 0 && <Chip size="small" data-tone="warn" label={`${reworking} ${reworking === 1 ? 'slice' : 'slices'} in rework`} />}
          {asks > 0 && <Chip size="small" data-tone="warn" label={`${asks} open ${asks === 1 ? 'ask' : 'asks'}`} />}
        </Stack>}
      </Stack>
      <Stack direction="row" gap={1} sx={{ flexShrink: 0 }}>
        <Button onClick={close} data-key="detail:close" sx={{ whiteSpace: 'nowrap' }} disableRipple autoFocus>Close</Button>
        {item && <Button onClick={() => void copyLink()} data-key="detail:copy-link" sx={{ whiteSpace: 'nowrap' }}>Copy link</Button>}
        <Typography variant="caption" color="text.secondary" aria-live="assertive" data-copy-link-status sx={{ alignSelf: 'center' }}>{linkNote}</Typography>
      </Stack>
    </Stack>
    {item && slices.length > 0 && <Box sx={{ px: 3, pb: 1.25, flex: 'none' }}>
      <Stack direction="row" justifyContent="space-between" sx={{ mb: 0.5, fontSize: '0.8125rem', color: 'var(--muted)' }}>
        <span />
        <span>{slices.filter(slice => slice.status === 'merged').length} merged{reworking ? ` · ${reworking} in rework` : ''}{slices.filter(slice => slice.status === 'queued').length ? ` · ${slices.filter(slice => slice.status === 'queued').length} queued` : ''}</span>
      </Stack>
      <Box role="img" aria-label={`${slices.filter(slice => slice.status === 'merged').length} of ${slices.length} slices merged`}
        sx={{ display: 'flex', gap: '2px', height: 6, borderRadius: 3, overflow: 'hidden', bgcolor: 'var(--surface-2)' }}>
        {[[slices.filter(slice => slice.status === 'merged').length, 'var(--ok)'], [slices.filter(slice => slice.status !== 'merged' && slice.status !== 'queued' && !slice.rework).length, 'var(--focus)'],
          [reworking, 'var(--warn)'], [slices.filter(slice => slice.status === 'queued' && !slice.rework).length, 'var(--border)']].map(([count, color]) => (count as number) > 0 &&
          <Box key={color as string} sx={{ flex: count as number, bgcolor: color as string }} />)}
      </Box>
    </Box>}
    {readError && <Alert severity="error">{readError}</Alert>}
    {item && lookup && <Details key={item.id} item={item} lookup={lookup} events={events} selection={selection} actions={actions} />}
  </Dialog>;
}

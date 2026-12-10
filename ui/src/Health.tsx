import { Box, Button, IconButton, Popover, Stack, Tooltip, Typography } from '@mui/material';
import { useEffect, useId, useRef, useState } from 'react';
import { readUnroutable, type Board, type Loop, type TeamNotifyUnroutable } from './api';
import type { Stage } from './derive';
import type { Tone } from './theme';

export const workstreamLoops = (board: Board, name: string) => (board.loops ?? []).filter(loop => !loop.workstream || loop.workstream === name);

export function stageLoops(loops: Loop[], stage: Stage): Loop[] {
  return loops.filter(entry => stage === 'Ready' && entry.kind === 'intake' ||
    (stage === 'Plan' || stage === 'Execute' || stage === 'Release') && entry.kind === 'dispatch' && entry.stage === stage.toLowerCase() ||
    stage === 'Review' && entry.kind === 'github_poll');
}

function loopDuration(value?: string) {
  const seconds = Math.max(0, Math.floor((Date.now() - Date.parse(value ?? '')) / 1000));
  const [size, unit] = seconds >= 3600 ? [3600, 'hour'] as const : seconds >= 60 ? [60, 'minute'] as const : [1, 'second'] as const;
  const count = Math.floor(seconds / size);
  return `${count} ${unit}${count === 1 ? '' : 's'}`;
}

function loopName(loop: Loop) {
  return loop.kind === 'github_poll' ? 'GitHub polling' : loop.target ? `${loop.kind} ${loop.target}` : loop.kind;
}

export function loopBinding(loop: Loop) {
  return [loop.skill && `skill ${loop.skill}`, loop.sandboxed && 'sandboxed'].filter(Boolean).join(', ');
}

function loopHealth(loop: Loop): { tone: Tone; label: string; sentence: string } {
  const binding = loopBinding(loop);
  const name = binding ? `${loopName(loop)} (${binding})` : loopName(loop);
  const error = loop.last_error ? `: ${loop.last_error}` : '';
  switch (loop.state) {
    case 'healthy': return { tone: 'ok', label: 'Healthy', sentence: `${name} ran ${loopDuration(loop.last_run_at)} ago, ${loop.summary}` };
    case 'failing': return { tone: 'danger', label: 'Failing', sentence: `${name} failing for ${loopDuration(loop.failing_since)}${error}` };
    case 'stopped': return { tone: 'warn', label: 'Stopped', sentence: `${name} stopped ${loopDuration(loop.stopped_at)} ago${error}` };
    default: return { tone: 'info', label: 'Not run yet', sentence: `${name} ${loop.running ? 'is running its first round' : 'has not run yet'}` };
  }
}

function worstLoop(loops: Loop[]) {
  return ['failing', 'stopped', 'never_run', 'healthy'].map(state => loops.find(loop => loop.state === state)).find(Boolean);
}

export function Dot({ tone }: { tone: Tone }) {
  return <Box component="span" aria-hidden="true" className="dot" data-tone={tone} sx={{ display: 'inline-block',
    width: 8, height: 8, borderRadius: '50%', mr: 1, bgcolor: `var(--${tone})`, flex: 'none' }} />;
}

export function StageHealthDot({ stage, loops }: { stage: Stage; loops: Loop[] }) {
  const matched = stageLoops(loops, stage);
  const worst = worstLoop(matched);
  return worst ? <StageHealthDetails stage={stage} details={matched.map(loopHealth)} tone={loopHealth(worst).tone} /> : null;
}

function StageHealthDetails({ stage, details, tone }: { stage: Stage; details: ReturnType<typeof loopHealth>[]; tone: Tone }) {
  const id = useId();
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const [hover, setHover] = useState(false);
  const summary = details.map(entry => `${entry.label}: ${entry.sentence}`).join(' · ');
  return <>
    <Tooltip describeChild title={summary} open={hover && !anchor} onOpen={() => setHover(true)} onClose={() => setHover(false)}>
      <IconButton size="small" aria-label={`${stage} loop health`} aria-haspopup="dialog" aria-expanded={Boolean(anchor)}
        aria-controls={anchor ? id : undefined} onClick={event => { setHover(false); setAnchor(event.currentTarget); }}
        sx={{ p: 0.5, borderRadius: '50%' }}>
        <Box component="span" aria-hidden="true" className="dot" data-tone={tone} sx={{
          display: 'block', width: 8, height: 8, borderRadius: '50%', bgcolor: `var(--${tone})`,
        }} />
      </IconButton>
    </Tooltip>
    <Popover open={Boolean(anchor)} anchorEl={anchor} onClose={() => setAnchor(null)}
      anchorOrigin={{ vertical: 'bottom', horizontal: 'left' }}
      slotProps={{ paper: { id, role: 'dialog', 'aria-labelledby': `${id}-title`, sx: {
        p: 1.5, maxWidth: 360, overflowWrap: 'anywhere', border: '1px solid var(--border)', bgcolor: 'var(--surface)',
      } } }}>
      <Typography id={`${id}-title`} variant="subtitle2" sx={{ fontSize: '0.75rem', textTransform: 'uppercase', letterSpacing: '0.06em', color: 'var(--muted)', mb: 0.75 }}>
        {stage} loop health
      </Typography>
      <Stack component="ul" spacing={0.75} sx={{ m: 0, p: 0, listStyle: 'none' }}>
        {details.map((entry, index) => <Typography component="li" variant="body2" key={index} sx={{ display: 'flex', alignItems: 'baseline' }}>
          <Dot tone={entry.tone} /><span><strong>{entry.label}</strong> · {entry.sentence}</span>
        </Typography>)}
      </Stack>
    </Popover>
  </>;
}

export function FinderHealth({ name, loops, id }: { name: string; loops: Loop[]; id?: string }) {
  const worst = worstLoop(loops);
  if (!worst) return null;
  const { tone, label } = loopHealth(worst);
  const kind = loopName({ ...worst, target: '' });
  const text = worst.state === 'healthy' ? 'Loops healthy' : worst.state === 'never_run' ? label :
    `${kind[0].toUpperCase()}${kind.slice(1)} ${label.toLowerCase()}`;
  return <Typography id={id ?? `finder-health-${name}`} variant="body2" color="text.secondary"><Dot tone={tone} />{text}</Typography>;
}

function UnroutableDetails({ preview }: { preview: TeamNotifyUnroutable }) {
  const [page, setPage] = useState(preview);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState(false);
  const controllerRef = useRef<AbortController | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    controllerRef.current = controller;
    return () => { controller.abort(); controllerRef.current = null; };
  }, []);
  async function more() {
    const controller = controllerRef.current;
    if (!page.next || loading || !controller || controller.signal.aborted) return;
    setLoading(true); setError(false);
    try {
      const result = await readUnroutable(page.next, controller.signal);
      if (!controller.signal.aborted) setPage(prev => {
        const seen = new Set(prev.prs.map(row => row.pr));
        const added = result.prs.filter(row => {
          if (seen.has(row.pr)) return false;
          seen.add(row.pr);
          return true;
        });
        return { ...result, prs: [...prev.prs, ...added] };
      });
    } catch { if (!controller.signal.aborted) setError(true); }
    finally { if (!controller.signal.aborted) setLoading(false); }
  }
  return <Box sx={{ overflowWrap: 'anywhere' }}>
    {page.prs.map(row => <Typography variant="body2" key={row.pr}>unroutable: {row.pr} ({row.head.slice(0, 7)}..{row.base.slice(0, 7)}): {row.reason}</Typography>)}
    {!page.exhausted && <Button onClick={more} disabled={loading || !page.next}>{loading ? 'Loading…' : 'Show more'}</Button>}
    {error && <Typography role="alert">Could not load unroutable PRs</Typography>}
  </Box>;
}

export function WorkstreamHealth({ board, name }: { board: Board; name: string }) {
  const loops = workstreamLoops(board, name);
  const worst = worstLoop(loops);
  const unhealthy = worst?.state === 'failing' || worst?.state === 'stopped';
  const unroutable = loops.some(loop => Boolean(loop.unroutable?.count));
  const [open, setOpen] = useState(unhealthy || unroutable);
  useEffect(() => {
    if (unhealthy || unroutable) setOpen(true);
  }, [unhealthy, unroutable]);
  if (!board.loops?.length) return null;
  if (!worst) return <Typography variant="body2" color="text.secondary">This service runs no loops for this workstream.</Typography>;
  const { tone, label } = loopHealth(worst);
  const kind = loopName({ ...worst, target: '' });
  const pillText = worst.state === 'healthy' ? `Loops healthy (${loops.length})` : worst.state === 'never_run' ? label :
    `${kind[0].toUpperCase()}${kind.slice(1)} ${label.toLowerCase()}`;
  const since = board.loops_since && new Date(board.loops_since);
  return <Box>
    <Button data-key="health:toggle" aria-expanded={open} aria-controls="workstream-health-list"
      aria-label={open ? 'Hide loop health details' : 'Show loop health details'}
      onClick={() => setOpen(!open)}
      sx={{
        minHeight: 28, py: 0.25, px: 1.25, borderRadius: '999px', fontSize: '0.75rem',
        borderColor: unhealthy ? `var(--${tone})` : 'var(--border)',
        bgcolor: 'var(--surface)',
      }}>
      <Dot tone={tone} />{pillText} {open ? '▾' : '▸'}
    </Button>
    {open && <Box id="workstream-health-list" className="loop-health" mt={1.25} p={1.5} sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-m)', bgcolor: 'var(--surface)' }}>
      <Stack component="ul" aria-label="Loop health" spacing={0.5} sx={{ listStyle: 'none', m: 0, p: 0 }}>
        {loops.map((loop, index) => {
          const entry = loopHealth(loop);
          return <Box component="li" key={index}><Typography variant="body2"><Dot tone={entry.tone} /><strong>{entry.label}</strong> · {entry.sentence}</Typography>
            {loop.unroutable && Boolean(loop.unroutable.count) && <UnroutableDetails key={name + JSON.stringify(loop.unroutable)} preview={loop.unroutable} />}</Box>;
        })}
      </Stack>
      {since && <Typography variant="caption" color="text.secondary" display="block" mt={0.75}>
        Loop health since {since.toLocaleString()}, when this service started.
      </Typography>}
    </Box>}
  </Box>;
}

const staticEmptyStage = {
  Ready: 'Nothing Ready. Items arrive from backlog sync or intake.',
  Plan: 'Nothing in Plan. metronome plan start pulls the top Ready item.',
  Execute: 'No slices running. Runners claim approved slices with metronome next or metronome run.',
  Review: 'Nothing in review. Slices enter Review after submission; green checks make the PR ready for review.',
  Release: 'Nothing releasing. Eligible items reserve a slot when all their PRs are approved and can be claimed when those PRs merge.',
};

export function emptyStage(stage: Stage, loops: Loop[]) {
  const loop = loops.find(entry => stage === 'Ready' && entry.kind === 'intake' ||
    (stage === 'Plan' || stage === 'Execute' || stage === 'Release') && entry.kind === 'dispatch' && entry.stage === stage.toLowerCase() ||
    stage === 'Review' && entry.kind === 'github_poll' && ['failing', 'stopped'].includes(entry.state));
  if (!loop) return staticEmptyStage[stage];
  const name = loopName(loop);
  if (loop.state === 'failing') {
    return `${stage} is empty because ${name} has been failing for ${loopDuration(loop.failing_since)}${loop.last_error ? `: ${loop.last_error}` : '.'}`;
  }
  const { sentence } = loopHealth(loop);
  if (loop.state === 'stopped') return `${stage} is empty because ${sentence}`;
  if (loop.state === 'healthy') {
    const join = loop.kind === 'dispatch' ? '; ' : ' and ';
    return `${stage} is empty: ${name} last ran ${loopDuration(loop.last_run_at)} ago${join}${loop.summary}.`;
  }
  return `${stage} is empty: ${sentence}.`;
}

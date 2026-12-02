import { Box, Stack, Typography } from '@mui/material';
import type { Board, Loop } from './api';
import type { Stage } from './derive';
import type { Tone } from './theme';

export const workstreamLoops = (board: Board, name: string) => (board.loops ?? []).filter(loop => !loop.workstream || loop.workstream === name);

function loopDuration(value?: string) {
  const seconds = Math.max(0, Math.floor((Date.now() - Date.parse(value ?? '')) / 1000));
  const [size, unit] = seconds >= 3600 ? [3600, 'hour'] as const : seconds >= 60 ? [60, 'minute'] as const : [1, 'second'] as const;
  const count = Math.floor(seconds / size);
  return `${count} ${unit}${count === 1 ? '' : 's'}`;
}

function loopName(loop: Loop) {
  return loop.kind === 'github_poll' ? 'GitHub polling' : loop.target ? `${loop.kind} ${loop.target}` : loop.kind;
}

function loopHealth(loop: Loop): { tone: Tone; label: string; sentence: string } {
  const name = loopName(loop);
  const error = loop.last_error ? `: ${loop.last_error}` : '';
  switch (loop.state) {
    case 'healthy': return { tone: 'ok', label: 'Healthy', sentence: `${name} ran ${loopDuration(loop.last_run_at)} ago, ${loop.summary}` };
    case 'failing': return { tone: 'danger', label: 'Failing', sentence: `${name} failing for ${loopDuration(loop.failing_since)}${error}` };
    case 'stopped': return { tone: 'warn', label: 'Stopped', sentence: `${name} stopped ${loopDuration(loop.stopped_at)} ago${error}` };
    default: return { tone: 'info', label: 'Not run yet', sentence: `${name} ${loop.running ? 'is running its first round' : 'has not run yet'}` };
  }
}

export function Dot({ tone }: { tone: Tone }) {
  return <Box component="span" aria-hidden="true" className="dot" data-tone={tone} sx={{ display: 'inline-block',
    width: 8, height: 8, borderRadius: '50%', mr: 1, bgcolor: `var(--${tone})` }} />;
}

export function FinderHealth({ name, loops }: { name: string; loops: Loop[] }) {
  const worst = ['failing', 'stopped', 'never_run', 'healthy'].map(state => loops.find(loop => loop.state === state)).find(Boolean);
  if (!worst) return null;
  const { tone, label } = loopHealth(worst);
  const kind = loopName({ ...worst, target: '' });
  const text = worst.state === 'healthy' ? 'Loops healthy' : worst.state === 'never_run' ? label :
    `${kind[0].toUpperCase()}${kind.slice(1)} ${label.toLowerCase()}`;
  return <Typography id={`finder-health-${name}`} variant="body2" color="text.secondary"><Dot tone={tone} />{text}</Typography>;
}

export function WorkstreamHealth({ board, name }: { board: Board; name: string }) {
  if (!board.loops?.length) return null;
  const loops = workstreamLoops(board, name);
  if (!loops.length) return <Typography color="text.secondary">This service runs no loops for this workstream.</Typography>;
  const since = board.loops_since && new Date(board.loops_since);
  return <>
    <Stack component="ul" className="loop-health" aria-label="Loop health" sx={{ listStyle: 'none', pl: 0 }}>
      {loops.map((loop, index) => {
        const { tone, label, sentence } = loopHealth(loop);
        return <Typography component="li" key={index}><Dot tone={tone} /><strong>{label}</strong> · {sentence}</Typography>;
      })}
    </Stack>
    {since && <Typography color="text.secondary">Loop health since {since.toLocaleString()}, when this service started.</Typography>}
  </>;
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
    (stage === 'Plan' || stage === 'Execute') && entry.kind === 'dispatch' && entry.stage === stage.toLowerCase() ||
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

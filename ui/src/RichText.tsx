import { Box, Typography } from '@mui/material';
import type { ReactNode } from 'react';

function inline(text: string): ReactNode[] {
  const parts: ReactNode[] = [];
  const pattern = /(\*\*[^*]+\*\*|`[^`]+`)/g;
  let last = 0;
  let key = 0;
  for (const match of text.matchAll(pattern)) {
    const index = match.index ?? 0;
    if (index > last) parts.push(text.slice(last, index));
    const token = match[0];
    parts.push(token.startsWith('**') ?
      <strong key={key++}>{token.slice(2, -2)}</strong> :
      <code key={key++} style={{ background: 'var(--surface-2)', borderRadius: 4, padding: '0 4px' }}>{token.slice(1, -1)}</code>);
    last = index + token.length;
  }
  if (last < text.length) parts.push(text.slice(last));
  return parts;
}

export function InlineText({ text }: { text: string }) {
  return <>{inline(text)}</>;
}

type Block = { kind: 'p'; text: string } | { kind: 'ul' | 'ol'; items: { depth: number; text: string }[] };

function blocks(source: string): Block[] {
  const out: Block[] = [];
  for (const raw of source.replace(/\r\n/g, '\n').split('\n')) {
    const line = raw.trimEnd();
    if (!line.trim()) { out.push({ kind: 'p', text: '' }); continue; }
    const bullet = /^(\s*)[-*]\s+(.*)$/.exec(line);
    const numbered = /^(\s*)\d+[.)]\s+(.*)$/.exec(line);
    const match = bullet ?? numbered;
    if (match) {
      const kind = bullet ? 'ul' : 'ol';
      const last = out.at(-1);
      const depth = Math.floor(match[1].length / 2);
      if (last && last.kind === kind) last.items.push({ depth, text: match[2] });
      else out.push({ kind, items: [{ depth, text: match[2] }] });
      continue;
    }
    const last = out.at(-1);
    if (last && last.kind === 'p' && last.text) last.text += ' ' + line.trim();
    else out.push({ kind: 'p', text: line.trim() });
  }
  return out.filter(block => block.kind !== 'p' || block.text);
}

export function RichText({ text, dense }: { text: string; dense?: boolean }) {
  return <Box sx={{ display: 'flex', flexDirection: 'column', gap: dense ? 0.75 : 1, lineHeight: 1.6, fontSize: '0.9375rem' }}>
    {blocks(text).map((block, index) => block.kind === 'p' ?
      <Typography key={index} sx={{ lineHeight: 'inherit', fontSize: 'inherit' }}>{inline(block.text)}</Typography> :
      <Box key={index} component={block.kind} sx={{ m: 0, pl: 2.75, display: 'flex', flexDirection: 'column', gap: 0.5 }}>
        {block.items.map((entry, position) => <li key={position} style={{ marginLeft: entry.depth * 18 }}>{inline(entry.text)}</li>)}
      </Box>)}
  </Box>;
}

import type { Ask, Item, Slice } from './api';
import { active } from './derive';

export function criteriaAskRevisions(ask: Ask) {
  return `raised revision ${ask.criteria_revision ?? 0} · current revision ${ask.current_criteria_revision ?? 0}`;
}

export function criteriaAskText(ask: Ask) {
  return `Merge ask out of date · ${criteriaAskRevisions(ask)}`;
}

export function criteriaBodyRevision(slice: Slice) {
  const history = slice.criteria_history ?? [];
  const revision = slice.criteria_revision ?? 0;
  // Missing provenance must not make an unsynced owner edit look clean.
  if (revision > 0 && history.at(-1)?.revision !== revision) return revision;
  let required = 0;
  for (const change of history) {
    // Match the generation boundary used when the engine first observes a PR.
    required = change.origin === 'criteria_revised' ? change.revision : 0;
  }
  return required;
}

export function criteriaSyncPending(item: Item, slice: Slice) {
  return !!slice.pr && active(item) && !['merged', 'dropped'].includes(slice.status) &&
    (!!slice.pending_criteria_sync?.length || (slice.criteria_pr_body_synced_rev ?? 0) < criteriaBodyRevision(slice));
}

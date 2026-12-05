// A repository's merge policy and schedules that the repository keeps in
// .factory/ are git-managed: an edit made here becomes a pull request that
// changes only that setting, and applies once it is merged.

import { h, externalLink } from '../dom.js';
import { banner } from './states.js';
import { toast } from './toast.js';

const prLink = (pr) => externalLink(pr.url, `#${pr.number}`);

/**
 * Shows the pull request an edit opened or updated, with the server's
 * notes. Returns false when the answer has none: a revision was written.
 */
export function proposalToast(answer) {
  const pr = answer?.pull_request;
  if (!pr) return false;
  toast(h('span', null, 'Pull request ', prLink(pr), answer.updated ? ' updated.' : ' opened.',
    (answer.notes || []).map((n) => [' ', n])));
  return true;
}

/**
 * The banner above the form of a git-managed setting. file is
 * factory.yaml or schedules.yaml; pending is kōjō's open pull request on
 * it ({number, url}), if any.
 */
export function gitBanner(file, pending) {
  if (pending) {
    return banner('', `Pull request #${pending.number} is open`,
      h('p', null, prLink(pending), ' changes this setting. The form starts from it; saving adds a commit to it.'));
  }
  return banner('', `Kept in .factory/${file}`,
    h('p', null, 'Saving opens a pull request that changes only what you changed. It applies once the pull request is merged.'));
}

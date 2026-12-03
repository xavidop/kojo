import { h } from '../dom.js';
import { page } from '../components/bits.js';
import { emptyState } from '../components/states.js';

export default function notFound() {
  return page({ title: 'Page not found' },
    emptyState('There is nothing at this address', 'The link may be old, or the address was mistyped.',
      h('a', { class: 'btn', href: '/' }, 'Go to the overview')));
}

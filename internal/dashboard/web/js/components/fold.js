// What the replay's "Expand all" and "Collapse all" do to its state. Kept
// apart from the DOM so it can be run on its own.
//
// The state holds two sets of step IDs: `collapsed` (steps whose inner steps
// are folded away) and `open` (steps whose input and output are shown).

// Above this many steps shown, Expand all unfolds the trace and leaves the
// details as they are: that many open panels make the page slow to draw.
export const OPEN_ALL_LIMIT = 250;

/**
 * Expand all: nothing stays folded, and every step in `shown` has its
 * input and output open. `shown` is the IDs of the steps on screen once
 * nothing is folded: every step, or with a filter on the steps that match.
 */
export function expandAll(state, shown) {
  state.collapsed.clear();
  if (shown.length > OPEN_ALL_LIMIT) return;
  for (const id of shown) state.open.add(id);
}

/**
 * Collapse all: every step in `parents` (the steps with steps inside) is
 * folded, and no step's input and output stay open.
 */
export function collapseAll(state, parents) {
  state.collapsed = new Set(parents);
  state.open.clear();
}

// A line diff by longest common subsequence. Skill files and config objects
// are small, so the quadratic table is fine; past a size limit the diff
// degrades to "everything removed, everything added" instead of freezing
// the tab.

const MAX_CELLS = 4_000_000;

/**
 * Returns [{type: 'eq'|'add'|'del', text, a, b}] where a and b are 1-based
 * line numbers on each side (undefined on the side a line is missing from).
 */
export function diffLines(aText, bText) {
  const a = splitLines(aText);
  const b = splitLines(bText);
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let endA = a.length;
  let endB = b.length;
  while (endA > start && endB > start && a[endA - 1] === b[endB - 1]) { endA--; endB--; }

  const ops = [];
  for (let i = 0; i < start; i++) ops.push({ type: 'eq', text: a[i], a: i + 1, b: i + 1 });

  const n = endA - start;
  const m = endB - start;
  if (n * m > MAX_CELLS) {
    for (let i = start; i < endA; i++) ops.push({ type: 'del', text: a[i], a: i + 1 });
    for (let j = start; j < endB; j++) ops.push({ type: 'add', text: b[j], b: j + 1 });
  } else {
    // lcs[i][j] = length of the LCS of a[start+i..endA) and b[start+j..endB)
    const w = m + 1;
    const lcs = new Uint32Array((n + 1) * w);
    for (let i = n - 1; i >= 0; i--) {
      for (let j = m - 1; j >= 0; j--) {
        lcs[i * w + j] = a[start + i] === b[start + j]
          ? lcs[(i + 1) * w + j + 1] + 1
          : Math.max(lcs[(i + 1) * w + j], lcs[i * w + j + 1]);
      }
    }
    let i = 0;
    let j = 0;
    while (i < n || j < m) {
      if (i < n && j < m && a[start + i] === b[start + j]) {
        ops.push({ type: 'eq', text: a[start + i], a: start + i + 1, b: start + j + 1 });
        i++; j++;
      } else if (i < n && (j === m || lcs[(i + 1) * w + j] >= lcs[i * w + j + 1])) {
        ops.push({ type: 'del', text: a[start + i], a: start + i + 1 });
        i++;
      } else {
        ops.push({ type: 'add', text: b[start + j], b: start + j + 1 });
        j++;
      }
    }
  }
  for (let k = 0; endA + k < a.length; k++) {
    ops.push({ type: 'eq', text: a[endA + k], a: endA + k + 1, b: endB + k + 1 });
  }
  return ops;
}

function splitLines(text) {
  if (text == null || text === '') return [];
  const lines = String(text).replace(/\r\n?/g, '\n').split('\n');
  if (lines[lines.length - 1] === '') lines.pop(); // a trailing newline is not an extra line
  return lines;
}

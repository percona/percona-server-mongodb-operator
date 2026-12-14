// Line comments for the AI review (.github/workflows/ai-review.yml).
// GitHub rejects a whole review when one comment points at a line outside the
// diff, and the comments come from the model, so every one is checked here.

// Head-version line numbers that a review comment can point at, per file:
// the added and context lines of each hunk.
function commentableLines(files) {
  const result = new Map();
  for (const file of files) {
    if (!file.patch) continue;
    const lines = new Set();
    let line = 0;
    for (const text of file.patch.split('\n')) {
      const hunk = text.match(/^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
      if (hunk) {
        line = Number(hunk[1]);
      } else if (text.startsWith('+') || text.startsWith(' ')) {
        lines.add(line);
        line++;
      }
    }
    result.set(file.filename, lines);
  }
  return result;
}

// Keeps the comments that point at a commentable line, up to maxComments,
// and shortens long bodies. A cut that would leave a code block open moves to
// the start of that block; a comment with nothing left is dropped. Only path,
// line, side and body reach the reviews API.
function selectComments(raw, lines, { maxComments = 15, maxBody = 3000 } = {}) {
  const items = Array.isArray(raw) ? raw : [];
  const comments = [];
  for (const c of items) {
    if (comments.length >= maxComments) break;
    if (!c || typeof c.path !== 'string' || !Number.isInteger(c.line) || typeof c.body !== 'string') continue;
    if (!lines.get(c.path)?.has(c.line)) continue;
    let body = c.body;
    if (body.length > maxBody) {
      let head = body.slice(0, maxBody - 20);
      if ((head.match(/```/g) || []).length % 2 === 1) head = head.slice(0, head.lastIndexOf('```'));
      if (head.trim() === '') continue;
      body = `${head.trimEnd()}\n\n(shortened)`;
    }
    comments.push({ path: c.path, line: c.line, side: 'RIGHT', body });
  }
  return { comments, dropped: items.length - comments.length };
}

module.exports = { commentableLines, selectComments };

// Run: node --test .github/scripts/
const test = require('node:test');
const assert = require('node:assert/strict');
const { commentableLines, selectComments, fitReviewBody, docsLabelAction } = require('./ai-review-inline.cjs');

const patch = [
  '@@ -10,4 +10,5 @@ func HasActiveJobs(',
  ' \trstrs := &api.PerconaServerMongoDBRestoreList{}',
  '-\terr := cl.List(ctx,',
  '+\terr := cl.List(context.Background(),',
  '+\t\trstrs,',
  ' \t\t&client.ListOptions{',
  '\\ No newline at end of file',
  '@@ -40,2 +41,2 @@',
  ' a',
  '+b',
].join('\n');

test('commentableLines keeps added and context lines of the head version', () => {
  const lines = commentableLines([{ filename: 'pkg/a.go', patch }]);
  assert.deepEqual([...lines.get('pkg/a.go')].sort((x, y) => x - y), [10, 11, 12, 13, 41, 42]);
});

test('commentableLines reads hunk headers without a line count', () => {
  const lines = commentableLines([{ filename: 'new.txt', patch: '@@ -0,0 +1 @@\n+only line' }]);
  assert.deepEqual([...lines.get('new.txt')], [1]);
});

test('commentableLines reads a hunk header without a count on the old side', () => {
  const lines = commentableLines([{ filename: 'a.txt', patch: '@@ -1 +1,2 @@\n line\n+added' }]);
  assert.deepEqual([...lines.get('a.txt')], [1, 2]);
});

test('commentableLines skips files without a patch', () => {
  const lines = commentableLines([{ filename: 'img.png' }]);
  assert.equal(lines.has('img.png'), false);
});

test('selectComments keeps comments on diff lines and drops the rest', () => {
  const lines = commentableLines([{ filename: 'pkg/a.go', patch }]);
  const { comments, dropped } = selectComments([
    { path: 'pkg/a.go', line: 11, body: 'Major: use ctx' },
    { path: 'pkg/a.go', line: 30, body: 'not in the diff' },
    { path: 'pkg/b.go', line: 1, body: 'file not in the PR' },
    { path: 'pkg/a.go', line: '11', body: 'line is a string' },
    { path: 'pkg/a.go', line: 12 },
  ], lines);
  assert.deepEqual(comments, [{ path: 'pkg/a.go', line: 11, side: 'RIGHT', body: 'Major: use ctx' }]);
  assert.equal(dropped, 4);
});

test('selectComments caps the count and the body length', () => {
  const lines = commentableLines([{ filename: 'pkg/a.go', patch }]);
  const many = Array.from({ length: 20 }, () => ({ path: 'pkg/a.go', line: 10, body: 'x'.repeat(5000) }));
  const { comments, dropped } = selectComments(many, lines, { maxComments: 15, maxBody: 3000 });
  assert.equal(comments.length, 15);
  assert.equal(dropped, 5);
  assert.ok(comments[0].body.length <= 3000);
});

test('selectComments keeps the suggestion block of a body under the limit', () => {
  const body = '**Minor: use ctx**\n```suggestion\n\terr := cl.List(ctx,\n```';
  const lines = new Map([['pkg/a.go', new Set([10])]]);
  const { comments } = selectComments([{ path: 'pkg/a.go', line: 10, body }], lines);
  assert.equal(comments[0].body, body);
});

test('selectComments passes only path, line, side and body to the API', () => {
  const lines = new Map([['pkg/a.go', new Set([10])]]);
  const { comments } = selectComments([{ path: 'pkg/a.go', line: 10, body: 'b', start_line: 2, side: 'LEFT' }], lines);
  assert.deepEqual(comments, [{ path: 'pkg/a.go', line: 10, side: 'RIGHT', body: 'b' }]);
});

test('selectComments cuts a shortened body before any code block', () => {
  const lines = new Map([['pkg/a.go', new Set([10])]]);
  const body = `${'x'.repeat(100)}\n\`\`\`go\n${'y'.repeat(200)}\n\`\`\``;
  const { comments } = selectComments([{ path: 'pkg/a.go', line: 10, body }], lines, { maxBody: 150 });
  assert.ok(!comments[0].body.includes('```'));
});

test('selectComments keeps a closed code block before the cut', () => {
  const lines = new Map([['pkg/a.go', new Set([10])]]);
  const body = `**Minor**\n\`\`\`go\nx := 1\n\`\`\`\n${'z'.repeat(400)}`;
  const { comments } = selectComments([{ path: 'pkg/a.go', line: 10, body }], lines, { maxBody: 150 });
  assert.ok(comments[0].body.includes('x := 1'));
  assert.equal((comments[0].body.match(/```/g) || []).length, 2);
});

test('selectComments drops a shortened comment with nothing left', () => {
  const lines = new Map([['pkg/a.go', new Set([10])]]);
  const body = `\`\`\`go\n${'y'.repeat(400)}\n\`\`\``;
  const { comments, dropped } = selectComments([{ path: 'pkg/a.go', line: 10, body }], lines, { maxBody: 150 });
  assert.equal(comments.length, 0);
  assert.equal(dropped, 1);
});

test('selectComments drops the suggestion block of a shortened body', () => {
  const lines = commentableLines([{ filename: 'pkg/a.go', patch }]);
  const body = `${'x'.repeat(100)}\n\`\`\`suggestion\n${'y'.repeat(200)}\n\`\`\``;
  const { comments } = selectComments([{ path: 'pkg/a.go', line: 10, body }], lines, { maxBody: 150 });
  assert.ok(!comments[0].body.includes('suggestion'));
  assert.ok(comments[0].body.endsWith('(shortened)'));
});

test('selectComments accepts something other than an array as no comments', () => {
  const { comments, dropped } = selectComments({ path: 'x' }, new Map());
  assert.deepEqual(comments, []);
  assert.equal(dropped, 0);
});

test('fitReviewBody keeps a summary that fits as it is', () => {
  assert.equal(fitReviewBody('H\n', 'summary', '\nF', 'https://run'), 'H\nsummary\nF');
});

test('fitReviewBody cuts a long summary, links the run and stays under the limit', () => {
  const body = fitReviewBody('H\n', 'x'.repeat(500), '\nF', 'https://run', 200);
  assert.ok(body.length <= 200);
  assert.ok(body.startsWith('H\n'));
  assert.ok(body.endsWith('\nF'));
  assert.ok(body.includes('[run](https://run)'));
});

test('docsLabelAction adds the label when the review found missing docs', () => {
  assert.equal(docsLabelAction('needs-docs\n'), 'add');
});

test('docsLabelAction removes the label after a review with docs in order', () => {
  assert.equal(docsLabelAction('ok'), 'remove');
});

test('docsLabelAction leaves the label alone without a clear answer', () => {
  for (const signal of [null, undefined, '', 'maybe', 'needs-docs ok']) {
    assert.equal(docsLabelAction(signal), 'keep', String(signal));
  }
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';

// index.js loads every file into one process, and the first tests run while
// later files still load. A global that a file sets as it loads then changes
// under a running test, or is put back by one before the file's own tests run.
test('no test file sets a global while it loads', () => {
  const here = new URL('./', import.meta.url);
  const files = readdirSync(here).filter(name => name.endsWith('.mjs'));
  assert.ok(files.length > 50);
  const found = files.flatMap(name => readFileSync(new URL(name, here), 'utf8').split('\n')
    .flatMap((line, i) => /^(?:global(?:This)?[.[][^=]*=[^=]|Object\.(?:assign|definePropert(?:y|ies))\(global(?:This)?\b)/.test(line) ? [`${name}:${i + 1}: ${line}`] : []));
  assert.deepEqual(found, [], 'set it inside the test and restore it there');
});

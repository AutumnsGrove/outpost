import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { shellConformance } from '@autumnsgrove/shell/conformance';

import { CACHE_PREFIX, policy } from './shell';

// The house rule (homelab docs/project-start.md §2.16, outpost issue #74): the shell is precached and served
// cache-first, and data is never cached. The policy and the worker live in the house package
// (`@autumnsgrove/shell`), and its conformance kit is that rule as cases run against Outpost's own policy.
// What is Outpost's alone stays pinned here: the data paths, and the kit 2 wiring that hands the build lists
// and the shell digest to the factory.

const worker = readFileSync(join(import.meta.dirname, '../service-worker/index.ts'), 'utf8');
const viteConfig = readFileSync(join(import.meta.dirname, '../../vite.config.ts'), 'utf8');

describe('the shell cache', () => {
	for (const { name, fn } of shellConformance(policy)) it(name, fn);

	it('names the API and the health probe as Outpost data', () => {
		// The literal, not just policy.cachePrefix === CACHE_PREFIX: changing the prefix orphans the caches
		// the previous build left behind.
		expect(CACHE_PREFIX).toBe('outpost-shell-');
		expect(policy.cachePrefix).toBe(CACHE_PREFIX);
		expect([...policy.dataPaths].sort()).toEqual(['/api', '/healthz']);
	});
});

describe('the worker wiring', () => {
	it('hands the kit 2 build lists and the digest to the house factory, and writes no cache of its own', () => {
		expect(worker).toMatch(/\$service-worker/);
		expect(worker).toMatch(/shellWorker\(\{/);
		expect(worker).not.toMatch(/\.put\(/);
	});

	it('keys the cache by the house digest of the build sources', () => {
		// Without the content digest a release that only touches the shell ships a byte-identical worker, and
		// a source-only release would leave _app/version.json reporting the old app version.
		expect(viteConfig).toMatch(/buildRevision\(webRoot\)/);
		expect(viteConfig).toMatch(/version: \{\s*name: buildRevision\(webRoot\)\s*\}/);
	});
});

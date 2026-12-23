// Outpost's half of the shell cache rule (homelab docs/project-start.md §2.16, outpost issue #74): its cache
// prefix and the paths that are always data. Everything else — the precache list, the fetch decision, the
// build key, the worker itself — is the house package, `@autumnsgrove/shell`, and `shell.test.ts` runs that
// package's conformance kit against this policy, so every app is held to the same cases.
//
// The data paths are Outpost's own: the API (status, overview, pack, console, players and the event stream)
// and the health probe. The shell is the app's own build and the only thing that is cached.
//
// The conformance kit is deliberately NOT imported here: the worker entry imports this file, and the kit is
// test code — importing it here would ship it inside service-worker.js.

import type { Policy } from '@autumnsgrove/shell';

/** Every cache Outpost owns starts with this, so activation drops only its own old versions. */
export const CACHE_PREFIX = 'outpost-shell-';

export const policy: Policy = {
	cachePrefix: CACHE_PREFIX,
	dataPaths: ['/api', '/healthz']
};

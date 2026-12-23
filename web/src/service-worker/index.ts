/// <reference no-default-lib="true" />
/// <reference lib="esnext" />
/// <reference lib="webworker" />

// The shell-caching worker (homelab rule 2.16, outpost issue #74). All of it is the house package: the
// precache list, the cache-first fetch decision, the kept previous build, the cache reads that pass
// `ignoreVary` and the install/activate/fetch wiring live in `@autumnsgrove/shell`. What stays here is the
// one thing that is Outpost's own — the kit 2 import that hands over this build's file lists and its digest
// (vite.config.ts makes `version` the content digest of the build's sources, so a release turns the cache
// over and `_app/version.json` moves).

import { shellWorker } from '@autumnsgrove/shell';
import { build, files, version } from '$service-worker';
import { policy } from '../lib/shell';

shellWorker({ ...policy, version, immutable: build, assets: files });

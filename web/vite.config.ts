import { fileURLToPath } from 'node:url';

import adapter from '@sveltejs/adapter-static';
import { sveltekit } from '@sveltejs/kit/vite';
import { defineConfig } from 'vite';
import { buildRevision } from '@autumnsgrove/shell/node';

const webRoot = fileURLToPath(new URL('.', import.meta.url));

// The client's cache-invalidation token, and the reason this build is reproducible.
//
// SvelteKit defaults `version.name` to `Date.now()`, and the value is inlined
// into the client bundle: every build would mint new chunk names, so two
// `make web` runs on one commit would differ and "is the build in sync with the
// source?" could only be answered by eye.
//
// The token is the house digest (`buildRevision` from @autumnsgrove/shell/node):
// every file under `src/` and `static/` plus the config, tsconfig and lockfile
// at the app root. Not too narrow (a dependency bump, a new static file or a
// source-only change moves it, so an open tab notices a deploy and reloads
// instead of importing a chunk the deploy deleted) and not too wide (a Go file
// that happens to live in `web/`, such as `embed.go`, is not part of the app's
// build and does not move it).

export default defineConfig({
	plugins: [
		sveltekit({
			compilerOptions: {
				runes: ({ filename }) =>
					filename.split(/[/\\]/).includes('node_modules') ? undefined : true
			},
			version: { name: buildRevision(webRoot) },
			// Static SPA: plain HTML/CSS/JS, no Node at runtime. The Go binary
			// embeds `build/` with go:embed and serves it, so the Le Potato needs
			// no toolchain — `git pull && go build` is the whole deploy.
			adapter: adapter({
				pages: 'build',
				assets: 'build',
				fallback: 'index.html',
				precompress: false,
				strict: true
			})
		})
	],
	server: {
		// `pnpm dev` proxies API calls to the daemon on :8896 so the page gets hot
		// reload while talking to real state.
		proxy: {
			'/api': 'http://localhost:8896'
		}
	}
});

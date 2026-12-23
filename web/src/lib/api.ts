export type ServerState =
	| 'OFFLINE'
	| 'PROVISIONING'
	| 'RUNNING'
	| 'IDLE'
	| 'TERMINATING'
	| 'ERROR';

/** /api/status — a contract with Meridian's tile; new data goes in Overview. */
export interface Status {
	state: ServerState;
	region: string;
	serverType: string;
	serverId: string;
	serverIp: string;
	hostname: string;
	players: number;
	uptimeSeconds: number;
	idleSeconds: number;
	ttlSeconds: number;
	startedAt: string;
	hourlyRate: number;
	sessionCost: number;
	totalHours: number;
	totalCost: number;
	lastError: string;
	dnsName: string;
	idleGraceSeconds: number;
	idleLimitSeconds: number;
	formToken: string;
}

export interface Health {
	rconFailures: number;
	rconFailureLimit: number;
	everRunning: boolean;
	provisionTimeoutSeconds: number;
	lastDns: string;
}

export interface Event {
	id: number;
	at: string;
	kind: string;
	message: string;
}

export interface Session {
	id: number;
	startedAt: string;
	endedAt: string;
	durationSeconds: number;
	cost: number;
	maxPlayers: number;
	region: string;
	serverType: string;
}

export interface Backup {
	id: number;
	at: string;
	sizeBytes: number;
	kind: string;
}

export interface Dns {
	name: string;
	pointsAt: string;
	serverIp: string;
	state: 'ok' | 'pending' | 'idle' | 'unset';
}

export interface Players {
	online: string[];
	roster: boolean;
	whitelist: string[];
	ops: string[];
	rosterError?: string;
}

/** One rentable size, priced the way the picker shows it. */
export interface Plan {
	type: string;
	vcpu: number;
	ramGb: number;
	/** EUR per hour, list price including the IPv4 a server needs. */
	hourlyRate: number;
	arm: boolean;
	/** Enough RAM for the active pack. */
	fits: boolean;
	/** False for a configured plan this build cannot price. */
	known: boolean;
}

/** A planned start: when to rent, and how long the session is then held up. */
export interface Schedule {
	/** The instant to rent, as an absolute RFC3339 timestamp. */
	at: string;
	/** The hold that rides along with the start; 0 is the usual idle clock. */
	holdSeconds: number;
	/** The longest hold a plan may carry, from `server.max_extend`. */
	capSeconds: number;
}

/** This session's hold: what the hero's keep-it-up control shows and may ask for. */
export interface Extend {
	/** The hold, in seconds. Zero means the configured idle clock. */
	seconds: number;
	/** The most the stepper is allowed to offer, from `server.max_extend`. */
	capSeconds: number;
	/** When the extended empty period ends; empty until the clock is running. */
	until: string;
}

export interface Overview {
	status: Status;
	extend: Extend;
	/** The pending planned start, absent when there is none. */
	schedule?: Schedule;
	health: Health;
	events: Event[];
	sessions: Session[];
	totals: { hours: number; cost: number; sessions: number };
	backups: Backup[];
	/** Each profile's pack and world size, for the sidebar's world list; absent
	 *  when the daemon has no R2 credentials. */
	profiles?: PackProfile[];
	dns: Dns;
	players: Players;
	build: { commit: string; built: string; modified: boolean };
	/** Whether a host update watcher is installed, so the button means something. */
	canUpdate: boolean;
	/** What the watcher last said. Absent when there is no watcher. */
	update?: UpdateStatus;
	/** What Start can rent, smallest first, and the plan it opens on. */
	plans: Plan[];
	selectedType: string;
	/** What the active pack asks for; 0 when it has no manifest figure. */
	packMemoryGb: number;
}

/** The update mailbox between the daemon and the host watcher (updatesignal). */
export interface UpdateStatus {
	configured: boolean;
	dir?: string;
	available?: {
		current: string;
		latest: string;
		latestDigest: string;
		checkedAt: string;
		updateAvailable: boolean;
	};
	result?: {
		status: 'ok' | 'failed' | 'skipped';
		detail: string;
		target?: string;
		finishedAt?: string;
	};
	heartbeat?: string;
}

/** A pack as R2 records it: what was installed, and what it needs to run. */
export interface PackMeta {
	source: string;
	slug: string;
	name: string;
	versionId: string;
	versionNumber: string;
	mc: string;
	loader: string;
	loaderVersion: string;
	fileCount: number;
	memoryGB: number;
	fetchedAt: string;
}

export interface PackFile {
	path: string;
	size: number;
	source: 'pack' | 'override';
}

export interface PackJobResult {
	pack: PackMeta;
	profile: string;
	mods: PackFile[];
	files: number;
	bytes: number;
	clientOnly?: string[];
	warnings?: string[];
	worldPack?: PackMeta;
}

/**
 * A preview or install in flight. `phase` moves through archive → files → upload
 * → done, and `done`/`total` are the counters for that phase.
 */
export interface PackJob {
	kind: 'preview' | 'install';
	phase: string;
	source: string;
	profile: string;
	done: number;
	total: number;
	error?: string;
	startedAt: string;
	endedAt?: string;
	result?: PackJobResult;
}

export interface PackUpload {
	/** Where the daemon stored it. Feed this to packPreview as the source. */
	source: string;
	/** The profile it will install into. Feed this to packPreview too. */
	profile: string;
	bytes: number;
}

/** One published version of a pack, as the picker shows it. */
export interface PackVersion {
	id: string;
	number: string;
	name: string;
	type: 'release' | 'beta' | 'alpha';
	gameVersions: string[];
	loaders: string[];
	publishedAt: string;
	size: number;
	/** This server can run it: a Fabric build for the Minecraft version we boot. */
	bootable: boolean;
	/** The version the profile already holds. */
	installed: boolean;
	reason?: string;
}

export interface PackVersions {
	slug: string;
	name: string;
	profile: string;
	installed?: string;
	choices: PackVersion[];
	total: number;
	/** Versions the list leaves out (all runnable ones are always included). */
	skipped: number;
	/** Newest runnable version that is not the installed one. */
	newer?: string;
}

export interface PackProfile {
	id: string;
	active: boolean;
	pack?: PackMeta;
	mods: number;
	bytes: number;
	hasWorld: boolean;
	/** How big the saved world is, so the page can say what it is deleting. */
	worldBytes?: number;
	worldPack?: PackMeta;
}

export interface PackOverview {
	active: string;
	profiles: PackProfile[];
	job?: PackJob;
	editable: boolean;
	state: ServerState;
	/** The version `Install Vanilla` writes when none is chosen. */
	supportedMc: string;
	/** Every Minecraft version this image boots, so the vanilla select is the table. */
	minecrafts: MinecraftRow[];
	/** The profile `Install Vanilla` writes into; its version is the select's default. */
	vanillaProfile: string;
	detail?: string;
}

/** One version the vanilla picker offers: the Java it needs, and whether a real rent
 * has booted it. The offers are a shortlist — `--mc` accepts anything in a range. */
export interface MinecraftRow {
	mc: string;
	java: number;
	booted: boolean;
}

export type ActionKind = 'start' | 'stop' | 'update' | 'extend' | 'schedule' | 'unschedule';
export type PlayerAction = 'add' | 'remove' | 'op' | 'deop';

async function json<T>(res: Response): Promise<T> {
	if (!res.ok) {
		let message = `${res.status} ${res.statusText}`;
		try {
			const body = await res.json();
			if (body?.error) message = body.error;
		} catch {
			/* not JSON, keep the status line */
		}
		throw new Error(message);
	}
	return (await res.json()) as T;
}

function post<T>(path: string, body: unknown): Promise<T> {
	return fetch(path, {
		method: 'POST',
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify(body)
	}).then((r) => json<T>(r));
}

export async function getOverview(): Promise<Overview> {
	return json<Overview>(await fetch('/api/overview', { headers: { accept: 'application/json' } }));
}

export const act = (action: ActionKind, token: string, type = '') =>
	post<{ message?: string }>('/api/action', { action, token, type });

/** Keeps this session up for `seconds` after the last player leaves. Zero is the
 *  way back to the configured clock, and it is the same button. */
export const keepUp = (seconds: number, token: string) =>
	post<{ message?: string }>('/api/action', { action: 'extend', seconds, token });

/** Plans a start at `at` (an absolute instant), with `seconds` as the hold. The
 *  browser is the one that knows the reader's time zone, so it sends an instant
 *  and never a bare clock time. */
export const planStart = (at: string, seconds: number, token: string) =>
	post<{ message?: string }>('/api/action', { action: 'schedule', at, seconds, token });

export const cancelPlan = (token: string) =>
	post<{ message?: string }>('/api/action', { action: 'unschedule', token });

export const sendConsole = (command: string, token: string) =>
	post<{ output: string; truncated: boolean }>('/api/console', { command, token });

export const playerAction = (action: PlayerAction, name: string, token: string) =>
	post<{ name: string; message: string; applied: boolean }>('/api/players', {
		action,
		name,
		token
	});

export const getPack = async (): Promise<PackOverview> =>
	json<PackOverview>(await fetch('/api/pack', { headers: { accept: 'application/json' } }));

/** Moves the profile's world to trash/ — recoverable for two weeks. */
export const packWorldDelete = (token: string, profile: string) =>
	post<{ message: string }>('/api/pack/world/delete', { token, profile });

/** Removes the profile: its world (through the trash), backups and files. */
export const packDelete = (token: string, profile: string) =>
	post<{ message: string }>('/api/pack/delete', { token, profile });

/** profile scopes the list to a row: a profile named --profile potato is not
 *  named after its pack, so deriving it from the source would answer about a
 *  different profile. Empty derives. */
export const packVersions = (source: string, token: string, profile = '') =>
	post<PackVersions>('/api/pack/versions', { source, token, profile });

/** A server with no mods: Fabric and nothing loaded. No project, no preview, but
 *  it still names a Minecraft version — the one version a plain server has to
 *  choose. Empty mc is the daemon's default (1.20.1). */
export const packVanilla = (token: string, profile = '', newWorld = false, mc = '') =>
	post<PackJob>('/api/pack/vanilla', { token, profile, activate: true, newWorld, mc });

/** Hands a .mrpack to the daemon, which keeps it under packs/_uploads/ so preview
 *  and install read it without the browser sending it twice. The form token rides
 *  in a header because a multipart body has no JSON field for it. A profile name
 *  aims the archive at an existing profile when the file is called something else. */
export async function packUpload(file: File, token: string, profile = ''): Promise<PackUpload> {
	const body = new FormData();
	body.append('file', file, file.name);
	const q = profile.trim() ? `?profile=${encodeURIComponent(profile.trim())}` : '';
	return json<PackUpload>(
		await fetch(`/api/pack/upload${q}`, {
			method: 'POST',
			headers: { 'X-Outpost-Token': token },
			body
		})
	);
}

export const packPreview = (
	source: string,
	token: string,
	memoryGB: number,
	version = '',
	profile = ''
) => post<PackJob>('/api/pack/preview', { source, version, token, memoryGB, profile });

export const packInstall = (
	req: {
		source: string;
		version?: string;
		profile: string;
		memoryGB: number;
		newWorld: boolean;
		keepWorld: boolean;
		activate: boolean;
	},
	token: string
) => post<PackJob>('/api/pack/install', { ...req, token });

export const packUse = (profile: string, token: string) =>
	post<{ active: string }>('/api/pack/use', { profile, token });

export function euros(n: number, places = 4): string {
	return '€' + n.toFixed(places);
}

/** "4m 12s", "1h 03m", "38s" — for uptimes and countdowns. */
export function duration(seconds: number): string {
	if (!seconds || seconds < 0) return '0s';
	seconds = Math.round(seconds);
	if (seconds < 60) return `${seconds}s`;
	const m = Math.floor(seconds / 60);
	const s = seconds % 60;
	if (m < 60) return s ? `${m}m ${String(s).padStart(2, '0')}s` : `${m}m`;
	const h = Math.floor(m / 60);
	return `${h}h ${String(m % 60).padStart(2, '0')}m`;
}

/** "02:10" — a running clock. */
export function mmss(seconds: number): string {
	seconds = Math.max(0, Math.round(seconds));
	return `${String(Math.floor(seconds / 60)).padStart(2, '0')}:${String(seconds % 60).padStart(2, '0')}`;
}

export function clock(iso: string): string {
	if (!iso) return '';
	const d = new Date(iso);
	if (Number.isNaN(d.getTime())) return '';
	const sameDay = d.toDateString() === new Date().toDateString();
	const time = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
	return sameDay ? time : `${d.toLocaleDateString([], { month: 'short', day: 'numeric' })} ${time}`;
}

export function ago(iso: string, now = Date.now()): string {
	const t = new Date(iso).getTime();
	if (!iso || Number.isNaN(t)) return '';
	const s = Math.max(0, (now - t) / 1000);
	if (s < 60) return 'just now';
	if (s < 3600) return `${Math.floor(s / 60)} min ago`;
	if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
	return `${Math.floor(s / 86400)} d ago`;
}

export function bytes(n: number): string {
	if (n < 1024) return `${n} B`;
	const units = ['KB', 'MB', 'GB'];
	let v = n;
	for (const u of units) {
		v /= 1024;
		if (v < 1024) return `${v.toFixed(1)} ${u}`;
	}
	return `${v.toFixed(1)} TB`;
}

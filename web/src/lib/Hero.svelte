<script lang="ts">
	import CalendarClock from '@lucide/svelte/icons/calendar-clock';
	import Check from '@lucide/svelte/icons/check';
	import Circle from '@lucide/svelte/icons/circle';
	import CircleDot from '@lucide/svelte/icons/circle-dot';
	import Loader from '@lucide/svelte/icons/loader';
	import LoaderCircle from '@lucide/svelte/icons/loader-circle';
	import Moon from '@lucide/svelte/icons/moon';
	import Play from '@lucide/svelte/icons/play';
	import Power from '@lucide/svelte/icons/power';
	import Save from '@lucide/svelte/icons/save';
	import Timer from '@lucide/svelte/icons/timer';
	import TriangleAlert from '@lucide/svelte/icons/triangle-alert';
	import X from '@lucide/svelte/icons/x';
	import { bytes, ago, clock, duration, euros, mmss, type Overview } from './api';

	let {
		o,
		elapsed,
		now,
		pending,
		confirmStop,
		installing,
		plan = $bindable(''),
		onstart,
		onstop,
		onkeep,
		onplan,
		oncancel
	}: {
		o: Overview;
		elapsed: number;
		/** The page's clock, once a second, so a planned time can count down. */
		now: number;
		pending: string | null;
		confirmStop: boolean;
		/** A pack is being installed: a start would pull a half-written profile. */
		installing: boolean;
		/** The plan Start rents; empty lets the daemon choose. */
		plan: string;
		onstart: () => void;
		onstop: () => void;
		/** Keep this session up for this many seconds after the last player leaves. */
		onkeep: (seconds: number) => void;
		/** Rent at this absolute instant, held up this many seconds afterwards. */
		onplan: (at: string, seconds: number) => void;
		oncancel: () => void;
	} = $props();

	const s = $derived(o.status);
	// Values that move between polls are advanced locally, then snap back to the
	// server's number on the next poll.
	const ttl = $derived(Math.max(0, s.ttlSeconds - elapsed));
	const uptime = $derived(s.uptimeSeconds + elapsed);
	const sessionCost = $derived(s.sessionCost + (s.hourlyRate * elapsed) / 3600);
	const provElapsed = $derived(uptime);
	const lastBackup = $derived(o.backups[0]);

	// A server with an ID still exists and still bills, whatever state we are in.
	const hasServer = $derived(!!s.serverId);
	const canStart = $derived(s.state === 'OFFLINE' || (s.state === 'ERROR' && !hasServer));
	const canStop = $derived(
		['PROVISIONING', 'RUNNING', 'IDLE'].includes(s.state) || (s.state === 'ERROR' && hasServer)
	);

	// Shutdown has no progress channel, so the steps are read off the event log:
	// "saved" arriving after the stop reason means the upload is done.
	const stopReasons = ['stop', 'idle-limit', 'rcon-dead', 'provision-timeout'];
	const saved = $derived.by(() => {
		const evs = o.events; // newest first
		for (const e of evs) {
			if (e.kind === 'saved' || e.kind === 'no-world') return true;
			if (stopReasons.includes(e.kind)) return false;
		}
		return false;
	});

	const plans = $derived(o.plans ?? []);
	const chosen = $derived(plans.find((p) => p.type === plan));
	// A plan the package would not fit is greyed out with the reason, rather than
	// being offered and refused after the button is pressed.
	const planNote = $derived(
		chosen && !chosen.fits
			? `The active pack asks for ${o.packMemoryGb} GB, and ${chosen.type} has ${chosen.ramGb}.`
			: ''
	);
	const planLabel = (p: (typeof plans)[number]) =>
		[
			p.type,
			`${p.vcpu} vCPU`,
			`${p.ramGb} GB`,
			p.arm ? 'ARM' : '',
			p.known ? `${euros(p.hourlyRate, 4)}/h` : 'price unknown'
		]
			.filter(Boolean)
			.join(' · ');

	const typical = 240;
	const timeout = $derived(o.health.provisionTimeoutSeconds || 900);
	// What a session shuts down after if nobody touches this control.
	const usual = $derived(s.idleGraceSeconds + s.idleLimitSeconds);

	// The hold in force. Zero is the configured clock, and that is the whole
	// difference between a hold and a setting: nothing here outlives the session.
	const ext = $derived(o.extend);
	const held = $derived(ext.seconds > 0);
	const heldLabel = $derived(duration(ext.seconds));
	const capHours = $derived(Math.max(1, Math.round(ext.capSeconds / 3600)));
	// The progress bar has to be measured against the window actually in force,
	// or a held server would draw as a bar that emptied hours ago.
	const idleTotal = $derived(Math.max(usual, ext.seconds));

	// The stepper's draft, in hours, until the button is pressed. It follows the
	// daemon only when the hold itself changed: a poll that landed mid-step must
	// not yank the number out from under the finger.
	let hours = $state(2);
	let synced = $state(-1);
	$effect(() => {
		if (ext.seconds !== synced) {
			synced = ext.seconds;
			hours = ext.seconds > 0 ? Math.round(ext.seconds / 3600) : Math.min(2, capHours);
		}
	});
	const ask = $derived(hours * 3600);

	// The planned start's draft. The daemon is only ever sent an absolute instant,
	// so nothing here has to agree with the daemon's clock or its time zone: "4pm"
	// means the 4pm on this phone, and the browser is the thing that knows it.
	const HALF_HOUR = 30 * 60 * 1000;

	/** The earliest rent worth planning: half an hour out, rounded up to the half
	 *  hour. Rounded rather than stepped, so 16:30 offers 17:00 and not 17:30. */
	function earliest(ms: number): Date {
		const d = new Date(ms + HALF_HOUR);
		d.setSeconds(0, 0);
		const m = d.getMinutes();
		if (m % 30 !== 0) d.setMinutes(m + (30 - (m % 30)));
		return d;
	}

	/** The latest: the end of tomorrow. A week of half hours is a calendar, and a
	 *  calendar is not what was asked for — the shell plans any instant it likes. */
	function latest(ms: number): Date {
		const d = new Date(ms);
		d.setDate(d.getDate() + 2);
		d.setHours(23, 30, 0, 0);
		return d;
	}

	let draft = $state(earliest(Date.now()));
	// Zero is the usual idle clock, which is what a plain "start at four" means.
	let planHold = $state(0);

	function stepDraft(minutes: number) {
		const floor = earliest(Date.now()).getTime();
		const ceil = latest(Date.now()).getTime();
		draft = new Date(Math.min(ceil, Math.max(floor, draft.getTime() + minutes * 60_000)));
	}

	function setDay(offset: number) {
		const base = new Date();
		base.setDate(base.getDate() + offset);
		base.setHours(draft.getHours(), draft.getMinutes(), 0, 0);
		const floor = earliest(Date.now());
		draft = base.getTime() < floor.getTime() ? floor : base;
	}

	// A page left open overnight must not offer yesterday. The floor moves with the
	// clock, and the draft follows rather than sitting in the past behind a button
	// that would be refused.
	$effect(() => {
		const floor = earliest(now).getTime();
		if (draft.getTime() < floor) draft = new Date(floor);
	});

	const draftClock = $derived(clock(draft.toISOString()));
	const dayOffset = $derived(
		Math.round(
			(new Date(draft).setHours(0, 0, 0, 0) - new Date(now).setHours(0, 0, 0, 0)) / 86_400_000
		)
	);
	const atFloor = $derived(draft.getTime() <= earliest(now).getTime());
	const atCeil = $derived(draft.getTime() >= latest(now).getTime());
	const planCapHours = $derived(Math.max(1, Math.round(ext.capSeconds / 3600)));
	// How long until the planned rent, so "16:00" also reads as "in 2h 10m".
	const planIn = $derived(
		o.schedule ? Math.round((new Date(o.schedule.at).getTime() - now) / 1000) : 0
	);
</script>

<section class="hero {s.state.toLowerCase()}" aria-labelledby="hero-title">
	{#if s.state === 'OFFLINE'}
		<div class="copy">
			<p class="eyebrow"><CircleDot aria-hidden="true" />Offline · nothing is billing</p>
			<h2 id="hero-title">Ready when you are</h2>
			<p class="sub">
				Starting rents a server and restores the world. It takes about four minutes, then it is at
				<span class="mono">{s.dnsName}</span>.
			</p>
			{#if lastBackup}
				<p class="safe">
					<span class="dot ok"></span>World safe in R2 — saved {ago(lastBackup.at)}, {bytes(
						lastBackup.sizeBytes
					)}
				</p>
			{/if}
		</div>
	{:else if s.state === 'PROVISIONING'}
		<div class="copy">
			<p class="eyebrow"><Loader aria-hidden="true" />Building</p>
			<h2 id="hero-title">
				<span class="clock num">{mmss(provElapsed)}</span> since renting
			</h2>
			<div
				class="track"
				role="progressbar"
				aria-label="Time spent provisioning, against the {mmss(timeout)} limit"
				aria-valuemin="0"
				aria-valuemax={timeout}
				aria-valuenow={Math.min(provElapsed, timeout)}
			>
				<i style="width: {Math.min(100, (provElapsed / timeout) * 100)}%"></i>
				<b style="left: {(typical / timeout) * 100}%" title="a typical build"></b>
			</div>
			<p class="scale">
				<span>typical build ≈ {mmss(typical)}</span><span>gives up at {mmss(timeout)}</span>
			</p>
			<p class="sub">
				cloud-init is joining the tailnet and pulling the pack from R2. This is time elapsed, not
				a percentage: the server has no way to report which step it is on.
			</p>
		</div>
	{:else if s.state === 'RUNNING'}
		<div class="copy">
			<p class="eyebrow"><Play aria-hidden="true" />Running · {s.region} · {s.serverType}</p>
			<h2 id="hero-title" class="big-count">
				{#if s.players > 0}
					<span class="n num">{s.players}</span> playing
				{:else}
					Nobody on yet
				{/if}
			</h2>
			{#if o.players.online.length}
				<ul class="names" aria-label="Online players">
					{#each o.players.online as name (name)}
						<li class="chip"><span class="dot ok"></span>{name}</li>
					{/each}
				</ul>
			{/if}
			<p class="sub">
				{#if s.players > 0}
					{#if held}
						Kept up for <span class="num">{heldLabel}</span> after the last player leaves, instead of {duration(
							usual
						)}.
					{:else}
						Shuts down {duration(usual)} after the last player leaves.
					{/if}
				{:else if held}
					The idle clock is running: <span class="num">{duration(ttl)}</span> left of the {heldLabel} hold.
				{:else}
					The idle clock is running: <span class="num">{duration(ttl)}</span> until it saves and
					deletes itself.
				{/if}
			</p>
		</div>
	{:else if s.state === 'IDLE'}
		<div class="copy">
			<p class="eyebrow"><Moon aria-hidden="true" />Idle · nobody playing</p>
			<h2 id="hero-title">
				{#if held && ext.until}
					Up until about <span class="clock num">{clock(ext.until)}</span>
				{:else}
					Shutting down in <span class="clock num">{mmss(ttl)}</span>
				{/if}
			</h2>
			<div
				class="track drain"
				role="progressbar"
				aria-label="Time left before the server saves and shuts down"
				aria-valuemin="0"
				aria-valuemax={idleTotal}
				aria-valuenow={Math.round(ttl)}
			>
				<i style="width: {Math.min(100, (ttl / idleTotal) * 100)}%"></i>
			</div>
			<p class="sub">
				Empty for {duration(s.idleSeconds + elapsed)}.
				{#if held}
					Kept up for {heldLabel} — the usual {duration(usual)} would have saved and shut it down by
					now.
				{:else}
					Someone joining resets the clock.
				{/if}
			</p>
		</div>
	{:else if s.state === 'TERMINATING'}
		<div class="copy">
			<p class="eyebrow"><Power aria-hidden="true" />Shutting down</p>
			<h2 id="hero-title">Saving the world</h2>
			<ol class="steps" aria-label="Shutdown steps, read from the event log">
				<li class="done"><span class="mark"><Check aria-hidden="true" /></span>Stop Minecraft</li>
				<li class={saved ? 'done' : 'active'}>
					<span class="mark">
						{#if saved}<Check aria-hidden="true" />{:else}<LoaderCircle aria-hidden="true" />{/if}
					</span>Upload the world to R2
				</li>
				<li class={saved ? 'active' : ''}>
					<span class="mark">
						{#if saved}<LoaderCircle aria-hidden="true" />{:else}<Circle aria-hidden="true" />{/if}
					</span>Delete the server
				</li>
			</ol>
			<p class="sub">Nothing is deleted until the world is confirmed in R2.</p>
		</div>
	{:else if s.state === 'ERROR'}
		<div class="copy">
			<p class="eyebrow"><TriangleAlert aria-hidden="true" />Needs a human</p>
			<h2 id="hero-title">{hasServer ? 'The world has not been saved' : 'Something went wrong'}</h2>
			<p class="what" role="alert">{s.lastError || 'No error was recorded.'}</p>
			{#if hasServer}
				<p class="sub">
					<strong>The server is still running, on purpose.</strong> Deleting it now would delete the
					world with it, and it is billing about {euros(s.hourlyRate, 4)} an hour in the meantime.
					Retrying the save is safe. From a shell: <code>outpost stop</code>.
				</p>
			{/if}
		</div>
	{/if}

	<div class="actions">
		{#if canStart}
			{#if plans.length}
				<label class="plan">
					<span class="sr">Server size</span>
					<select
						class="field"
						bind:value={plan}
						disabled={pending !== null || installing}
						title="What Start rents. The choice is remembered for next time; the price is Hetzner's list price including the IPv4 address."
					>
						{#each plans as p (p.type)}
							<option value={p.type} disabled={!p.fits}>{planLabel(p)}</option>
						{/each}
					</select>
				</label>
			{/if}
			<button
				class="btn primary big"
				onclick={onstart}
				disabled={pending !== null || installing}
				title={installing ? 'A pack is being installed — wait for it to finish' : undefined}
				aria-busy={pending === 'start'}
			>
				<Play aria-hidden="true" />
				{pending === 'start' ? 'Renting…' : 'Start server'}
			</button>
		{/if}
		{#if canStop}
			<button
				class="btn danger"
				class:armed={confirmStop}
				onclick={onstop}
				disabled={pending !== null}
				aria-busy={pending === 'stop'}
			>
				{#if s.state === 'PROVISIONING'}
					<X aria-hidden="true" />
				{:else}
					<Save aria-hidden="true" />
				{/if}
				{#if pending === 'stop'}
					Saving…
				{:else if confirmStop}
					Really? Tap again
				{:else if s.state === 'ERROR'}
					Retry the save
				{:else if s.state === 'PROVISIONING'}
					Cancel
				{:else}
					Save and stop
				{/if}
			</button>
		{/if}
	</div>

	{#if planNote}
		<p class="plannote" role="status">{planNote}</p>
	{/if}

	{#if o.schedule}
		<div class="keep" data-held="true">
			<div class="keep-copy">
				<span class="keep-title"><CalendarClock aria-hidden="true" />Planned start</span>
				<span class="keep-hint">
					<strong>{clock(o.schedule.at)}</strong>
					{#if planIn > 0}<span class="num"> — in {duration(planIn)}</span>{/if}, then held up
					{o.schedule.holdSeconds > 0
						? duration(o.schedule.holdSeconds) + ' after the last player leaves'
						: 'on the usual ' + duration(usual) + ' clock'}.
				</span>
			</div>
			<button
				class="btn quiet small"
				onclick={oncancel}
				disabled={pending !== null}
				aria-busy={pending === 'unschedule'}
			>
				{pending === 'unschedule' ? 'Cancelling…' : 'Cancel'}
			</button>
		</div>
	{/if}

	{#if canStart}
		<div class="keep later" data-held="false">
			<div class="keep-copy">
				<span class="keep-title"><CalendarClock aria-hidden="true" />Start later</span>
				<span class="keep-hint">
					Rents the server at this time, whether or not anyone is awake to press Start.
				</span>
			</div>
			<div class="picker">
				<div class="seg" role="group" aria-label="Which day">
					<button type="button" class:on={dayOffset === 0} onclick={() => setDay(0)}>Today</button>
					<button type="button" class:on={dayOffset !== 0} onclick={() => setDay(1)}>Tomorrow</button>
				</div>
				<div class="stepper" role="group" aria-label="Time to start">
					<button
						type="button"
						aria-label="Half an hour earlier"
						disabled={atFloor}
						onclick={() => stepDraft(-30)}>−</button
					>
					<output class="num" aria-live="polite">{draftClock}</output>
					<button
						type="button"
						aria-label="Half an hour later"
						disabled={atCeil}
						onclick={() => stepDraft(30)}>+</button
					>
				</div>
				<div class="stepper" role="group" aria-label="Hours to keep the server up after the last player leaves">
					<button
						type="button"
						aria-label="An hour less"
						disabled={planHold <= 0 || pending !== null}
						onclick={() => (planHold = Math.max(0, planHold - 1))}>−</button
					>
					<output class="num" aria-live="polite">{planHold === 0 ? 'usual' : planHold + 'h'}</output>
					<button
						type="button"
						aria-label="An hour more"
						disabled={planHold >= planCapHours || pending !== null}
						onclick={() => (planHold = Math.min(planCapHours, planHold + 1))}>+</button
					>
				</div>
				<button
					class="btn primary small"
					onclick={() => onplan(draft.toISOString(), planHold * 3600)}
					disabled={pending !== null || installing}
					aria-busy={pending === 'schedule'}
				>
					{pending === 'schedule' ? 'Planning…' : 'Plan the start'}
				</button>
			</div>
			<p class="keep-hint">
				{#if planHold === 0}
					Then {duration(usual)} after the last player leaves. Raise the hours if somebody may
					be late.
				{:else}
					Then {planHold}h after the last player leaves, instead of {duration(usual)}.
				{/if}
			</p>
		</div>
	{/if}

	{#if ['RUNNING', 'IDLE'].includes(s.state)}
		<div class="keep" data-held={held}>
			<div class="keep-copy">
				<span class="keep-title"><Timer aria-hidden="true" />Keep it up</span>
				<span class="keep-hint">
					{#if held && ext.until}
						Now {heldLabel} after the last player leaves, so about {clock(ext.until)}.
					{:else if held}
						Now {heldLabel} after the last player leaves.
					{:else}
						This session only — a new start goes back to {duration(usual)}.
					{/if}
				</span>
			</div>
			<div class="stepper" role="group" aria-label="Hours to keep the server up">
				<button
					type="button"
					aria-label="One hour less"
					disabled={hours <= 1 || pending !== null}
					onclick={() => (hours = Math.max(1, hours - 1))}>−</button
				>
				<output class="num" aria-live="polite">{hours}h</output>
				<button
					type="button"
					aria-label="One hour more"
					disabled={hours >= capHours || pending !== null}
					onclick={() => (hours = Math.min(capHours, hours + 1))}>+</button
				>
			</div>
			<button
				class="btn primary small"
				onclick={() => onkeep(ask)}
				disabled={pending !== null || (held && ask === ext.seconds)}
				aria-busy={pending === 'extend'}
			>
				{pending === 'extend' ? 'Holding…' : held && ask === ext.seconds ? 'Held' : `Keep up ${hours}h`}
			</button>
			{#if held}
				<button class="btn quiet small" onclick={() => onkeep(0)} disabled={pending !== null}>
					Usual clock
				</button>
			{/if}
		</div>
	{/if}

	{#if ['RUNNING', 'IDLE', 'PROVISIONING'].includes(s.state)}
		<dl class="facts">
			<div><dt>this session</dt><dd class="num">{euros(sessionCost)}</dd></div>
			<div><dt>uptime</dt><dd class="num">{duration(uptime)}</dd></div>
			{#if s.state !== 'PROVISIONING'}
				<div><dt>address</dt><dd class="mono">{s.dnsName}</dd></div>
			{/if}
		</dl>
	{/if}
</section>

<style>
	.hero {
		display: grid;
		grid-template-columns: minmax(0, 1fr);
		gap: 1.1rem;
		background: linear-gradient(180deg, var(--panel-2), var(--panel));
		border: 1px solid var(--line);
		border-radius: var(--radius);
		padding: 1.4rem 1.3rem;
		/* the first paint and the first poll must not move the page */
		min-height: 15rem;
		align-content: space-between;
	}
	.hero.error {
		border-color: color-mix(in srgb, var(--clay) 55%, transparent);
		background: linear-gradient(180deg, color-mix(in srgb, var(--clay) 12%, var(--panel-2)), var(--panel));
	}
	.hero.offline {
		background: radial-gradient(500px 220px at 20% 0%, color-mix(in srgb, var(--moss) 8%, transparent), transparent),
			linear-gradient(180deg, var(--panel-2), var(--panel));
	}
	.eyebrow {
		display: flex;
		align-items: center;
		gap: 0.4rem;
		margin: 0 0 0.35rem;
		font-size: 0.74rem;
		letter-spacing: 0.09em;
		text-transform: uppercase;
		color: var(--faint);
		font-weight: 650;
	}
	.hero.error .eyebrow {
		color: var(--clay);
	}
	h2 {
		font-size: 1.7rem;
		font-weight: 600;
		line-height: 1.2;
		margin: 0 0 0.5rem;
	}
	.clock {
		color: var(--moss);
	}
	.big-count .n {
		font-size: 2.6rem;
		color: var(--moss);
	}
	.sub {
		margin: 0.5rem 0 0;
		color: var(--dim);
		font-size: 0.93rem;
		max-width: 38rem;
	}
	.what {
		margin: 0 0 0.4rem;
		font-family: var(--mono);
		font-size: 0.85rem;
		color: var(--clay);
		overflow-wrap: anywhere;
		background: color-mix(in srgb, var(--clay) 8%, transparent);
		border-left: 3px solid var(--clay-deep);
		border-radius: 6px;
		padding: 0.6rem 0.75rem;
	}
	.safe {
		margin: 0.9rem 0 0;
		font-size: 0.88rem;
		color: var(--dim);
	}
	.dot {
		display: inline-block;
		width: 8px;
		height: 8px;
		border-radius: 50%;
		background: var(--slate);
		margin-right: 0.45rem;
	}
	.dot.ok {
		background: var(--moss);
	}
	.names {
		list-style: none;
		display: flex;
		flex-wrap: wrap;
		gap: 0.4rem;
		margin: 0.2rem 0 0;
		padding: 0;
	}
	.track {
		position: relative;
		height: 10px;
		border-radius: 999px;
		background: var(--bg-glow);
		border: 1px solid var(--line);
		margin: 0.6rem 0 0.35rem;
	}
	.track i {
		position: absolute;
		inset: 0 auto 0 0;
		border-radius: 999px;
		background: linear-gradient(90deg, var(--amber), var(--moss));
		transition: width 900ms linear;
	}
	.track.drain i {
		background: linear-gradient(90deg, var(--clay-deep), var(--amber));
	}
	.track b {
		position: absolute;
		top: -4px;
		bottom: -4px;
		width: 2px;
		background: var(--faint);
	}
	.scale {
		display: flex;
		justify-content: space-between;
		margin: 0;
		font-size: 0.78rem;
		color: var(--faint);
	}
	.steps {
		list-style: none;
		margin: 0.4rem 0 0;
		padding: 0;
		display: grid;
		gap: 0.45rem;
	}
	.steps li {
		display: flex;
		gap: 0.7rem;
		align-items: center;
		color: var(--faint);
	}
	.steps li.done {
		color: var(--dim);
	}
	.steps li.active {
		color: var(--text);
		font-weight: 600;
	}
	.mark {
		display: inline-flex;
		justify-content: center;
		width: 1.4rem;
		font-family: var(--mono);
		color: var(--moss);
	}
	.actions {
		display: flex;
		flex-wrap: wrap;
		gap: 0.6rem;
	}
	.big {
		font-size: 1.05rem;
		padding-inline: 1.8rem;
		min-height: 52px;
	}
	/* The picker sits beside the button it prices, not off to one side. */
	.plan {
		display: flex;
		flex: 1 1 16rem;
		min-width: 0;
	}
	.plan select {
		width: 100%;
		min-height: 52px;
		font-size: 0.9rem;
		font-family: var(--mono);
	}
	.plannote {
		margin: 0;
		font-size: 0.85rem;
		color: var(--clay);
	}
	/* Keeping a dead-empty server alive is a deliberate exception to the whole
	   premise, so it reads as a quiet aside with a live state, not a third
	   primary action competing with Start and Stop. */
	.keep {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 0.6rem 0.8rem;
		padding: 0.6rem 0.7rem;
		border: 1px dashed var(--line);
		border-radius: 12px;
		background: color-mix(in srgb, var(--gold) 4%, transparent);
	}
	.keep[data-held='true'] {
		border-style: solid;
		border-color: color-mix(in srgb, var(--gold) 42%, transparent);
		background: color-mix(in srgb, var(--gold) 9%, transparent);
	}
	.keep-copy {
		display: grid;
		gap: 0.1rem;
		margin-right: auto;
		min-width: 0;
	}
	.keep-title {
		display: inline-flex;
		align-items: center;
		gap: 0.4rem;
		font-weight: 600;
		font-size: 0.92rem;
	}
	.keep[data-held='true'] .keep-title {
		color: var(--gold);
	}
	.keep-hint {
		color: var(--dim);
		font-size: 0.83rem;
	}
	/* One target per press, 44px tall like every other button on the page. */
	.stepper {
		display: flex;
		align-items: stretch;
		border: 1px solid var(--line);
		border-radius: 10px;
		overflow: hidden;
		background: var(--bg-glow);
	}
	.stepper button {
		min-width: 44px;
		min-height: 44px;
		border: 0;
		background: transparent;
		color: var(--text);
		font-size: 1.15rem;
		line-height: 1;
	}
	.stepper button:hover:not(:disabled) {
		background: color-mix(in srgb, var(--moss) 16%, transparent);
		color: var(--moss);
	}
	.stepper button:disabled {
		opacity: 0.35;
		cursor: not-allowed;
	}
	.stepper output {
		display: flex;
		align-items: center;
		justify-content: center;
		min-width: 3.6rem;
		font-weight: 650;
		font-variant-numeric: tabular-nums;
		border-left: 1px solid var(--line-soft);
		border-right: 1px solid var(--line-soft);
	}
	/* The planner shares the keep-it-up block: a quiet aside under the one
	   primary action, with the same 44px targets. */
	.later {
		flex-direction: column;
		align-items: stretch;
		background: transparent;
	}
	.later .keep-copy {
		margin-right: 0;
	}
	.picker {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 0.6rem;
	}
	.seg {
		display: inline-flex;
		border: 1px solid var(--line);
		border-radius: 10px;
		overflow: hidden;
		background: var(--bg-glow);
	}
	.seg button {
		min-height: 44px;
		padding: 0 0.8rem;
		border: 0;
		background: transparent;
		color: var(--dim);
		font: inherit;
		font-size: 0.85rem;
	}
	.seg button + button {
		border-left: 1px solid var(--line);
	}
	.seg button.on {
		background: color-mix(in srgb, var(--moss) 14%, transparent);
		color: var(--text);
		font-weight: 600;
	}
	.facts {
		display: flex;
		flex-wrap: wrap;
		gap: 0.4rem 2rem;
		margin: 0;
		padding-top: 0.9rem;
		border-top: 1px solid var(--line-soft);
	}
	.facts div {
		display: flex;
		gap: 0.6rem;
		align-items: baseline;
	}
	dt {
		color: var(--faint);
		font-size: 0.82rem;
	}
	dd {
		margin: 0;
		color: var(--text);
	}
	@media (max-width: 30rem) {
		h2 {
			font-size: 1.4rem;
		}
		.actions .btn {
			flex: 1 1 100%;
		}
		.keep-copy {
			margin-right: 0;
		}
		.keep .stepper {
			flex: 1 1 8rem;
		}
		.keep .btn {
			flex: 1 1 6rem;
		}
	}
</style>

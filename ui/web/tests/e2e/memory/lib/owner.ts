/**
 * Cleanup owner for the memory acceptance runner.
 *
 * Every resource the run allocates — process identities, process
 * groups, listeners, directories — is registered here immediately
 * after allocation and before the next fallible step. Teardown is
 * idempotent, LIFO for graceful steps, identity-checked for kills (a
 * reused PID is never signalled), and reports leaks as failures
 * instead of warnings.
 */

import { existsSync } from 'node:fs'
import { rm } from 'node:fs/promises'
import net from 'node:net'

import {
	groupMembers,
	killIdentity,
	listDescendants,
	type ProcInfo,
	procAliveIdentity,
	readStat,
	safeKillGroup,
	scanProcs
} from './proc'

interface CleanupOptions {
	/** Ownership predicate used for group kills and late discovery. */
	owns?: (info: ProcInfo) => boolean
	/** Grace between SIGTERM and SIGKILL of leftover processes. */
	termGraceMs?: number
}

interface OwnedProc {
	pid: number
	startTime: string
	pgid: number
	why: string
}

interface CleanupStep {
	why: string
	fn: () => void | Promise<void>
}

const TERM_GRACE_MS = 8_000
const KILL_GRACE_MS = 3_000
const POLL_MS = 150

function message(err: unknown): string {
	return err instanceof Error ? err.message : String(err)
}

function sleep(ms: number): Promise<void> {
	const { promise, resolve } = Promise.withResolvers<void>()
	setTimeout(resolve, ms)
	return promise
}

/**
 * The ownership ledger. `teardown()` runs graceful steps in LIFO order
 * (each stops its own fixture or supervisor), then terminates whatever
 * is still alive by recorded identity, verifies listeners/processes are
 * gone, and removes registered paths.
 */
export class CleanupOwner {
	private readonly procs = new Map<number, OwnedProc>()
	private readonly paths: { path: string; why: string }[] = []
	private readonly ports: { port: number; why: string }[] = []
	private readonly steps: CleanupStep[] = []
	private readonly owns?: (info: ProcInfo) => boolean
	private readonly termGraceMs: number
	private teardownPromise: Promise<string[]> | null = null
	private cancelled = false
	readonly failures: string[] = []

	constructor(options: CleanupOptions = {}) {
		this.owns = options.owns
		this.termGraceMs = options.termGraceMs ?? TERM_GRACE_MS
	}

	get teardownStarted(): boolean {
		return this.teardownPromise !== null
	}

	get wasCancelled(): boolean {
		return this.cancelled
	}

	/**
	 * Record one process for later termination. The start identity is
	 * resolved live unless a hint supplies one (tests inject stale
	 * identities this way). Answers false when the process is already
	 * gone or teardown has finished.
	 */
	registerProcess(
		pid: number,
		why: string,
		hint?: { startTime?: string; pgid?: number }
	): boolean {
		if (!Number.isInteger(pid) || pid <= 1) return false
		if (this.teardownPromise) return false
		const entry: OwnedProc = {
			pid,
			startTime: hint?.startTime ?? '',
			pgid: hint?.pgid ?? 0,
			why
		}
		this.procs.set(pid, entry)
		if (hint?.startTime) return true
		// Identity and group resolve asynchronously; the entry becomes
		// usable the moment /proc answers. A process that dies before
		// then leaves an empty startTime, which teardown skips.
		void readStat(pid).then((resolved) => {
			if (resolved && this.procs.get(pid) === entry) {
				entry.startTime = resolved.startTime
				if (!hint?.pgid) entry.pgid = resolved.pgid
			}
		})
		return true
	}

	hasProcess(pid: number): boolean {
		return this.procs.has(pid)
	}

	/** Record a directory/file only this run created. */
	registerPath(path: string, why: string): void {
		this.paths.push({ path, why })
	}

	/** Record a listener this run owns; teardown asserts it closed. */
	registerPort(port: number, why: string): void {
		this.ports.push({ port, why })
	}

	/**
	 * Register a graceful cleanup step. Steps run in LIFO order at
	 * teardown — register early for late execution.
	 */
	onCleanup(fn: () => void | Promise<void>, why: string): void {
		this.steps.push({ why, fn })
	}

	/**
	 * Cancellation entry point used by SIGINT/SIGTERM handlers: the
	 * runner must not exit before the returned promise settles.
	 */
	async handleSignal(signal: string): Promise<string[]> {
		this.cancelled = true
		void signal
		return this.teardown()
	}

	/** Idempotent teardown; always resolves to the failure list. */
	teardown(): Promise<string[]> {
		if (!this.teardownPromise) {
			this.teardownPromise = this.#doTeardown()
		}
		return this.teardownPromise
	}

	async #doTeardown(): Promise<string[]> {
		const failures: string[] = []
		this.failures.length = 0

		// 1. Graceful steps, LIFO: stop HTTP fixtures, ava, the UI, the
		//    dummy provider, discovery loops. Each step is guarded so
		//    one failure cannot hide another.
		const steps = this.steps.splice(0, this.steps.length)
		for (const step of [...steps].reverse()) {
			try {
				await step.fn()
			} catch (err) {
				failures.push(`cleanup step '${step.why}' failed: ${message(err)}`)
			}
		}

		// 2. Late discovery: after leaders die, their descendants may be
		//    reparented out of the recorded trees. A final ownership
		//    scan keeps the "dead leader, surviving descendant" case
		//    covered even when the periodic watcher missed it.
		if (this.owns) {
			try {
				for (const info of await scanProcs()) {
					if (this.owns(info) && !this.procs.has(info.pid)) {
						this.procs.set(info.pid, {
							pid: info.pid,
							startTime: info.startTime,
							pgid: info.pgid,
							why: 'disowned survivor'
						})
					}
				}
			} catch (err) {
				failures.push(`ownership scan failed: ${message(err)}`)
			}
		}

		// 3. Terminate survivors by identity, SIGTERM first.
		await this.#terminate('SIGTERM', failures)
		await this.#waitAllGone(this.termGraceMs)
		await this.#terminate('SIGKILL', failures)
		await this.#waitAllGone(KILL_GRACE_MS)

		// 4. Verify every recorded process is gone (identity-checked:
		//    a reused PID counts as gone).
		for (const entry of this.procs.values()) {
			if (entry.startTime === '') continue
			if (await procAliveIdentity(entry)) {
				failures.push(
					`owned process ${entry.pid} (${entry.why}) survived cleanup`
				)
			}
		}

		// 5. Assert owned listeners are closed.
		for (const { port, why } of this.ports) {
			if (await portAccepts(port)) {
				failures.push(
					`owned listener 127.0.0.1:${port} (${why}) is still accepting`
				)
			}
		}

		// 6. Remove registered paths and verify absence.
		for (const { path, why } of this.paths) {
			try {
				await rm(path, { recursive: true, force: true })
			} catch (err) {
				failures.push(`remove ${path} (${why}) failed: ${message(err)}`)
			}
			if (existsSync(path)) {
				failures.push(`owned path ${path} (${why}) still exists after cleanup`)
			}
		}

		this.failures.push(...failures)
		return failures
	}

	/**
	 * Refresh the ledger with descendants of recorded roots, then signal
	 * every still-live recorded identity. Group kills happen only for a
	 * recorded group leader whose whole live group passes ownership.
	 */
	async #terminate(signal: NodeJS.Signals, failures: string[]): Promise<void> {
		if (this.procs.size === 0) return
		let live: ProcInfo[]
		try {
			live = await scanProcs()
		} catch (err) {
			failures.push(`process scan failed: ${message(err)}`)
			return
		}
		const known = new Set(this.procs.keys())
		for (const root of [...this.procs.values()]) {
			if (!live.some((p) => p.pid === root.pid)) continue
			for (const child of listDescendants(live, root.pid)) {
				if (!known.has(child.pid)) {
					known.add(child.pid)
					this.procs.set(child.pid, {
						pid: child.pid,
						startTime: child.startTime,
						pgid: child.pgid,
						why: `${root.why} (descendant)`
					})
				}
			}
		}
		for (const entry of this.procs.values()) {
			if (entry.startTime === '') continue
			await killIdentity(entry.pid, entry.startTime, signal)
			if (entry.pgid === entry.pid && this.owns) {
				const members = live.filter((p) => p.pgid === entry.pgid)
				if (
					members.length > 0 &&
					members.every((p) => known.has(p.pid) || Boolean(this.owns?.(p)))
				) {
					safeKillGroup(entry.pgid, signal)
				}
			}
		}
	}

	async #waitAllGone(graceMs: number): Promise<void> {
		const deadline = Date.now() + graceMs
		for (;;) {
			const pending: OwnedProc[] = []
			for (const entry of this.procs.values()) {
				if (entry.startTime === '') continue
				if (await procAliveIdentity(entry)) pending.push(entry)
			}
			if (pending.length === 0) return
			if (Date.now() >= deadline) {
				for (const entry of pending) {
					// A group whose leader is gone may still hold members the
					// identity ledger cannot see individually; sweep it only
					// when every live member is owned.
					if (entry.pgid > 0 && this.owns) {
						const members = await groupMembers(entry.pgid)
						if (
							members.length > 0 &&
							members.every((m) => Boolean(this.owns?.(m)))
						) {
							safeKillGroup(entry.pgid, 'SIGKILL')
						}
					}
				}
				return
			}
			await sleep(POLL_MS)
		}
	}
}

/** True when 127.0.0.1:port accepts a TCP connection. */
export async function portAccepts(
	port: number,
	host = '127.0.0.1',
	timeoutMs = 400
): Promise<boolean> {
	const { promise, resolve } = Promise.withResolvers<boolean>()
	const socket = new net.Socket()
	const done = (result: boolean) => {
		socket.destroy()
		resolve(result)
	}
	socket.setTimeout(timeoutMs)
	socket.once('connect', () => done(true))
	socket.once('timeout', () => done(false))
	socket.once('error', () => done(false))
	socket.connect(port, host)
	return promise
}

/**
 * Periodically register processes that pass the ownership predicate —
 * ava deliberately starts Hindsight in another process group, and the
 * runner must track that group and its PostgreSQL descendants even
 * after an unexpected ava exit reparents them.
 */
export function watchOwned(
	owner: CleanupOwner,
	owns: (info: ProcInfo) => boolean,
	intervalMs = 500
): { stop: () => void } {
	let running = true
	const tick = () => {
		if (!running) return
		void scanProcs()
			.then((procs) => {
				for (const info of procs) {
					if (owns(info) && !owner.hasProcess(info.pid)) {
						owner.registerProcess(info.pid, 'discovered owned process', {
							startTime: info.startTime,
							pgid: info.pgid
						})
					}
				}
			})
			.catch(() => undefined)
	}
	const timer = setInterval(tick, intervalMs)
	timer.unref?.()
	tick()
	return {
		stop: () => {
			running = false
			clearInterval(timer)
		}
	}
}

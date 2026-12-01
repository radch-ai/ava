/**
 * Cleanup-contract regressions for the memory acceptance runner's
 * ownership ledger, using lightweight owned fixtures (sleep children,
 * an HTTP listener, temp trees) — no Hindsight download, no backend.
 *
 * Covered: normal completion, cleanup failure reporting, the SIGINT/
 * SIGTERM cancellation path, an application crash that orphans owned
 * descendants, a dead leader with a surviving separate-group
 * descendant (plus an unrelated control process that must survive),
 * PID-reuse safety, idempotent repeated teardown, and leak-as-failure
 * for a listener that never closed.
 *
 * Waits poll observable process state (/proc, exit events, TCP); real
 * delays are only the polling intervals between condition checks, not
 * guessed sleeps.
 */

import { type ChildProcess, spawn } from 'node:child_process'
import { existsSync } from 'node:fs'
import { mkdtemp, rm, writeFile } from 'node:fs/promises'
import { createServer, type Server } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

import { afterEach, describe, expect, it } from 'vitest'
import { carriesRunRuntime } from '../e2e/memory/lib/installation'
import { CleanupOwner, portAccepts, watchOwned } from '../e2e/memory/lib/owner'
import { readStat, runRootMatcher, scanProcs } from '../e2e/memory/lib/proc'

const TRACKED: { dir: string; pids: number[] } = { dir: '', pids: [] }

async function freshRoot(): Promise<string> {
	const root = await mkdtemp(join(tmpdir(), 'ava-mem-acc-cleanup-'))
	TRACKED.dir = root
	return root
}

interface Sleeper {
	pid: number
	startTime: string
}

/** A detached sleeper whose ownership is observable (cwd under root). */
async function ownedSleeper(root: string, seconds = 300): Promise<Sleeper> {
	const proc = spawn('sleep', [String(seconds)], {
		cwd: root,
		detached: true,
		stdio: 'ignore'
	})
	proc.unref()
	const pid = proc.pid as number
	TRACKED.pids.push(pid)
	const stat = await readStat(pid)
	if (!stat) throw new Error('sleeper exited before identity capture')
	return { pid, startTime: stat.startTime }
}

/** A process the runner never owned: different cwd, never registered. */
function controlSleeper(seconds = 300): number {
	const proc = spawn('sleep', [String(seconds)], {
		cwd: tmpdir(),
		detached: true,
		stdio: 'ignore'
	})
	proc.unref()
	TRACKED.pids.push(proc.pid as number)
	return proc.pid as number
}

async function alive(pid: number): Promise<boolean> {
	return (await readStat(pid)) !== null
}

/** Poll an observable condition; throws with `what` on timeout. */
async function waitFor(
	what: string,
	condition: () => Promise<boolean>,
	timeoutMs: number
): Promise<void> {
	const deadline = Date.now() + timeoutMs
	while (Date.now() < deadline) {
		if (await condition()) return
		await new Promise((resolve) => setTimeout(resolve, 50))
	}
	throw new Error(`timed out waiting for ${what}`)
}

async function freeListener(): Promise<{ server: Server; port: number }> {
	const server = createServer((_req, res) => {
		res.writeHead(200)
		res.end('ok')
	})
	const { promise, resolve } = Promise.withResolvers<number>()
	server.listen(0, '127.0.0.1', () => {
		const address = server.address()
		resolve(typeof address === 'object' && address !== null ? address.port : 0)
	})
	const port = await promise
	return { server, port }
}

function exited(proc: ChildProcess): Promise<void> {
	const { promise, resolve } = Promise.withResolvers<void>()
	proc.once('exit', () => resolve())
	return promise
}

afterEach(async () => {
	for (const pid of TRACKED.pids.splice(0)) {
		try {
			process.kill(pid, 'SIGKILL')
		} catch {
			// already gone
		}
	}
	if (TRACKED.dir) {
		await rm(TRACKED.dir, { recursive: true, force: true })
		TRACKED.dir = ''
	}
})

describe('memory acceptance cleanup owner', () => {
	it('normal completion removes the owned process, listener, and temp tree only', async () => {
		const root = await freshRoot()
		const sibling = await mkdtemp(join(tmpdir(), 'ava-mem-acc-bystander-'))
		const owner = new CleanupOwner({
			owns: runRootMatcher(root),
			termGraceMs: 1500
		})
		const sleeper = await ownedSleeper(root)
		owner.registerProcess(sleeper.pid, 'sleeper', {
			startTime: sleeper.startTime
		})
		const { server, port } = await freeListener()
		owner.registerPort(port, 'test listener')
		owner.onCleanup(async () => {
			const { promise, resolve } = Promise.withResolvers<void>()
			server.close(() => resolve())
			await promise
		}, 'test listener')
		owner.registerPath(root, 'run root')
		await writeFile(join(root, 'marker.txt'), 'x')

		const failures = await owner.teardown()

		expect(failures).toEqual([])
		expect(await alive(sleeper.pid)).toBe(false)
		expect(await portAccepts(port)).toBe(false)
		expect(existsSync(root)).toBe(false)
		expect(existsSync(sibling)).toBe(true)
		await rm(sibling, { recursive: true, force: true })
		void server
	}, 20_000)

	it('reports a failing cleanup step while still releasing the other resources', async () => {
		const root = await freshRoot()
		const owner = new CleanupOwner({
			owns: runRootMatcher(root),
			termGraceMs: 1500
		})
		const sleeper = await ownedSleeper(root)
		owner.registerProcess(sleeper.pid, 'sleeper', {
			startTime: sleeper.startTime
		})
		owner.registerPath(root, 'run root')
		owner.onCleanup(() => {
			throw new Error('boom')
		}, 'deliberately broken step')

		const failures = await owner.teardown()

		expect(failures.length).toBe(1)
		expect(failures[0]).toContain(
			"cleanup step 'deliberately broken step' failed: boom"
		)
		expect(await alive(sleeper.pid)).toBe(false)
		expect(existsSync(root)).toBe(false)
	}, 20_000)

	it('the cancellation path completes teardown before resolving and stays idempotent', async () => {
		const root = await freshRoot()
		const owner = new CleanupOwner({
			owns: runRootMatcher(root),
			termGraceMs: 1500
		})
		const first = await ownedSleeper(root)
		const second = await ownedSleeper(root)
		owner.registerProcess(first.pid, 'sleeper one', {
			startTime: first.startTime
		})
		owner.registerProcess(second.pid, 'sleeper two', {
			startTime: second.startTime
		})
		owner.registerPath(root, 'run root')

		const failures = await owner.handleSignal('SIGTERM')

		expect(owner.wasCancelled).toBe(true)
		expect(owner.teardownStarted).toBe(true)
		expect(failures).toEqual([])
		expect(await alive(first.pid)).toBe(false)
		expect(await alive(second.pid)).toBe(false)
		expect(existsSync(root)).toBe(false)

		// A second signal/teardown call must not kill anything new.
		const again = await owner.teardown()
		expect(again).toEqual(failures)
	}, 20_000)

	it('an application crash that orphans owned descendants still gets cleaned', async () => {
		const root = await freshRoot()
		const matcher = runRootMatcher(root)
		const owner = new CleanupOwner({ owns: matcher, termGraceMs: 1500 })
		owner.registerPath(root, 'run root')
		const watcher = watchOwned(owner, matcher, 40)
		const leader = spawn('/bin/sh', ['-c', 'sleep 300 & wait'], {
			cwd: root,
			detached: true,
			stdio: 'ignore'
		})
		leader.unref()
		TRACKED.pids.push(leader.pid as number)
		const leaderStat = await readStat(leader.pid as number)
		owner.registerProcess(
			leader.pid as number,
			'application leader',
			leaderStat
				? { startTime: leaderStat.startTime, pgid: leaderStat.pgid }
				: undefined
		)

		// The watcher must have recorded the descendant before the crash.
		await waitFor(
			'owned descendant discovery',
			async () =>
				(await scanProcs()).some(
					(p) => p.cwd.startsWith(root) && p.pid !== leader.pid
				),
			10_000
		)
		const crashExit = exited(leader)
		process.kill(leader.pid as number, 'SIGKILL')
		await crashExit

		const failures = await owner.teardown()
		watcher.stop()

		expect(failures).toEqual([])
		expect(existsSync(root)).toBe(false)
		await waitFor(
			'orphaned descendants to disappear',
			async () => (await scanProcs()).every((p) => !p.cwd.startsWith(root)),
			10_000
		)
	}, 20_000)

	it('a dead leader with a surviving separate-group descendant is reached; unrelated processes are not', async () => {
		const root = await freshRoot()
		const matcher = runRootMatcher(root)
		const owner = new CleanupOwner({ owns: matcher, termGraceMs: 1500 })
		owner.registerPath(root, 'run root')
		const watcher = watchOwned(owner, matcher, 40)

		// The leader exits immediately; setsid puts the sleeper in its
		// own session/process group, outside any descendant walk.
		const leader = spawn('/bin/sh', ['-c', 'setsid sleep 300 & exit 0'], {
			cwd: root,
			detached: true,
			stdio: 'ignore'
		})
		leader.unref()
		TRACKED.pids.push(leader.pid as number)
		await exited(leader)
		const control = controlSleeper()

		// Only the orphaned, run-root-owned sleeper may remain.
		await waitFor(
			'separate-group descendant discovery',
			async () => (await scanProcs()).some((p) => p.cwd.startsWith(root)),
			10_000
		)

		const failures = await owner.teardown()
		watcher.stop()

		expect(failures).toEqual([])
		expect(existsSync(root)).toBe(false)
		await waitFor(
			'orphaned descendant to disappear',
			async () => (await scanProcs()).every((p) => !p.cwd.startsWith(root)),
			10_000
		)
		// The unrelated control process was never touched.
		expect(await alive(control)).toBe(true)
	}, 20_000)

	it('a PID reused by an unrelated process is never signalled', async () => {
		const root = await freshRoot()
		const owner = new CleanupOwner({
			owns: runRootMatcher(root),
			termGraceMs: 1500
		})
		const control = controlSleeper()
		// A ledger entry whose recorded start identity no longer (or
		// never) matches: the live PID belongs to someone else now.
		owner.registerProcess(control, 'stale entry', { startTime: '1', pgid: 1 })

		const failures = await owner.teardown()

		expect(failures).toEqual([])
		expect(await alive(control)).toBe(true)
		expect(existsSync(root)).toBe(true)
		await rm(root, { recursive: true, force: true })
	}, 20_000)

	it('an owned listener that never closes fails the run instead of warning', async () => {
		const root = await freshRoot()
		const owner = new CleanupOwner({
			owns: runRootMatcher(root),
			termGraceMs: 1500
		})
		const { server, port } = await freeListener()
		owner.registerPort(port, 'leaking listener')
		owner.registerPath(root, 'run root')

		const failures = await owner.teardown()

		expect(
			failures.some(
				(f) => f.includes(`:${port}`) && f.includes('still accepting')
			)
		).toBe(true)
		expect(existsSync(root)).toBe(false)

		const closed = Promise.withResolvers<void>()
		server.close(() => closed.resolve())
		server.closeAllConnections()
		await closed.promise
	}, 20_000)
})

describe('carriesRunRuntime', () => {
	const pg0 = '/run/root/ava-data/memory/hindsight/pg0'

	it('claims only this run’s supervised child', () => {
		expect(
			carriesRunRuntime(
				{ HINDSIGHT_API_WORKER_ID: 'ava-local', PG0_HOME: pg0 },
				pg0
			)
		).toBe(true)
	})

	it('leaves another ava’s runtime alone', () => {
		expect(
			carriesRunRuntime(
				{
					HINDSIGHT_API_WORKER_ID: 'ava-local',
					PG0_HOME: '/home/dev/ava/memory/hindsight/pg0'
				},
				pg0
			)
		).toBe(false)
		expect(
			carriesRunRuntime({ HINDSIGHT_API_WORKER_ID: 'ava-local' }, pg0)
		).toBe(false)
	})
})

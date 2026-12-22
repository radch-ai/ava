/**
 * Ava supervisor for the acceptance runner: builds nothing itself —
 * run.ts builds the tagged binary directly. Starts that binary with a
 * controlled environment, tracks its real PID identity, and reports
 * unexpected exits so the runner can clean up recorded
 * Hindsight/PostgreSQL descendants independently.
 */

import { type ChildProcess, spawn } from 'node:child_process'
import { mkdir, open } from 'node:fs/promises'
import { dirname, join } from 'node:path'

import { carriesRunRuntime } from './installation'
import { waitForHttp } from './net'
import { type CleanupOwner, portAccepts } from './owner'
import { killIdentity, readStat, scanProcs } from './proc'

interface AvaSupervisorOptions {
	repoRoot: string
	/** bin/ava-memory-acceptance — built by the runner itself. */
	binaryPath: string
	dbPath: string
	dataDir: string
	port: number
	uiToken: string
	masterKey: string
	home: string
	tmpDir: string
	logFile: string
	owner: CleanupOwner
	onUnexpectedExit?: (info: {
		code: number | null
		signal: string | null
	}) => void
}

interface AvaStartResult {
	avaPid: number | null
}

interface AvaStopResult {
	code: number | null
	signal: string | null
	/** No ava-local Hindsight child remained after the stop. */
	childGoneAfterStop: boolean
	timedOut: boolean
}

/** Processes started by ava as this run's supervised local runtime. */
async function findAvaLocalChildren(
	pg0Home: string
): Promise<{ pid: number; startTime: string; pgid: number }[]> {
	const procs = await scanProcs()
	return procs
		.filter((p) => carriesRunRuntime(p.environ, pg0Home))
		.map((p) => ({ pid: p.pid, startTime: p.startTime, pgid: p.pgid }))
}

export class AvaSupervisor {
	private readonly options: AvaSupervisorOptions
	proc: ChildProcess | null = null
	avaPid: number | null = null
	avaStartTime = ''
	exitCode: number | null = null
	exitSignal: string | null = null
	private intendedStop = false
	private exited = false
	private exitWaiters: (() => void)[] = []

	constructor(options: AvaSupervisorOptions) {
		this.options = options
	}

	get running(): boolean {
		return this.proc !== null && !this.exited
	}

	get exitedUnexpectedly(): boolean {
		return this.exited && !this.intendedStop
	}

	/** Resolves when the supervised ava process has exited. */
	waitExited(): Promise<void> {
		if (this.exited) return Promise.resolve()
		const { promise, resolve } = Promise.withResolvers<void>()
		this.exitWaiters.push(resolve)
		return promise
	}

	async start(): Promise<AvaStartResult> {
		if (this.running) throw new Error('ava supervisor already started')
		await mkdir(dirname(this.options.logFile), { recursive: true })
		const logFd = await open(this.options.logFile, 'a')
		const env: Record<string, string> = {
			PATH: process.env.PATH ?? '/usr/local/bin:/usr/bin:/bin',
			HOME: this.options.home,
			TMPDIR: this.options.tmpDir,
			TZ: 'UTC',
			NO_COLOR: '1',
			AVA_ADDR: `127.0.0.1:${this.options.port}`,
			AVA_DB: this.options.dbPath,
			AVA_DATA_DIR: this.options.dataDir,
			AVA_UI_TOKEN: this.options.uiToken,
			AVA_SECRETS_MASTER_KEY: this.options.masterKey,
			// Set-but-empty disables the models.dev refresh: the embedded
			// snapshot is enough and no unrelated network call happens.
			AVA_MODEL_CATALOG_URL: '',
			AVA_LOG_LEVEL: 'info'
		}
		const proc = spawn(this.options.binaryPath, ['serve'], {
			cwd: this.options.repoRoot,
			env,
			stdio: ['ignore', logFd.fd, logFd.fd]
		})
		// The child owns dup'd descriptors; the parent copy would
		// otherwise be collected as a leaked handle by the runtime.
		void logFd.close()
		this.proc = proc
		// A restart reuses this supervisor: stale identity from the
		// previous incarnation must not survive.
		this.avaPid = null
		this.avaStartTime = ''
		this.exited = false
		this.intendedStop = false
		proc.once('exit', (code, signal) => {
			this.exited = true
			this.exitCode = code
			this.exitSignal = signal
			for (const resolve of this.exitWaiters.splice(0)) resolve()
			if (!this.intendedStop) {
				this.options.onUnexpectedExit?.({ code, signal })
			}
		})
		// Direct child of this runner: its PID is ava. The start
		// identity still comes from /proc, not from spawn bookkeeping.
		const identityDeadline = Date.now() + 10_000
		let stat = await readStat(proc.pid as number)
		while (stat === null && !this.exited && Date.now() < identityDeadline) {
			await new Promise((resolve) => setTimeout(resolve, 100))
			stat = await readStat(proc.pid as number)
		}
		if (stat) {
			this.avaPid = proc.pid as number
			this.avaStartTime = stat.startTime
			this.options.owner.registerProcess(this.avaPid, 'ava acceptance binary', {
				startTime: stat.startTime,
				pgid: stat.pgid
			})
		}

		const origin = `http://127.0.0.1:${this.options.port}`
		const healthy = await waitForHttp(`${origin}/api/auth/exchange`, 120_000, {
			init: {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ token: this.options.uiToken })
			}
		})
		if (!healthy) {
			throw new Error(
				`ava did not become healthy on ${origin} (see ${this.options.logFile})`
			)
		}
		// The readiness probe carried the UI token: the listener that
		// answered must still be this run's child, not a foreign process
		// that took the independently allocated port.
		if (
			this.proc === null ||
			this.proc.exitCode !== null ||
			this.proc.signalCode !== null
		) {
			throw new Error(
				`ava exited before answering on ${origin} (see ${this.options.logFile})`
			)
		}
		return { avaPid: this.avaPid }
	}

	/**
	 * Graceful stop: TERM the ava identity, wait for exit, and verify
	 * ava really stopped its managed Hindsight child before answering.
	 */
	async stop(): Promise<AvaStopResult> {
		this.intendedStop = true
		// 1. Ask ava itself to drain; it owns the listener.
		if (this.avaPid !== null && this.avaStartTime !== '') {
			await killIdentity(this.avaPid, this.avaStartTime, 'SIGTERM')
		} else if (this.proc) {
			this.proc.kill('SIGTERM')
		}
		// 2. Wait for that identity to disappear, then hard-stop it.
		let timedOut = false
		if (this.avaPid !== null && this.avaStartTime !== '') {
			const gone = async (): Promise<boolean> => {
				const stat = await readStat(this.avaPid as number)
				return stat === null || stat.startTime !== this.avaStartTime
			}
			const deadline = Date.now() + 75_000
			while (!(await gone()) && Date.now() < deadline) {
				await new Promise((resolve) => setTimeout(resolve, 250))
			}
			if (!(await gone())) {
				timedOut = true
				await killIdentity(this.avaPid, this.avaStartTime, 'SIGKILL')
				const killDeadline = Date.now() + 10_000
				while (!(await gone()) && Date.now() < killDeadline) {
					await new Promise((resolve) => setTimeout(resolve, 200))
				}
			}
		}
		// 3. Fallback for a start whose identity was never read: stop
		//    the child through Node and wait for the exit event.
		if (this.proc && !this.exited) {
			this.proc.kill('SIGTERM')
			await Promise.race([
				this.waitExited(),
				new Promise((resolve) => setTimeout(resolve, 10_000))
			])
			if (!this.exited) {
				this.proc.kill('SIGKILL')
				await Promise.race([
					this.waitExited(),
					new Promise((resolve) => setTimeout(resolve, 5_000))
				])
			}
		}
		// 4. Sweep the managed runtime children ourselves: a hard-stopped
		//    ava never ran its own CloseMemory, and the next owner must
		//    not race a live child over the same state. Only this run's
		//    state directory binds: a developer's own local runtime
		//    carries the same worker marker and must survive.
		const pg0Home = join(this.options.dataDir, 'memory', 'hindsight', 'pg0')
		let children = await findAvaLocalChildren(pg0Home)
		for (const child of children) {
			await killIdentity(child.pid, child.startTime, 'SIGTERM')
		}
		const drainDeadline = Date.now() + 45_000
		while (children.length > 0 && Date.now() < drainDeadline) {
			await new Promise((resolve) => setTimeout(resolve, 500))
			children = await findAvaLocalChildren(pg0Home)
		}
		for (const child of children) {
			await killIdentity(child.pid, child.startTime, 'SIGKILL')
		}
		const killDeadline = Date.now() + 10_000
		while (children.length > 0 && Date.now() < killDeadline) {
			await new Promise((resolve) => setTimeout(resolve, 300))
			children = await findAvaLocalChildren(pg0Home)
		}
		return {
			code: this.exitCode,
			signal: this.exitSignal,
			childGoneAfterStop: children.length === 0,
			timedOut
		}
	}

	/** Stop + verified child teardown + fresh start on the same state. */
	async restart(): Promise<AvaStopResult & { restarted: boolean }> {
		const stop = await this.stop()
		// The process may be gone before the kernel released its
		// listener; a fresh start against a still-bound address is a
		// fatal bind race.
		const deadline = Date.now() + 90_000
		while ((await portAccepts(this.options.port)) && Date.now() < deadline) {
			await new Promise((resolve) => setTimeout(resolve, 250))
		}
		if (await portAccepts(this.options.port)) {
			throw new Error(
				`ava did not release 127.0.0.1:${this.options.port} after shutdown`
			)
		}
		await this.start()
		return { ...stop, restarted: this.running }
	}
}

/**
 * Seed the dummy provider row and its declared model through ava's
 * real provider API, authenticating with the same UI token exchange
 * the browser uses.
 */
export async function seedDummyProvider(
	backendOrigin: string,
	uiToken: string,
	providerOrigin: string,
	providerKey: string,
	modelId: string,
	providerName: string
): Promise<string> {
	const exchange = await fetch(`${backendOrigin}/api/auth/exchange`, {
		method: 'POST',
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify({ token: uiToken })
	})
	if (!exchange.ok) throw new Error(`auth exchange failed: ${exchange.status}`)
	const cookie = exchange.headers
		.getSetCookie()
		.map((entry) => entry.split(';')[0])
		.join('; ')
	const create = await fetch(`${backendOrigin}/api/providers`, {
		method: 'POST',
		headers: { cookie, 'content-type': 'application/json' },
		body: JSON.stringify({
			name: providerName,
			baseUrl: `${providerOrigin}/v1`,
			apiKey: providerKey
		})
	})
	if (create.status !== 201) {
		throw new Error(
			`provider create failed: ${create.status} ${await create.text()}`
		)
	}
	const created = (await create.json()) as { id: string }
	const patch = await fetch(`${backendOrigin}/api/providers/${created.id}`, {
		method: 'PATCH',
		headers: { cookie, 'content-type': 'application/json' },
		body: JSON.stringify({ models: [{ id: modelId }] })
	})
	if (patch.status !== 200) {
		throw new Error(
			`provider model declare failed: ${patch.status} ${await patch.text()}`
		)
	}
	return created.id
}

/**
 * Private UI for the acceptance run: builds once with the existing
 * package scripts (`bun run build`, which regenerates wire types via
 * the root typegen) and serves the preview on an ephemeral loopback
 * origin with mocks explicitly disabled. The dev/preview proxy sends
 * same-origin /api traffic to ava's AVA_ADDR, so both sides share one
 * backend address.
 */

import { type ChildProcess, spawn } from 'node:child_process'
import { mkdir, open } from 'node:fs/promises'
import { dirname, join } from 'node:path'

import { waitForHttp } from './net'
import type { CleanupOwner } from './owner'
import { readStat } from './proc'

interface UiAppOptions {
	repoRoot: string
	uiDir: string
	backendPort: number
	port: number
	logFile: string
	owner: CleanupOwner
}

async function run(
	command: string,
	args: string[],
	options: { cwd: string; env: Record<string, string>; logFile: string }
): Promise<{ code: number | null; error?: string }> {
	const { promise, resolve } = Promise.withResolvers<{
		code: number | null
		error?: string
	}>()
	await mkdir(dirname(options.logFile), { recursive: true })
	const logFd = await open(options.logFile, 'a')
	const proc = spawn(command, args, {
		cwd: options.cwd,
		env: options.env,
		stdio: ['ignore', logFd.fd, logFd.fd]
	})
	proc.once('exit', (code) => {
		void logFd.close()
		resolve({ code })
	})
	proc.once('error', (err) => {
		void logFd.close()
		resolve({
			code: null,
			error: err instanceof Error ? err.message : String(err)
		})
	})
	return promise
}

export class UiApp {
	private readonly options: UiAppOptions
	private proc: ChildProcess | null = null
	origin = ''

	constructor(options: UiAppOptions) {
		this.options = options
	}

	private get env(): Record<string, string> {
		// The preview proxy reads AVA_ADDR from its environment; mocks
		// are explicitly off for the real journey. Inherited AVA_*/VITE_*
		// values (the developer's own secrets/config) are dropped.
		const inherited = Object.fromEntries(
			Object.entries(process.env).filter(
				([key]) => !key.startsWith('AVA_') && !key.startsWith('VITE_')
			)
		) as Record<string, string>
		return {
			...inherited,
			AVA_ADDR: `127.0.0.1:${this.options.backendPort}`,
			VITE_USE_MOCKS: 'false',
			NO_COLOR: '1'
		}
	}

	/** `bun run build` — existing package script, includes typegen. */
	async build(): Promise<void> {
		const { code, error } = await run('bun', ['run', 'build'], {
			cwd: this.options.uiDir,
			env: this.env,
			logFile: this.options.logFile
		})
		if (code !== 0) {
			throw new Error(
				`UI build failed (${error ?? `exit ${code}`}); see ${this.options.logFile}`
			)
		}
	}

	async start(): Promise<string> {
		if (this.proc) throw new Error('UI preview already started')
		this.origin = `http://127.0.0.1:${this.options.port}`
		await mkdir(dirname(this.options.logFile), { recursive: true })
		const logFd = await open(this.options.logFile, 'a')
		const proc = spawn(
			'bun',
			[
				'run',
				'preview',
				'--',
				'--host',
				'127.0.0.1',
				'--port',
				String(this.options.port),
				'--strictPort'
			],
			{
				cwd: this.options.uiDir,
				env: this.env,
				detached: true,
				stdio: ['ignore', logFd.fd, logFd.fd]
			}
		)
		// The child owns dup'd descriptors; close the parent copy.
		void logFd.close()
		this.proc = proc
		const previewStat = await readStat(proc.pid as number)
		this.options.owner.registerProcess(
			proc.pid as number,
			'UI preview server',
			previewStat
				? { startTime: previewStat.startTime, pgid: previewStat.pgid }
				: undefined
		)
		this.options.owner.registerPort(this.options.port, 'UI preview server')
		const ready = await waitForHttp(`${this.origin}/`, 120_000)
		if (!ready) {
			throw new Error(`UI preview did not become healthy on ${this.origin}`)
		}
		return this.origin
	}

	async stop(): Promise<void> {
		const proc = this.proc
		if (!proc || proc.exitCode !== null || proc.signalCode !== null) {
			this.proc = null
			return
		}
		try {
			proc.kill('SIGTERM')
		} catch {
			// already gone
		}
		const deadline = Date.now() + 30_000
		while (Date.now() < deadline) {
			if (proc.exitCode !== null || proc.signalCode !== null) break
			await new Promise((resolve) => setTimeout(resolve, 250))
		}
		if (proc.exitCode === null && proc.signalCode === null) {
			try {
				proc.kill('SIGKILL')
			} catch {
				// gone racing us
			}
		}
		this.proc = null
	}
}

/** Playwright's executable shim — the same Node entry `bun run test:e2e` uses. */
export function playwrightBinPath(uiDir: string): string {
	return join(uiDir, 'node_modules', '.bin', 'playwright')
}

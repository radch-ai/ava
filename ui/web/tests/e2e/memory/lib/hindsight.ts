/**
 * Independent External-HTTP Hindsight fixtures.
 *
 * The same genuinely installed executable ava provisioned is started
 * here as separately owned loopback servers — one explicitly keyless
 * (the locked release's default tenant extension performs no
 * authentication), one requiring the known test tenant key through
 * ApiKeyTenantExtension. No managed database, lock, or state is shared
 * with ava's supervised child: HOME, PG0_HOME, and PG0_INSTALLATION_DIR
 * live under the run root's external-state tree.
 */

import { type ChildProcess, spawn } from 'node:child_process'
import { mkdir, open } from 'node:fs/promises'
import { dirname } from 'node:path'

import { waitForHttp } from './net'
import { groupMembers, killIdentity, readStat } from './proc'

type ExternalMode = 'keyless' | 'protected'

interface ExternalHindsightOptions {
	/** Installed hindsight-api entrypoint (from the run's own receipt). */
	entrypoint: string
	mode: ExternalMode
	port: number
	/** <runRoot>/external-state/<mode> */
	stateDir: string
	tmpDir: string
	/** Required for the protected fixture only. */
	apiKey?: string
	/** apiKey is omitted for a keyless LLM endpoint. */
	llm: { baseUrl: string; model: string; provider: string; apiKey?: string }
	logFile: string
}

export interface ExternalHindsight {
	mode: ExternalMode
	origin: string
	pid: number
	startTime: string
	pgid: number
	proc: ChildProcess
}

interface ExternalStopResult {
	exited: boolean
	groupGone: boolean
}

/** Start one fixture in the foreground and wait for HTTP readiness. */
export async function startExternalHindsight(
	options: ExternalHindsightOptions
): Promise<ExternalHindsight> {
	for (const dir of [
		options.stateDir,
		`${options.stateDir}/home`,
		`${options.stateDir}/pg0`,
		`${options.stateDir}/pg0-installation`
	]) {
		await mkdir(dir, { recursive: true, mode: 0o700 })
	}
	await mkdir(dirname(options.logFile), { recursive: true })
	const logFd = await open(options.logFile, 'a')

	const env: Record<string, string> = {
		PATH: process.env.PATH ?? '/usr/local/bin:/usr/bin:/bin',
		HOME: `${options.stateDir}/home`,
		TMPDIR: options.tmpDir,
		TZ: 'UTC',
		HINDSIGHT_API_HOST: '127.0.0.1',
		HINDSIGHT_API_PORT: String(options.port),
		HINDSIGHT_API_WORKER_ID: `ava-acceptance-${options.mode}`,
		HINDSIGHT_API_DATABASE_URL: 'pg0://ava',
		PG0_HOME: `${options.stateDir}/pg0`,
		PG0_INSTALLATION_DIR: `${options.stateDir}/pg0-installation`,
		HINDSIGHT_API_MCP_ENABLED: 'false',
		HINDSIGHT_API_LLM_PROVIDER: options.llm.provider,
		HINDSIGHT_API_LLM_MODEL: options.llm.model,
		HINDSIGHT_API_LLM_BASE_URL: options.llm.baseUrl
	}
	if (options.llm.apiKey !== undefined) {
		env.HINDSIGHT_API_LLM_API_KEY = options.llm.apiKey
	}
	if (options.mode === 'protected') {
		if (!options.apiKey)
			throw new Error('protected fixture requires a tenant key')
		env.HINDSIGHT_API_TENANT_EXTENSION =
			'hindsight_api.extensions.builtin.tenant:ApiKeyTenantExtension'
		env.HINDSIGHT_API_TENANT_API_KEY = options.apiKey
	}

	const origin = `http://127.0.0.1:${options.port}`
	const proc = spawn(options.entrypoint, [], {
		cwd: options.stateDir,
		env,
		detached: true,
		stdio: ['ignore', logFd.fd, logFd.fd]
	})
	// The child owns dup'd descriptors; close the parent copy.
	void logFd.close()
	const pid = proc.pid as number
	const stat = await readStat(pid)
	if (!stat) throw new Error('external fixture exited before identity capture')

	// First start of a fresh HOME may fetch packaged model weights; the
	// ceiling stays well below the managed runtime's startup budget.
	const ready = await waitForHttp(`${origin}/version`, 10 * 60_000, {
		init: {
			headers:
				options.mode === 'protected' && options.apiKey
					? { authorization: `Bearer ${options.apiKey}` }
					: {}
		},
		accept: (status) => status === 200
	})
	if (!ready) {
		proc.kill('SIGKILL')
		throw new Error(
			`external ${options.mode} Hindsight fixture did not become ready on ${origin}`
		)
	}
	return {
		mode: options.mode,
		origin,
		pid,
		startTime: stat.startTime,
		pgid: stat.pgid,
		proc
	}
}

/**
 * Stop one fixture gracefully — its real SIGTERM handler stops the
 * embedded pg0 — then verify the group is gone. Never signals beyond
 * the recorded identity.
 */
export async function stopExternalHindsight(
	fixture: ExternalHindsight
): Promise<ExternalStopResult> {
	try {
		fixture.proc.kill('SIGTERM')
	} catch {
		// already gone
	}
	const deadline = Date.now() + 60_000
	while (Date.now() < deadline) {
		const stat = await readStat(fixture.pid)
		if (stat === null || stat.startTime !== fixture.startTime) break
		if (fixture.proc.exitCode !== null || fixture.proc.signalCode !== null)
			break
		await new Promise((resolve) => setTimeout(resolve, 250))
	}
	const stat = await readStat(fixture.pid)
	let exited = stat === null || stat.startTime !== fixture.startTime
	if (!exited) {
		try {
			process.kill(fixture.pid, 'SIGKILL')
		} catch {
			// gone racing us
		}
		const killDeadline = Date.now() + 10_000
		while (Date.now() < killDeadline) {
			const after = await readStat(fixture.pid)
			if (after === null || after.startTime !== fixture.startTime) break
			await new Promise((resolve) => setTimeout(resolve, 100))
		}
		const after = await readStat(fixture.pid)
		// The verdict is the observation, never the attempt.
		exited = after === null || after.startTime !== fixture.startTime
	}
	const sweepDeadline = Date.now() + 10_000
	let groupGone = false
	while (Date.now() < sweepDeadline) {
		const members = await groupMembers(fixture.pgid)
		const lingering = members.filter((m) => m.pid !== process.pid)
		if (lingering.length === 0) {
			groupGone = true
			break
		}
		for (const member of lingering) {
			// Identity-checked like every other signal in the suite.
			await killIdentity(member.pid, member.startTime, 'SIGTERM')
		}
		await new Promise((resolve) => setTimeout(resolve, 500))
	}
	return { exited, groupGone }
}

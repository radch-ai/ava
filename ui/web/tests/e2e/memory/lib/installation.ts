/**
 * Direct disk observations of ava's owned installation and its
 * supervised child — test-code inspection only, no production
 * inspection API. Package versions come from the environment's own
 * interpreter via importlib.metadata, not from receipt fields alone.
 */

import { spawn } from 'node:child_process'
import { readdir, readFile, readlink, stat } from 'node:fs/promises'
import { join } from 'node:path'

import { listPids, scanProcs } from './proc'

interface InstallationSnapshot {
	installRoot: string
	/** Receipt version, or null when nothing is installed/owned yet. */
	receiptVersion: string | null
	entrypoint: string | null
	/** Version directories present under versions/. */
	versions: string[]
	/** importlib.metadata answer for the receipt's environment. */
	packageVersion: string | null
	/** Provisioning marker still present (interrupted install). */
	markerPresent: boolean
	/** Update backup directory still present (failed/interrupted update). */
	backupDirPresent: boolean
}

/** The default installation root the Memory page prefills. */
export function installRootFor(dataDir: string): string {
	return join(dataDir, 'runtimes', 'hindsight')
}

async function readReceipt(
	dataDir: string
): Promise<{ version: string; entrypoint: string } | null> {
	const dir = join(dataDir, 'memory', 'receipts')
	let entries: string[]
	try {
		entries = await readdir(dir)
	} catch {
		return null
	}
	for (const entry of entries) {
		if (!entry.endsWith('.json')) continue
		try {
			const raw = JSON.parse(await readFile(join(dir, entry), 'utf8')) as {
				version?: string
				entrypoint?: string
			}
			if (
				typeof raw.version === 'string' &&
				typeof raw.entrypoint === 'string'
			) {
				return { version: raw.version, entrypoint: raw.entrypoint }
			}
		} catch {
			// malformed receipt file — ignore, snapshot reports absence
		}
	}
	return null
}

/** `importlib.metadata.version('hindsight-api')` in the venv's python. */
async function importlibVersion(
	installRoot: string,
	version: string
): Promise<string | null> {
	const python = join(installRoot, 'versions', version, 'venv', 'bin', 'python')
	try {
		await stat(python)
	} catch {
		return null
	}
	const { promise, resolve } = Promise.withResolvers<string | null>()
	const proc = spawn(
		python,
		[
			'-c',
			"from importlib.metadata import version; print(version('hindsight-api'))"
		],
		{ cwd: installRoot, env: { PATH: process.env.PATH ?? '/usr/bin:/bin' } }
	)
	let out = ''
	proc.stdout?.on('data', (chunk: Buffer) => {
		out += chunk.toString('utf8')
	})
	const timer = setTimeout(() => proc.kill('SIGKILL'), 120_000)
	proc.once('exit', () => {
		clearTimeout(timer)
		resolve(out.trim() || null)
	})
	proc.once('error', () => {
		clearTimeout(timer)
		resolve(null)
	})
	return promise
}

export async function inspectInstallation(
	dataDir: string
): Promise<InstallationSnapshot> {
	const installRoot = installRootFor(dataDir)
	const receipt = await readReceipt(dataDir)
	let versions: string[] = []
	try {
		versions = (await readdir(join(installRoot, 'versions'))).sort()
	} catch {
		versions = []
	}
	const packageVersion = receipt
		? await importlibVersion(installRoot, receipt.version)
		: null
	let markerPresent = false
	try {
		await stat(join(installRoot, '.ava-provisioning'))
		markerPresent = true
	} catch {
		markerPresent = false
	}
	let backupDirPresent = false
	try {
		await stat(join(dataDir, 'memory', 'hindsight', 'pg0-backup'))
		backupDirPresent = true
	} catch {
		backupDirPresent = false
	}
	return {
		installRoot,
		receiptVersion: receipt?.version ?? null,
		entrypoint: receipt?.entrypoint ?? null,
		versions,
		packageVersion,
		markerPresent,
		backupDirPresent
	}
}

export interface AvaChildObservation {
	pid: number
	ppid: number
	pgid: number
	startTime: string
	/** Process cwd is ava's managed runtime state directory. */
	cwdOk: boolean
	exeUnderInstallRoot: boolean
	/** e.g. '1.2.3' parsed from the running executable's path. */
	exeVersionDir: string | null
	llmBaseUrlOk: boolean
	llmModelOk: boolean
	llmProviderOk: boolean
	llmKeyOk: boolean
	dbUrlOk: boolean
	/** ava's own secrets (UI token, master key, DB path) not inherited. */
	secretsAbsent: boolean
}

export interface AvaChildExpectations {
	installRoot: string
	stateDir: string
	llmBaseUrl: string
	llmModel: string
	llmProvider: string
	llmApiKey: string
}

/**
 * True only for the supervised Hindsight child of THIS run. The worker
 * marker alone would also match a developer's own local memory
 * runtime; PG0_HOME is the exact state-directory binding ava passes.
 */
export function carriesRunRuntime(
	environ: Record<string, string>,
	pg0Home: string
): boolean {
	return (
		environ.HINDSIGHT_API_WORKER_ID === 'ava-local' &&
		environ.PG0_HOME === pg0Home
	)
}

/** Processes ava started for its managed runtime (supervisor + workers). */
export async function observeAvaChildren(
	expect: AvaChildExpectations
): Promise<AvaChildObservation[]> {
	const procs = await scanProcs()
	const observations: AvaChildObservation[] = []
	for (const proc of procs) {
		if (!carriesRunRuntime(proc.environ, join(expect.stateDir, 'pg0'))) continue
		const versionMatch = /\/versions\/([^/]+)\//.exec(proc.exe)
		observations.push({
			pid: proc.pid,
			ppid: proc.ppid,
			pgid: proc.pgid,
			startTime: proc.startTime,
			cwdOk: proc.cwd === expect.stateDir,
			exeUnderInstallRoot: proc.exe.startsWith(expect.installRoot),
			exeVersionDir: versionMatch ? versionMatch[1] : null,
			llmBaseUrlOk:
				proc.environ.HINDSIGHT_API_LLM_BASE_URL === expect.llmBaseUrl,
			llmModelOk: proc.environ.HINDSIGHT_API_LLM_MODEL === expect.llmModel,
			llmProviderOk:
				proc.environ.HINDSIGHT_API_LLM_PROVIDER === expect.llmProvider,
			llmKeyOk: proc.environ.HINDSIGHT_API_LLM_API_KEY === expect.llmApiKey,
			dbUrlOk: proc.environ.HINDSIGHT_API_DATABASE_URL === 'pg0://ava',
			secretsAbsent: !(
				'AVA_UI_TOKEN' in proc.environ ||
				'AVA_SECRETS_MASTER_KEY' in proc.environ ||
				'AVA_DB' in proc.environ ||
				'AVA_ADDR' in proc.environ
			)
		})
	}
	return observations
}

/**
 * Processes holding the runtime state lock. Exactly one ava process may
 * own a runtime state directory; a second owner would mean a duplicate
 * runtime regardless of how its workers were reparented.
 */
export async function observeRuntimeLockHolders(
	lockPath: string
): Promise<number> {
	const pids = await listPids()
	const holders = new Set<number>()
	await Promise.all(
		pids.map(async (pid) => {
			let fds: string[]
			try {
				fds = await readdir(`/proc/${pid}/fd`)
			} catch {
				return
			}
			for (const fd of fds) {
				try {
					if ((await readlink(`/proc/${pid}/fd/${fd}`)) === lockPath) {
						holders.add(pid)
						return
					}
				} catch {
					// fd closed while scanning
				}
			}
		})
	)
	return holders.size
}

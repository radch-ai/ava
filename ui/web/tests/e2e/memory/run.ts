#!/usr/bin/env bun
/**
 * Memory runtime acceptance orchestrator.
 *
 * Invoked from the repository root (typically through
 * `just memory-acceptance`):
 *
 *     bun ui/web/tests/e2e/memory/run.ts
 *
 * Owns one unique OS-temp run root, fresh credentials, the tagged
 * binary build (sqlc + `go build -tags dev,memoryacceptance`), the
 * isolated backend, a private UI on an ephemeral origin, the
 * dedicated Playwright journey, and the private vault-audit
 * checkpoints (the tagged Go test in the backend subtree). Teardown —
 * normal, failed, cancelled (SIGINT/SIGTERM), or after an unexpected
 * ava exit — is independent of ava's own cleanup and leaks fail the
 * run.
 */

import { spawn, spawnSync } from 'node:child_process'
import { constants, existsSync, readdirSync, readFileSync } from 'node:fs'
import {
	access,
	mkdir,
	mkdtemp,
	open,
	rm,
	stat,
	writeFile
} from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { runVaultAudit } from './lib/audit'
import { AvaSupervisor } from './lib/ava'
import { ControlServer } from './lib/control'
import {
	type ExternalHindsight,
	startExternalHindsight,
	stopExternalHindsight
} from './lib/hindsight'
import {
	type AvaChildExpectations,
	inspectInstallation,
	installRootFor,
	observeAvaChildren,
	observeRuntimeLockHolders
} from './lib/installation'
import { freePort } from './lib/net'
import { CleanupOwner, portAccepts, watchOwned } from './lib/owner'
import { readStat, runRootMatcher } from './lib/proc'
import {
	clearRollbackFixture,
	injectFailingLauncher,
	type RollbackFixture,
	rollbackOutcome
} from './lib/rollback'
import { freshMasterKey, freshToken } from './lib/secrets'
import { playwrightBinPath, UiApp } from './lib/ui'

const EXIT_JOURNEY_FAILED = 1
const EXIT_HARNESS_FAILED = 2
const EXIT_CLEANUP_LEAKED = 3

interface RunPaths {
	runRoot: string
	db: string
	data: string
	keylessState: string
	protectedState: string
	home: string
	tmp: string
	artifacts: string
	playwrightOut: string
}

interface Credentials {
	masterKey: string
	uiToken: string
	tenantKey: string
	controlToken: string
}

export interface DevPair {
	baseUrl: string
	/** AVA_DEV_*_API_KEY, forwarded to ava unchanged. */
	apiKey: string
	/** AVA_DEV_*_MODEL when set; '' = the first model the provider lists. */
	model: string
}

/** The AVA_DEV_* values the `-tags dev` boot seeds; see devSeeds(). */
export interface DevSeeds {
	openai: DevPair
	anthropic: DevPair
}

export interface DevProvider {
	pair: keyof DevSeeds
	name: string
	protocol: string
	modelVar: string
}

export interface ProviderRow {
	id: string
	name: string
	baseUrl: string
	protocol: string
}

export interface PlaywrightRun {
	uiOrigin: string
	controlOrigin: string
	controlToken: string
	artifacts: string
	tenantKey: string
	uiToken: string
}

export interface PlaywrightJourney {
	provider: string
	providerId: string
	model: string
}

function fail(message: string): never {
	console.error(`[memory-acceptance] ${message}`)
	process.exit(EXIT_HARNESS_FAILED)
}

/** Sanitized tail of a run log, for failure diagnostics only. */
export function sanitizedLogTail(
	logFile: string,
	creds: Credentials,
	seeds: DevSeeds,
	lines = 40
): string {
	try {
		let out = readFileSync(logFile, 'utf8').split('\n').slice(-lines).join('\n')
		for (const secret of [
			creds.masterKey,
			creds.uiToken,
			creds.tenantKey,
			creds.controlToken,
			seeds.openai.apiKey,
			seeds.anthropic.apiKey
		]) {
			if (secret) out = out.split(secret).join('[redacted]')
		}
		return out
	} catch {
		return '(log unavailable)'
	}
}

/**
 * Raw tail of a build log for failure diagnostics. Build tools never
 * receive this run's credentials: AVA_* is stripped from their environment
 * in buildBinary, and the keys minted for the servers under test are
 * passed only to those servers, so no redaction applies.
 */
function tailOf(logFile: string, lines = 30): string {
	try {
		return readFileSync(logFile, 'utf8').split('\n').slice(-lines).join('\n')
	} catch {
		return '(log unavailable)'
	}
}

function repoRootFromCwd(): string {
	const cwd = process.cwd()
	for (const required of ['justfile', 'ui/web/package.json', 'cmd/ava']) {
		if (!existsSync(join(cwd, required))) {
			fail(
				`must run from the repository root (missing ${required}); invoke via 'just memory-acceptance'`
			)
		}
	}
	return cwd
}

/** The OS temp parent must support private dirs AND execution. */
async function validateOsTempParent(): Promise<string> {
	const parent = resolve(tmpdir())
	const probe = join(
		parent,
		`ava-memory-acceptance-probe-${Date.now().toString(36)}-${freshToken().slice(0, 8)}`
	)
	await mkdir(probe, { recursive: true, mode: 0o700 })
	try {
		const script = join(probe, 'exec-probe.sh')
		await writeFile(script, '#!/bin/sh\nexit 0\n', { mode: 0o700 })
		await access(script, constants.X_OK)
		const result = spawnSync(script, [], { timeout: 10_000 })
		if (result.status !== 0) {
			fail(
				`OS temp directory ${parent} cannot execute runtime files — refusing to relocate the installation elsewhere`
			)
		}
	} finally {
		await rm(probe, { recursive: true, force: true })
	}
	return parent
}

async function createRunPaths(parent: string): Promise<RunPaths> {
	// Exclusive creation: a pre-existing path can never be adopted.
	const runRoot = await mkdtemp(join(parent, 'ava-memory-acceptance-'))
	const rootInfo = await stat(runRoot)
	if ((rootInfo.mode & 0o077) !== 0) {
		throw new Error(
			`run root ${runRoot} is not private (mode ${(rootInfo.mode & 0o777).toString(8)})`
		)
	}
	const paths: RunPaths = {
		runRoot,
		db: join(runRoot, 'ava.sqlite'),
		data: join(runRoot, 'ava-data'),
		keylessState: join(runRoot, 'external-state', 'keyless'),
		protectedState: join(runRoot, 'external-state', 'protected'),
		home: join(runRoot, 'home'),
		tmp: join(runRoot, 'tmp'),
		artifacts: join(runRoot, 'artifacts'),
		playwrightOut: join(runRoot, 'artifacts', 'playwright')
	}
	for (const dir of [
		paths.data,
		paths.keylessState,
		paths.protectedState,
		paths.home,
		paths.tmp,
		paths.artifacts
	]) {
		await mkdir(dir, { recursive: true, mode: 0o700 })
	}
	await mkdir(paths.playwrightOut, { recursive: true, mode: 0o700 })
	return paths
}

/** Build the tagged binary: regenerate the sqlc layer, then go build. */
async function buildBinary(repoRoot: string, logFile: string): Promise<void> {
	await mkdir(join(repoRoot, 'bin'), { recursive: true })
	await mkdir(dirname(logFile), { recursive: true })
	const logFd = await open(logFile, 'a')
	const runLogged = (
		command: string,
		args: string[],
		cwd: string
	): Promise<number | null> => {
		const { promise, resolve, reject } = Promise.withResolvers<number | null>()
		const proc = spawn(command, args, {
			cwd,
			// The seeded provider keys live in this process's environment;
			// the build needs none of AVA_* and must not inherit them.
			env: {
				...Object.fromEntries(
					Object.entries(process.env).filter(([key]) => !key.startsWith('AVA_'))
				),
				NO_COLOR: '1'
			} as Record<string, string>,
			stdio: ['ignore', logFd.fd, logFd.fd]
		})
		proc.once('exit', (code) => {
			resolve(code)
		})
		proc.once('error', (err) => {
			reject(new Error(`could not run '${command}': ${err.message}`))
		})
		return promise
	}
	try {
		// The same pipeline the root build uses: the sqlc layer is
		// gitignored, so it must exist before go build can see it.
		const sqlc = await runLogged(
			'sqlc',
			['generate'],
			join(repoRoot, 'backend')
		)
		if (sqlc !== 0) {
			throw new Error(
				`'sqlc generate' failed (exit ${sqlc}); log tail:\n${tailOf(logFile)}`
			)
		}
		const build = await runLogged(
			'go',
			[
				'build',
				'-tags',
				'dev,memoryacceptance',
				'-o',
				join(repoRoot, 'bin', 'ava-memory-acceptance'),
				'./cmd/ava'
			],
			repoRoot
		)
		if (build !== 0) {
			throw new Error(
				`'go build' (tags dev,memoryacceptance) failed (exit ${build}); log tail:\n${tailOf(logFile)}`
			)
		}
	} finally {
		void logFd.close()
	}
}

function fixtureOriginPort(origin: string): number {
	return Number(new URL(origin).port)
}

let signalTeardown: Promise<string[]> | null = null

function installSignalHandlers(owner: CleanupOwner): void {
	for (const signal of ['SIGINT', 'SIGTERM'] as const) {
		process.on(signal, () => {
			console.error(
				`[memory-acceptance] ${signal} received — waiting for owned-resource teardown before exit`
			)
			if (!signalTeardown) {
				signalTeardown = owner.handleSignal(signal)
				void signalTeardown.then(() =>
					process.exit(signal === 'SIGINT' ? 130 : 143)
				)
			}
		})
	}
	// A thrown async error (a runtime-level fatal included) otherwise
	// bypasses `finally` and strands processes/state; tear down first.
	const abort = (reason: string) => {
		if (signalTeardown) return
		console.error(
			`[memory-acceptance] ${reason} — waiting for owned-resource teardown before exit`
		)
		signalTeardown = owner.teardown()
		void signalTeardown.then((failures) => {
			for (const failure of failures) {
				console.error(`[memory-acceptance] cleanup leak: ${failure}`)
			}
			process.exit(
				failures.length > 0 ? EXIT_CLEANUP_LEAKED : EXIT_HARNESS_FAILED
			)
		})
	}
	process.on('uncaughtException', (err) => {
		abort(
			`uncaught exception: ${err instanceof Error ? err.message : String(err)}`
		)
	})
	process.on('unhandledRejection', (reason) => {
		abort(
			`unhandled rejection: ${reason instanceof Error ? reason.message : String(reason)}`
		)
	})
}

const PLAYWRIGHT_LLM_CREDENTIAL_ENV_KEYS: Record<string, true> = {
	OPENAI_API_KEY: true,
	ANTHROPIC_API_KEY: true,
	ANTHROPIC_AUTH_TOKEN: true,
	HINDSIGHT_API_LLM_API_KEY: true
}

/**
 * The journey's environment: inherited non-ava/non-vite values excluding
 * ambient LLM credentials, plus the explicit runner inputs and only the
 * chosen provider's name/id and model — never an AVA_DEV_* value.
 */
export function playwrightEnv(
	parent: Record<string, string | undefined>,
	run: PlaywrightRun,
	journey: PlaywrightJourney
): Record<string, string> {
	const inherited: Record<string, string> = {}
	for (const [key, value] of Object.entries(parent)) {
		if (
			value === undefined ||
			key.startsWith('AVA_') ||
			key.startsWith('VITE_') ||
			Object.hasOwn(PLAYWRIGHT_LLM_CREDENTIAL_ENV_KEYS, key)
		) {
			continue
		}
		inherited[key] = value
	}
	return {
		...inherited,
		AVA_MEMORY_ACC_UI_ORIGIN: run.uiOrigin,
		AVA_MEMORY_ACC_CONTROL: run.controlOrigin,
		AVA_MEMORY_ACC_CONTROL_TOKEN: run.controlToken,
		AVA_MEMORY_ACC_ARTIFACTS: run.artifacts,
		AVA_MEMORY_ACC_TENANT_KEY: run.tenantKey,
		AVA_MEMORY_ACC_PROVIDER: journey.provider,
		AVA_MEMORY_ACC_PROVIDER_ID: journey.providerId,
		AVA_MEMORY_ACC_MODEL: journey.model,
		AVA_UI_TOKEN: run.uiToken,
		NO_COLOR: '1'
	}
}

async function runPlaywright(options: {
	uiDir: string
	playwrightBin: string
	owner: CleanupOwner
	env: Record<string, string>
}): Promise<number> {
	const proc = spawn(
		options.playwrightBin,
		[
			'test',
			'-c',
			'playwright.memory.config.ts',
			'tests/e2e/memory/memory-journey.spec.ts'
		],
		{
			cwd: options.uiDir,
			env: options.env,
			stdio: ['ignore', 'inherit', 'inherit']
		}
	)
	const playwrightStat = await readStat(proc.pid as number)
	options.owner.registerProcess(
		proc.pid as number,
		'playwright journey',
		playwrightStat
			? { startTime: playwrightStat.startTime, pgid: playwrightStat.pgid }
			: undefined
	)
	options.owner.onCleanup(async () => {
		if (proc.exitCode === null && proc.signalCode === null) {
			proc.kill('SIGTERM')
			const deadline = Date.now() + 15_000
			while (
				Date.now() < deadline &&
				proc.exitCode === null &&
				proc.signalCode === null
			) {
				await new Promise((resolve) => setTimeout(resolve, 250))
			}
			if (proc.exitCode === null && proc.signalCode === null) {
				proc.kill('SIGKILL')
			}
		}
	}, 'playwright journey')
	const { promise, resolve } = Promise.withResolvers<number>()
	proc.once('exit', (code, signal) =>
		resolve(code ?? (signal ? EXIT_JOURNEY_FAILED : 0))
	)
	proc.once('error', () => resolve(EXIT_HARNESS_FAILED))
	return promise
}

/** The two providers the `-tags dev` boot seeds from AVA_DEV_*. */
const DEV_PROVIDERS: readonly DevProvider[] = [
	{
		pair: 'openai',
		name: 'Dev (OpenAI)',
		protocol: 'openai-responses',
		modelVar: 'AVA_DEV_OPENAI_MODEL'
	},
	{
		pair: 'anthropic',
		name: 'Dev (Anthropic)',
		protocol: 'anthropic',
		modelVar: 'AVA_DEV_ANTHROPIC_MODEL'
	}
]

/** Choose one of the seeded dev providers at random; no provider is preferred. */
export function pickDevProvider(
	random: () => number = Math.random
): DevProvider {
	const provider = DEV_PROVIDERS[Math.floor(random() * DEV_PROVIDERS.length)]
	if (!provider) throw new Error('no dev providers are configured')
	return provider
}

/** AVA_DEV_*_API_KEY value for a provider with no key. */
const KEYLESS_API_KEY = 'xxx'

/**
 * The AVA_DEV_* provider configuration, read before anything is built or
 * started so a missing variable or keyless key fails the run before sqlc or
 * go build. The two model overrides are optional.
 */
function devSeeds(): DevSeeds {
	const missing: string[] = []
	const keyless: string[] = []
	const required = (name: string): string => {
		const value = process.env[name] ?? ''
		if (!value) missing.push(name)
		return value
	}
	const key = (name: string): string => {
		const value = required(name)
		if (value === KEYLESS_API_KEY) keyless.push(name)
		return value
	}
	const seeds: DevSeeds = {
		openai: {
			baseUrl: required('AVA_DEV_OPENAI_BASE_URL'),
			apiKey: key('AVA_DEV_OPENAI_API_KEY'),
			model: process.env.AVA_DEV_OPENAI_MODEL ?? ''
		},
		anthropic: {
			baseUrl: required('AVA_DEV_ANTHROPIC_BASE_URL'),
			apiKey: key('AVA_DEV_ANTHROPIC_API_KEY'),
			model: process.env.AVA_DEV_ANTHROPIC_MODEL ?? ''
		}
	}
	if (missing.length > 0) {
		const note =
			"the OpenAI endpoint must answer POST /responses and the Anthropic endpoint must answer POST /v1/messages (Ava's probes and Hindsight's startup calls)"
		fail(
			`AVA_DEV_* must all be set (see .env.example): ${missing.join(', ')}\n[memory-acceptance] ${note}`
		)
	}
	if (keyless.length > 0) {
		fail(
			`memory acceptance needs keyed providers (see .env.example); ${KEYLESS_API_KEY} is keyless: ${keyless.join(', ')}`
		)
	}
	return seeds
}

/** The chosen provider's explicit model when listed, else its first listed model. */
export function pickDevModel(
	provider: DevProvider,
	override: string,
	listed: readonly string[]
): string {
	const first = listed[0]
	if (!first) {
		throw new Error(`"${provider.name}" lists no models`)
	}
	const model = override || first
	if (!listed.includes(model)) {
		throw new Error(
			`${provider.modelVar}=${model} is not listed by "${provider.name}"`
		)
	}
	return model
}

/** Find and protocol-check the row the chosen provider's dev seed created. */
export function findProviderRow(
	providers: ReadonlyArray<ProviderRow>,
	provider: DevProvider
): ProviderRow {
	const row = providers.find((entry) => entry.name === provider.name)
	if (!row) {
		throw new Error(`"${provider.name}" was not seeded by the dev boot`)
	}
	if (row.protocol !== provider.protocol) {
		throw new Error(
			`"${provider.name}" seeded with protocol ${row.protocol}, want ${provider.protocol}`
		)
	}
	return row
}

const AUTHED_JSON_TIMEOUT_MS = 20_000

/**
 * GET one api path as the browser would: the UI token is exchanged for
 * the session cookie first. The cookie stays in this process.
 */
export async function authedJSON<T>(
	backendOrigin: string,
	uiToken: string,
	path: string,
	timeoutMs = AUTHED_JSON_TIMEOUT_MS
): Promise<T> {
	const controller = new AbortController()
	const timer = setTimeout(() => controller.abort(), timeoutMs)
	let stage = 'POST /api/auth/exchange'
	try {
		const exchange = await fetch(`${backendOrigin}/api/auth/exchange`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ token: uiToken }),
			signal: controller.signal
		})
		void exchange.body?.cancel()
		if (!exchange.ok)
			throw new Error(`auth exchange failed: ${exchange.status}`)
		const cookie = exchange.headers
			.getSetCookie()
			.map((entry) => entry.split(';')[0])
			.join('; ')
		stage = `GET ${path}`
		const response = await fetch(`${backendOrigin}${path}`, {
			headers: { cookie },
			signal: controller.signal
		})
		if (!response.ok) {
			void response.body?.cancel()
			throw new Error(`GET ${path} failed: ${response.status}`)
		}
		return (await response.json()) as T
	} catch (err) {
		if (controller.signal.aborted) {
			throw new Error(`${stage} timed out after ${timeoutMs}ms`, { cause: err })
		}
		throw err
	} finally {
		clearTimeout(timer)
	}
}

async function main(): Promise<number> {
	const repoRoot = repoRootFromCwd()
	const uiDir = join(repoRoot, 'ui', 'web')
	const binaryPath = join(repoRoot, 'bin', 'ava-memory-acceptance')

	if (existsSync(binaryPath)) {
		fail(
			`${binaryPath} already exists — remove it first. The runner refuses to build over a dedicated binary it did not create (and cleans only one it created itself).`
		)
	}
	const playwrightBin = playwrightBinPath(uiDir)
	if (!existsSync(playwrightBin)) {
		fail(
			`Playwright is missing at ${playwrightBin} — run 'bun install' in ui/web first`
		)
	}
	const seeds = devSeeds()
	const provider = pickDevProvider()
	const selectedSeed = seeds[provider.pair]
	const osTempParent = await validateOsTempParent()
	const paths = await createRunPaths(osTempParent)
	const creds: Credentials = {
		masterKey: freshMasterKey(),
		uiToken: freshToken(),
		tenantKey: freshToken(),
		controlToken: freshToken()
	}
	const ports = {
		backend: await freePort(),
		ui: await freePort()
	}
	const backendOrigin = `http://127.0.0.1:${ports.backend}`

	const owns = runRootMatcher(paths.runRoot, [binaryPath], [process.pid])
	const owner = new CleanupOwner({ owns })
	installSignalHandlers(owner)
	owner.registerPath(paths.runRoot, 'acceptance run root')

	const ui = new UiApp({
		repoRoot,
		uiDir,
		backendPort: ports.backend,
		port: ports.ui,
		logFile: join(paths.artifacts, 'ui.log'),
		owner
	})
	let avaCrashed = false
	const ava = new AvaSupervisor({
		repoRoot,
		binaryPath,
		dbPath: paths.db,
		dataDir: paths.data,
		port: ports.backend,
		uiToken: creds.uiToken,
		masterKey: creds.masterKey,
		devEnv: {
			AVA_DEV_OPENAI_BASE_URL: seeds.openai.baseUrl,
			AVA_DEV_OPENAI_API_KEY: seeds.openai.apiKey,
			AVA_DEV_ANTHROPIC_BASE_URL: seeds.anthropic.baseUrl,
			AVA_DEV_ANTHROPIC_API_KEY: seeds.anthropic.apiKey
		},
		home: paths.home,
		tmpDir: paths.tmp,
		logFile: join(paths.artifacts, 'ava.log'),
		owner,
		onUnexpectedExit: (info) => {
			avaCrashed = true
			console.error(
				`[memory-acceptance] ava exited unexpectedly (code=${info.code ?? null} signal=${info.signal ?? null}) — runner teardown will clean recorded Hindsight/PostgreSQL descendants`
			)
			console.error(
				`[memory-acceptance] ava log tail (sanitized):\n${sanitizedLogTail(join(paths.artifacts, 'ava.log'), creds, seeds)}`
			)
		}
	})

	const externalFixtures = new Map<'keyless' | 'protected', ExternalHindsight>()
	let rollback: RollbackFixture | null = null
	let auditCounter = 0
	const childExpectations: AvaChildExpectations = {
		installRoot: installRootFor(paths.data),
		stateDir: join(paths.data, 'memory', 'hindsight'),
		// Filled from the chosen seeded provider row once ava is up.
		llmBaseUrl: '',
		llmModel: '',
		llmProvider: '',
		llmApiKey: selectedSeed.apiKey
	}

	async function currentExternal(
		mode: 'keyless' | 'protected'
	): Promise<ExternalHindsight> {
		const fixture = externalFixtures.get(mode)
		if (!fixture) throw new Error(`no ${mode} external fixture is running`)
		return fixture
	}

	const control = new ControlServer(
		{
			inspectInstallation: () => inspectInstallation(paths.data),
			avaChildren: async () => {
				const entries = await observeAvaChildren(childExpectations)
				for (const entry of entries) {
					owner.registerProcess(entry.pid, 'ava supervised Hindsight child', {
						startTime: entry.startTime,
						pgid: entry.pgid
					})
				}
				const lockHolders = await observeRuntimeLockHolders(
					join(paths.data, 'memory', 'hindsight', 'runtime.lock')
				)
				return { count: entries.length, entries, lockHolders }
			},
			restartAva: async () => {
				const result = await ava.restart()
				if (!result.childGoneAfterStop) {
					throw new Error(
						`managed Hindsight child survived ava's shutdown; ava log tail (sanitized):\n${sanitizedLogTail(join(paths.artifacts, 'ava.log'), creds, seeds)}`
					)
				}
				return {
					childGoneAfterStop: result.childGoneAfterStop,
					restarted: result.restarted
				}
			},
			startExternal: async (body) => {
				const mode = body.mode === 'protected' ? 'protected' : 'keyless'
				if (externalFixtures.has(mode)) {
					throw new Error(`${mode} external fixture is already running`)
				}
				const snapshot = await inspectInstallation(paths.data)
				if (!snapshot.entrypoint) {
					throw new Error('no installed Hindsight entrypoint is available yet')
				}
				const port = await freePort()
				const fixture = await startExternalHindsight({
					entrypoint: snapshot.entrypoint,
					mode,
					port,
					stateDir:
						mode === 'keyless' ? paths.keylessState : paths.protectedState,
					tmpDir: paths.tmp,
					apiKey: mode === 'protected' ? creds.tenantKey : undefined,
					llm: {
						baseUrl: childExpectations.llmBaseUrl,
						model: childExpectations.llmModel,
						provider: childExpectations.llmProvider,
						apiKey: selectedSeed.apiKey
					},
					logFile: join(paths.artifacts, `external-${mode}.log`)
				})
				externalFixtures.set(mode, fixture)
				owner.registerProcess(
					fixture.pid,
					`external ${mode} Hindsight fixture`,
					{
						startTime: fixture.startTime,
						pgid: fixture.pgid
					}
				)
				owner.registerPort(port, `external ${mode} Hindsight fixture`)
				owner.onCleanup(async () => {
					if (externalFixtures.get(mode) === fixture) {
						await stopExternalHindsight(fixture)
					}
				}, `external ${mode} Hindsight fixture`)
				return { origin: fixture.origin, mode }
			},
			stopExternal: async (body) => {
				const mode = body.mode === 'protected' ? 'protected' : 'keyless'
				const fixture = await currentExternal(mode)
				const result = await stopExternalHindsight(fixture)
				externalFixtures.delete(mode)
				return {
					exited: result.exited,
					groupGone: result.groupGone,
					listenerClosed: !(await portAccepts(
						fixtureOriginPort(fixture.origin)
					))
				}
			},
			externalStatus: () => ({
				keyless: externalFixtures.has('keyless') ? 'running' : 'stopped',
				protected: externalFixtures.has('protected') ? 'running' : 'stopped',
				origins: {
					keyless: externalFixtures.get('keyless')?.origin,
					protected: externalFixtures.get('protected')?.origin
				}
			}),
			injectRollback: async () => {
				if (rollback) throw new Error('rollback injection already present')
				const injected = await injectFailingLauncher(
					childExpectations.installRoot,
					join(paths.data, 'memory', 'hindsight', 'pg0'),
					owner
				)
				rollback = injected
				return {}
			},
			rollbackOutcome: async () => {
				if (!rollback) throw new Error('no rollback injection is present')
				const snapshot = await inspectInstallation(paths.data)
				return rollbackOutcome(rollback, snapshot.receiptVersion)
			},
			clearRollback: async () => {
				if (!rollback) throw new Error('no rollback injection is present')
				await clearRollbackFixture(rollback)
				rollback = null
				return { removed: true }
			},
			auditVault: async (body) => {
				const expectation = body.expect === 'stored' ? 'stored' : 'none'
				const withProviderKey = body.withProviderKey === true
				auditCounter += 1
				const result = await runVaultAudit({
					repoRoot,
					dbPath: paths.db,
					masterKey: creds.masterKey,
					expectKey: expectation === 'stored' ? creds.tenantKey : '',
					providerKey: withProviderKey ? selectedSeed.apiKey : undefined,
					logFile: join(paths.artifacts, `vault-audit-${auditCounter}.log`)
				})
				return { ...result, expectation, withProviderKey }
			},
			pg0Inspect: () => {
				const dir = join(paths.data, 'memory', 'hindsight', 'pg0')
				try {
					const entries = readdirSync(dir)
					return {
						exists: true,
						postmasterPid: entries.includes('postmaster.pid'),
						entries: entries.slice(0, 40).sort()
					}
				} catch {
					return { exists: false, postmasterPid: false, entries: [] }
				}
			}
		},
		creds.controlToken
	)

	let journeyExit = EXIT_HARNESS_FAILED
	try {
		console.log(`[memory-acceptance] run root: ${paths.runRoot}`)
		console.log('[memory-acceptance] building tagged acceptance binary')
		await buildBinary(repoRoot, join(paths.artifacts, 'build.log'))
		owner.registerPath(binaryPath, 'acceptance binary built by this run')

		owner.onCleanup(() => ui.stop(), 'UI preview server')
		owner.onCleanup(async () => {
			await ava.stop()
		}, 'ava backend')
		owner.onCleanup(() => control.stop(), 'control server')

		console.log(`[memory-acceptance] starting ava on ${backendOrigin}`)
		await ava.start()
		owner.registerPort(ports.backend, 'ava backend')

		const { providers } = await authedJSON<{
			providers: ProviderRow[]
		}>(backendOrigin, creds.uiToken, '/api/providers')
		const selected = findProviderRow(providers, provider)
		const { systemModels } = await authedJSON<{ systemModels: string[] }>(
			backendOrigin,
			creds.uiToken,
			`/api/providers/${selected.id}/models`
		)
		childExpectations.llmBaseUrl = selected.baseUrl
		childExpectations.llmModel = pickDevModel(
			provider,
			selectedSeed.model,
			systemModels
		)
		childExpectations.llmProvider = selected.protocol
		console.log(
			`[memory-acceptance] provider "${provider.name}" seeded at ${selected.baseUrl}, model ${childExpectations.llmModel}`
		)

		console.log('[memory-acceptance] building the UI (bun run build)')
		await ui.build()
		console.log(
			`[memory-acceptance] starting UI preview on 127.0.0.1:${ports.ui}`
		)
		const uiOrigin = await ui.start()

		const controlOrigin = await control.start()
		owner.registerPort(control.port, 'control server')

		const watcher = watchOwned(owner, owns, 500)
		owner.onCleanup(() => watcher.stop(), 'ownership watcher')

		console.log('[memory-acceptance] starting the dedicated Playwright journey')
		const code = await runPlaywright({
			uiDir,
			playwrightBin,
			owner,
			env: playwrightEnv(
				process.env,
				{
					uiOrigin,
					controlOrigin,
					controlToken: creds.controlToken,
					artifacts: paths.playwrightOut,
					tenantKey: creds.tenantKey,
					uiToken: creds.uiToken
				},
				{
					provider: provider.name,
					providerId: selected.id,
					model: childExpectations.llmModel
				}
			)
		})
		journeyExit = avaCrashed && code === 0 ? EXIT_JOURNEY_FAILED : code

		if (journeyExit === 0) {
			console.log('[memory-acceptance] journey passed')
		} else {
			console.error(`[memory-acceptance] journey failed (exit ${journeyExit})`)
			console.error(
				`[memory-acceptance] ava log tail (sanitized):\n${sanitizedLogTail(join(paths.artifacts, 'ava.log'), creds, seeds)}`
			)
		}
	} catch (err) {
		journeyExit = EXIT_HARNESS_FAILED
		console.error(
			`[memory-acceptance] harness failure: ${err instanceof Error ? err.message : String(err)}`
		)
	} finally {
		const failures = await owner.teardown()
		if (failures.length > 0) {
			for (const failure of failures) {
				console.error(`[memory-acceptance] cleanup leak: ${failure}`)
			}
			if (journeyExit === 0) journeyExit = EXIT_CLEANUP_LEAKED
		} else {
			console.log(
				'[memory-acceptance] teardown complete: no owned process, listener, or path remains'
			)
		}
	}
	return journeyExit
}

if (import.meta.main) {
	main().then(
		(code) => {
			process.exitCode = code
		},
		(err) => {
			console.error(`[memory-acceptance] unexpected failure: ${err}`)
			process.exitCode = EXIT_HARNESS_FAILED
		}
	)
}

/**
 * Shared shapes of the runner's private control API — the loopback
 * channel the browser journey uses to ask the orchestrator for
 * observations and journey-scoped orchestration (restarts, fixture
 * lifecycle, vault audits). No production endpoint is involved, and
 * answers never carry credential values, only verdicts and non-secret
 * state.
 */

import type { VaultAuditResult } from './audit'
import type { AvaChildObservation } from './installation'

export const INITIAL_VERSION = '1.2.3'
export const TARGET_VERSION = '1.3.0'
export const OFFICIAL_RELEASE_URL =
	'https://github.com/vectorize-io/hindsight/releases/tag/v1.3.0'
export { DUMMY_MODEL_ID } from './provider'

type ControlOpName =
	| 'inspectInstallation'
	| 'avaChildren'
	| 'restartAva'
	| 'startExternal'
	| 'stopExternal'
	| 'externalStatus'
	| 'injectRollback'
	| 'rollbackOutcome'
	| 'clearRollback'
	| 'auditVault'
	| 'providerLog'
	| 'pg0Inspect'

export interface InstallationView {
	installRoot: string
	receiptVersion: string | null
	entrypoint: string | null
	versions: string[]
	packageVersion: string | null
	markerPresent: boolean
	backupDirPresent: boolean
}

export interface AvaChildrenView {
	count: number
	entries: AvaChildObservation[]
	/** ava processes currently holding the runtime state lock. */
	lockHolders: number
}

export interface RestartAvaView {
	childGoneAfterStop: boolean
	restarted: boolean
}

export interface ExternalStatusView {
	keyless: 'running' | 'stopped'
	protected: 'running' | 'stopped'
	/** Loopback origins of currently running fixtures (non-secret). */
	origins: { keyless?: string; protected?: string }
}

export interface AuditView extends VaultAuditResult {
	expectation: 'none' | 'stored'
	withProviderKey: boolean
}

export interface RollbackOutcomeView {
	fingerprints: { path: string; mtimeMs: number }[]
	receiptVersion: string | null
}

export interface StartExternalView {
	origin: string
	mode: 'keyless' | 'protected'
}

export interface StopExternalView {
	exited: boolean
	groupGone: boolean
	listenerClosed: boolean
}

export interface ControlRequestBody {
	op: ControlOpName
	mode?: 'keyless' | 'protected'
	expect?: 'none' | 'stored'
	withProviderKey?: boolean
}

export interface Pg0InspectView {
	exists: boolean
	postmasterPid: boolean
	entries: string[]
}

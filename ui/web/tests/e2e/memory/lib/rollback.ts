/**
 * Deterministic rollback fixture: a fail-fast launcher planted at the
 * update target's entrypoint while the real 1.2.3 runtime is active
 * and the 1.3.0 environment is absent. The installer recognizes an
 * existing executable, so Apply reaches its normal stop/snapshot/
 * candidate-start/restore path without racing a package install.
 *
 * State restoration is proven without touching the pg0 tree (pg0 owns
 * it, and a stray file there can break startup): the fingerprint of
 * real pg0 files is captured before the update, and a successful
 * restore rewrites every copied file, so all fingerprints must change.
 * The injected directory is registered for removal the moment it is
 * created and never removes anything that predated the injection.
 */

import type { Dirent } from 'node:fs'
import { mkdir, readdir, rm, stat, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { TARGET_VERSION } from './control-types'
import type { CleanupOwner } from './owner'

export interface RollbackFixture {
	/** <installRoot>/versions/1.3.0 — created by this injection only. */
	targetDir: string
	/** pg0 home whose files the fingerprint watches. */
	pg0Home: string
}

/** Plant the failing candidate; refuses when the target already exists. */
export async function injectFailingLauncher(
	installRoot: string,
	pg0Home: string,
	owner: CleanupOwner
): Promise<RollbackFixture> {
	const targetDir = join(installRoot, 'versions', TARGET_VERSION)
	let targetExists = true
	try {
		await stat(targetDir)
	} catch {
		targetExists = false
	}
	if (targetExists) {
		throw new Error(
			`refusing rollback injection: ${targetDir} already exists (only a run-created target may be injected)`
		)
	}
	await mkdir(join(targetDir, 'venv', 'bin'), { recursive: true, mode: 0o700 })
	const launcher = join(targetDir, 'venv', 'bin', 'hindsight-api')
	await writeFile(
		launcher,
		[
			'#!/bin/sh',
			'# acceptance fixture: deterministic failed update candidate',
			'exit 7',
			''
		].join('\n'),
		{ mode: 0o755 }
	)
	owner.registerPath(targetDir, 'rollback injection target directory')
	return { targetDir, pg0Home }
}

/**
 * Fingerprints pg0's own files (path + mtime). A restore rewrites the
 * whole tree, so every watched mtime changes; nothing is mutated.
 */
async function rollbackFingerprint(
	fixture: RollbackFixture
): Promise<{ path: string; mtimeMs: number }[]> {
	// pg0's on-disk layout is not a contract ava owns; find its
	// well-known PostgreSQL files wherever they live under the home.
	const watched: { path: string; mtimeMs: number }[] = []
	const wanted = new Set(['PG_VERSION', 'postmaster.opts', 'postgresql.conf'])
	let entries: Dirent[]
	try {
		entries = await readdir(fixture.pg0Home, {
			recursive: true,
			withFileTypes: true
		})
	} catch {
		return watched
	}
	for (const entry of entries) {
		if (!entry.isFile() || !wanted.has(entry.name)) continue
		const path = join(entry.parentPath, entry.name)
		try {
			const info = await stat(path)
			watched.push({ path, mtimeMs: Math.floor(info.mtimeMs) })
		} catch {
			// raced away
		}
	}
	return watched.sort((a, b) => a.path.localeCompare(b.path))
}

/** Post-failure verdict: receipt still on the previous version. */
export async function rollbackOutcome(
	fixture: RollbackFixture,
	receiptVersion: string | null
): Promise<{
	receiptVersion: string | null
	fingerprints: { path: string; mtimeMs: number }[]
}> {
	return { receiptVersion, fingerprints: await rollbackFingerprint(fixture) }
}

/** Remove the injection before the genuine update. */
export async function clearRollbackFixture(
	fixture: RollbackFixture
): Promise<void> {
	await rm(fixture.targetDir, { recursive: true, force: true })
}

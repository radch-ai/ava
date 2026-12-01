/**
 * Linux /proc process inspection for the memory acceptance runner.
 *
 * Every kill decision in this suite is identity-checked: a PID alone is
 * never enough, because the kernel reuses PIDs. `startTime` (field 22
 * of /proc/<pid>/stat, in clock ticks since boot) plus the PID forms a
 * start identity that a recycled PID cannot reproduce.
 */

import { readdir, readFile, readlink } from 'node:fs/promises'
import { resolve } from 'node:path'

interface ProcIdentity {
	pid: number
	/** /proc/<pid>/stat field 22 — unique per PID generation. */
	startTime: string
}

export interface ProcInfo extends ProcIdentity {
	ppid: number
	pgid: number
	state: string
	/** Resolved executable path ('' when unreadable). */
	exe: string
	/** Working directory ('' when unreadable). */
	cwd: string
	environ: Record<string, string>
}

interface StatFields {
	state: string
	ppid: number
	pgid: number
	startTime: string
}

/** Read the identity-relevant fields of /proc/<pid>/stat. */
export async function readStat(pid: number): Promise<StatFields | null> {
	let raw: string
	try {
		raw = await readFile(`/proc/${pid}/stat`, 'utf8')
	} catch {
		return null
	}
	// pid (comm) state ppid pgrp ... — comm may contain spaces, so the
	// field list starts after the last ')'. tokens[i] is field i+3.
	const close = raw.lastIndexOf(')')
	if (close === -1) return null
	const tokens = raw.slice(close + 2).split(/\s+/)
	if (tokens.length < 20) return null
	const ppid = Number(tokens[1])
	const pgid = Number(tokens[2])
	if (!Number.isFinite(ppid) || !Number.isFinite(pgid)) return null
	return { state: tokens[0], ppid, pgid, startTime: tokens[19] }
}

async function readLinkSafe(path: string): Promise<string> {
	try {
		return await readlink(path)
	} catch {
		return ''
	}
}

/** Read the full inspectable state of one process. */
async function readProc(pid: number): Promise<ProcInfo | null> {
	const stat = await readStat(pid)
	if (!stat) return null
	let environ: Record<string, string> = {}
	try {
		const raw = await readFile(`/proc/${pid}/environ`, 'utf8')
		environ = {}
		for (const entry of raw.split('\0')) {
			const eq = entry.indexOf('=')
			if (eq > 0) {
				const key = entry.slice(0, eq)
				if (!(key in environ)) environ[key] = entry.slice(eq + 1)
			}
		}
	} catch {
		environ = {}
	}
	const [exe, cwd] = await Promise.all([
		readLinkSafe(`/proc/${pid}/exe`),
		readLinkSafe(`/proc/${pid}/cwd`)
	])
	return {
		pid,
		startTime: stat.startTime,
		ppid: stat.ppid,
		pgid: stat.pgid,
		state: stat.state,
		exe,
		cwd,
		environ
	}
}

/** All live PIDs under /proc. */
export async function listPids(): Promise<number[]> {
	const entries = await readdir('/proc')
	const pids: number[] = []
	for (const entry of entries) {
		if (/^\d+$/.test(entry)) pids.push(Number(entry))
	}
	return pids
}

/** Snapshot every inspectable process. */
export async function scanProcs(): Promise<ProcInfo[]> {
	const pids = await listPids()
	const infos = await Promise.all(pids.map((pid) => readProc(pid)))
	return infos.filter((info): info is ProcInfo => info !== null)
}

/**
 * Ownership predicate for this run: a process is ours when its working
 * directory, executable, or run-scoped environment points inside the
 * private OS-temp run root (or at the dedicated acceptance binary this
 * run built). TMPDIR is deliberately NOT considered — unrelated tools
 * (browsers, build workers) may inherit it.
 */
export function runRootMatcher(
	root: string,
	extraExe: string[] = [],
	excludePids: number[] = []
): (info: ProcInfo) => boolean {
	const r = resolve(root)
	const exes = extraExe.map((p) => resolve(p))
	const under = (p: string) => p !== '' && (p === r || p.startsWith(`${r}/`))
	const excluded = new Set(excludePids)
	return (info) => {
		if (excluded.has(info.pid)) return false
		if (under(info.cwd) || under(info.exe)) return true
		if (exes.includes(info.exe)) return true
		for (const key of [
			'PG0_HOME',
			'PG0_INSTALLATION_DIR',
			'AVA_DATA_DIR',
			'AVA_DB',
			'HOME'
		]) {
			if (under(info.environ[key] ?? '')) return true
		}
		return false
	}
}

/** Direct and indirect children of `rootPid`, given a fresh snapshot. */
export function listDescendants(
	procs: ProcInfo[],
	rootPid: number
): ProcInfo[] {
	const byPpid = new Map<number, ProcInfo[]>()
	for (const p of procs) {
		const list = byPpid.get(p.ppid) ?? []
		list.push(p)
		byPpid.set(p.ppid, list)
	}
	const out: ProcInfo[] = []
	const queue = [rootPid]
	const seen = new Set<number>()
	while (queue.length > 0) {
		const pid = queue.shift() as number
		for (const child of byPpid.get(pid) ?? []) {
			if (seen.has(child.pid)) continue
			seen.add(child.pid)
			out.push(child)
			queue.push(child.pid)
		}
	}
	return out
}

/** True when `pid` still runs with the recorded start identity. */
export async function procAliveIdentity(
	identity: ProcIdentity
): Promise<boolean> {
	const stat = await readStat(identity.pid)
	return stat !== null && stat.startTime === identity.startTime
}

/**
 * Signal one process only if its start identity still matches the
 * ledger. Answers whether a signal was sent.
 */
export async function killIdentity(
	pid: number,
	startTime: string,
	signal: NodeJS.Signals
): Promise<boolean> {
	const stat = await readStat(pid)
	if (stat === null || stat.startTime !== startTime) return false
	try {
		process.kill(pid, signal)
		return true
	} catch {
		return false
	}
}

/** Signal a whole process group; false when nothing could be signalled. */
export function safeKillGroup(pgid: number, signal: NodeJS.Signals): boolean {
	if (!(pgid > 0)) return false
	try {
		process.kill(-pgid, signal)
		return true
	} catch {
		return false
	}
}

/** PIDs currently sitting in one process group. */
export async function groupMembers(pgid: number): Promise<ProcInfo[]> {
	const procs = await scanProcs()
	return procs.filter((p) => p.pgid === pgid)
}

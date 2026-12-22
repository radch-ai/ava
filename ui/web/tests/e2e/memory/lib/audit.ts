/**
 * Private vault-audit checkpoints, executed as the tagged Go test in
 * the backend subtree that opens the real database through the real
 * vault.
 *
 * Contract: AVA_DB and AVA_SECRETS_MASTER_KEY address the run's
 * private database and master key; AVA_ACCEPTANCE_EXPECT_KEY
 * empty asserts no external memory-key vault entry exists, non-empty
 * asserts exactly the intended encrypted entry unseals to that value;
 * AVA_ACCEPTANCE_PROVIDER_KEY, when set, additionally verifies the
 * provider credential is a distinct entry. The values are passed in
 * the environment only and scrubbed from anything the runner reports.
 */

import { spawn } from 'node:child_process'
import { mkdir, open } from 'node:fs/promises'
import { dirname } from 'node:path'

interface VaultAuditOptions {
	repoRoot: string
	dbPath: string
	masterKey: string
	/** '' = assert absent key; otherwise the expected plaintext. */
	expectKey: string
	providerKey?: string
	logFile: string
	timeoutMs?: number
}

export interface VaultAuditResult {
	ok: boolean
	exitCode: number | null
	/** Sanitized tail of the audit's own verdict output. */
	tail: string
}

export async function runVaultAudit(
	options: VaultAuditOptions
): Promise<VaultAuditResult> {
	const env: Record<string, string> = {
		...process.env,
		AVA_DB: options.dbPath,
		AVA_SECRETS_MASTER_KEY: options.masterKey,
		AVA_ACCEPTANCE_EXPECT_KEY: options.expectKey,
		NO_COLOR: '1'
	} as Record<string, string>
	if (options.providerKey !== undefined) {
		env.AVA_ACCEPTANCE_PROVIDER_KEY = options.providerKey
	}

	await mkdir(dirname(options.logFile), { recursive: true })
	const logFd = await open(options.logFile, 'a')
	const { promise, resolve } = Promise.withResolvers<{
		code: number | null
		output: string
	}>()
	const proc = spawn(
		'go',
		[
			'test',
			'-tags',
			'memoryacceptance',
			'./backend',
			'-run',
			'^TestMemoryAcceptanceVault$',
			'-count=1',
			'-v'
		],
		{
			cwd: options.repoRoot,
			env,
			stdio: ['ignore', 'pipe', 'pipe']
		}
	)
	let output = ''
	const capture = (chunk: Buffer): void => {
		output += chunk.toString('utf8')
		if (output.length > 64 * 1024) output = output.slice(-32 * 1024)
	}
	proc.stdout?.on('data', capture)
	proc.stderr?.on('data', capture)
	const timer = setTimeout(
		() => {
			proc.kill('SIGKILL')
		},
		options.timeoutMs ?? 5 * 60_000
	)
	proc.once('exit', (code) => {
		clearTimeout(timer)
		void logFd.write(scrub(output, options))
		void logFd.close()
		resolve({ code, output })
	})
	proc.once('error', () => {
		clearTimeout(timer)
		resolve({ code: null, output })
	})
	const { code, output: raw } = await promise
	const scrubbed = scrub(raw, options)
	return {
		// go exits 0 with "no tests to run" when the name matches
		// nothing: the vault audit only passes on an observed PASS.
		ok: code === 0 && vaultAuditPassed(raw),
		exitCode: code,
		tail: scrubbed.slice(-2000)
	}
}

/** True only when the vault test itself ran and passed. */
export function vaultAuditPassed(output: string): boolean {
	return (
		/^--- PASS: TestMemoryAcceptanceVault\b/m.test(output) &&
		!/no tests to run/.test(output)
	)
}

/** Remove every credential value from text before it can be reported. */
function scrub(text: string, options: VaultAuditOptions): string {
	let out = text
	for (const secret of [
		options.masterKey,
		options.expectKey,
		options.providerKey ?? ''
	]) {
		if (secret.length === 0) continue
		out = out.split(secret).join('[redacted]')
	}
	return out
}

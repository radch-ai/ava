/**
 * The vault audit must only pass when the test actually ran: `go test`
 * exits 0 with "no tests to run" when the `-run` pattern matches
 * nothing, which would otherwise report a vacuous PASS.
 */

import { describe, expect, it } from 'vitest'

import { vaultAuditPassed } from '../e2e/memory/lib/audit'

describe('vaultAuditPassed', () => {
	it('accepts an observed PASS', () => {
		expect(
			vaultAuditPassed(
				'=== RUN   TestMemoryAcceptanceVault\n--- PASS: TestMemoryAcceptanceVault (0.12s)\nPASS\nok  \tgithub.com/radch-ai/ava/backend\t0.4s\n'
			)
		).toBe(true)
	})

	it('rejects a run that matched nothing', () => {
		expect(
			vaultAuditPassed(
				'testing: warning: no tests to run\nPASS\nok  \tgithub.com/radch-ai/ava/backend\t0.2s\n'
			)
		).toBe(false)
	})

	it('rejects a failing test', () => {
		expect(
			vaultAuditPassed(
				'=== RUN   TestMemoryAcceptanceVault\n--- FAIL: TestMemoryAcceptanceVault (0.2s)\nFAIL\n'
			)
		).toBe(false)
	})
})

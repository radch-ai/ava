/**
 * Memory service — the /api/memory endpoints behind the Memory plugins
 * page. Connection testing and saving share one request shape: an
 * enabled save is re-tested server-side before anything persists, so a
 * successful earlier test never bypasses that check. The external API
 * key is write-only and never returned.
 */

import type {
	GetMemoryResponse,
	MemoryTestResult,
	MemoryUpdateCheckResponse,
	MemoryUpdateResponse,
	PutMemoryRequest
} from '#lib/types/memory'
import { api } from './api'

// The global client's 30s timeout fits reads, not explicit runtime
// operations: a first local install may download Python and packages.
// Browser ceiling above the server's own budgets (45m operation
// budget, 46m response-write deadline), so the client outlives any
// in-budget server operation.
const LOCAL_OPERATION_TIMEOUT = 47 * 60_000
const EXTERNAL_PROBE_TIMEOUT = 30_000
const CHECK_TIMEOUT = 60_000

/** The saved configuration and the runtime-path prefill. */
export async function getMemory(): Promise<GetMemoryResponse> {
	return api.get('memory').json<GetMemoryResponse>()
}

/** Persist a draft; the server connection-tests enabled modes again. */
export async function saveMemory(
	input: PutMemoryRequest
): Promise<GetMemoryResponse> {
	return api
		.put('memory', { json: input, timeout: LOCAL_OPERATION_TIMEOUT })
		.json<GetMemoryResponse>()
}

/** Test the draft without saving or enabling it. */
export async function testMemoryConnection(
	input: PutMemoryRequest
): Promise<MemoryTestResult> {
	const timeout =
		input.mode === 'local' ? LOCAL_OPERATION_TIMEOUT : EXTERNAL_PROBE_TIMEOUT
	return api
		.post('memory/test', { json: input, timeout })
		.json<MemoryTestResult>()
}

/** Check the saved ava-provisioned installation; never unsaved edits. */
export async function checkMemoryUpdates(): Promise<MemoryUpdateCheckResponse> {
	return api
		.post('memory/updates/check', { timeout: CHECK_TIMEOUT })
		.json<MemoryUpdateCheckResponse>()
}

/** Explicitly upgrade the saved installation, then test the result. */
export async function applyMemoryUpdate(): Promise<MemoryUpdateResponse> {
	return api
		.post('memory/updates/apply', { timeout: LOCAL_OPERATION_TIMEOUT })
		.json<MemoryUpdateResponse>()
}

/** Remove the stored external key immediately, without a body. */
export async function deleteMemoryApiKey(): Promise<void> {
	await api.delete('memory/api-key')
}

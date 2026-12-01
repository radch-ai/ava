/**
 * Memory Types
 *
 * The wire contract lives in Go and is generated into
 * #lib/types/gen/apitypes.gen (gitignored) via `just typegen` —
 * regenerate, never edit.
 *
 * The external API key is write-only: requests accept it, responses
 * only report whether one is stored (`apiKeySet`).
 */

export type {
	GetMemoryResponse,
	MemoryConfig,
	MemoryMode,
	MemoryTestResult,
	MemoryUpdateCheckResponse,
	MemoryUpdateResponse,
	PutMemoryRequest
} from '#lib/types/gen/apitypes.gen'

export {
	MemoryModeExternal,
	MemoryModeLocal,
	MemoryModeOff
} from '#lib/types/gen/apitypes.gen'

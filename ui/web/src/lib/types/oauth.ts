/**
 * OAuth Types
 *
 * The wire contract lives in Go and is generated into
 * #lib/types/gen/apitypes.gen (gitignored) via `just typegen` —
 * regenerate, never edit.
 *
 * Secret values are write-only: the advanced-setup request accepts a
 * client secret and no response ever carries a token.
 */

export type {
	OAuthClientSetup,
	PrepareOAuthRequest,
	PrepareOAuthResponse,
	StartOAuthRequest,
	StartOAuthResponse
} from '#lib/types/gen/apitypes.gen'

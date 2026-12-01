/**
 * Installed Types
 *
 * The wire contract lives in Go and is generated into
 * #lib/types/gen/apitypes.gen (gitignored) via `just typegen` —
 * regenerate, never edit.
 *
 * The Plugins sidebar's listing: identity and global switch per entry.
 * Detail data is each page's own read, never this listing.
 */

export type {
	GetInstalledResponse,
	InstalledServerRef,
	InstalledToolRef
} from '#lib/types/gen/apitypes.gen'

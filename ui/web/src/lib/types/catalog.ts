/**
 * Catalog Types
 *
 * The wire contract lives in Go and is generated into
 * #lib/types/gen/apitypes.gen (gitignored) via `just typegen` —
 * regenerate, never edit.
 *
 * One official MCP Registry entry: display facts plus, behind the
 * install endpoint, the published connection definition that prefills
 * a new-server draft.
 */

export type {
	CatalogInstallTemplate,
	CatalogServer,
	CatalogServerDetail,
	GetCatalogServersResponse
} from '#lib/types/gen/apitypes.gen'

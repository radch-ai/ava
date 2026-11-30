/**
 * Agent display-name rule and id derivation. Declared once — the create
 * forms, the subagent form and the mock API handlers all use them. The
 * production backend implements the same rules (internal/names); the
 * client never derives ids for the real server.
 */

/**
 * Agent display-name rule: ASCII letters, digits and single spaces between
 * words (trim first).
 */
export function isValidAgentName(name: string): boolean {
	return /^[A-Za-z0-9]+(?: [A-Za-z0-9]+)*$/.test(name.trim())
}

/**
 * Derive the agent id from a display name: lowercase, spaces to
 * single hyphens, anything else stripped. Derived ids can never start with
 * `_` — that prefix is reserved for system entries like `_superagent`.
 */
export function deriveAgentId(name: string): string {
	return name
		.trim()
		.toLowerCase()
		.replace(/ +/g, '-')
		.replace(/[^a-z0-9-]/g, '')
		.replace(/-{2,}/g, '-')
		.replace(/^-+|-+$/g, '')
}

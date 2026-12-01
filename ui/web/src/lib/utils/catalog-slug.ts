/**
 * Catalog route ids: a canonical registry name — slashes included —
 * as one unpadded base64url path segment. Reversible and stable across
 * display-title changes, with no slug table and no ambiguous separator
 * substitution. Decoding rejects anything that does not round-trip, so
 * one entry never owns two URLs.
 */

export function encodeCatalogSlug(name: string): string {
	const bytes = new TextEncoder().encode(name)
	let binary = ''
	for (const byte of bytes) binary += String.fromCharCode(byte)
	return btoa(binary)
		.replaceAll('+', '-')
		.replaceAll('/', '_')
		.replace(/=+$/, '')
}

/** The canonical name behind a route id, or null for a malformed or
 * noncanonical encoding. */
export function decodeCatalogSlug(slug: string): string | null {
	// Unpadded base64url only: a padded spelling would alias the same
	// name and split the route.
	if (!/^[A-Za-z0-9_-]+$/.test(slug)) return null
	const base64 = slug.replaceAll('-', '+').replaceAll('_', '/')
	const padded = base64 + '='.repeat((4 - (base64.length % 4)) % 4)
	let binary: string
	try {
		binary = atob(padded)
	} catch {
		return null
	}
	const bytes = Uint8Array.from(binary, (ch) => ch.charCodeAt(0))
	let name: string
	try {
		name = new TextDecoder('utf-8', { fatal: true }).decode(bytes)
	} catch {
		return null
	}
	return encodeCatalogSlug(name) === slug ? name : null
}

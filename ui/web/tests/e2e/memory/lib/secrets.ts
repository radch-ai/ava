/**
 * Fresh credentials for one acceptance run. Never .env secrets or real
 * provider keys; never printed, never placed in URLs, argv, or test
 * titles.
 */

import { randomBytes } from 'node:crypto'

/** 32 bytes as 64 hex chars — the vault master key format ava expects. */
export function freshMasterKey(): string {
	return randomBytes(32).toString('hex')
}

/** A random bearer-style token (UI token, control token, fixture keys). */
export function freshToken(): string {
	return randomBytes(24).toString('hex')
}

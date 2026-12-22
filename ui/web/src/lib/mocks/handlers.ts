/**
 * Mock API handlers
 *
 * MSW handlers implementing the backend contract consumed by
 * `src/lib/services`. Mounted by the vite dev/preview servers when
 * `VITE_USE_MOCKS=true` and reused by unit tests via `msw/node`.
 */

import { type HttpHandler, HttpResponse, http } from 'msw'
import type {
	PutSecretRequest,
	PutSecretResponse
} from '#lib/types/gen/apitypes.gen'
import type { AgentIconName } from '../../components/agent-icons/index.ts'
import type { CursorPage } from '../services/utils/cursor.ts'
import {
	type AgentConfig,
	type AgentConfigWithIdentity,
	type AgentIdentity,
	type AgentWithMembership,
	type CronJob,
	createDefaultHeartbeatConfig,
	type ErrorResponse,
	type GetAgentsResponse,
	type GetSubagentsResponse,
	type HeartbeatConfig,
	type SubagentConfig,
	type SubagentConfigWithIdentity,
	type SubagentIdentity,
	type SubagentWithMembership
} from '../types/agent.ts'
import type {
	CatalogInstallTemplate,
	CatalogServer,
	CatalogServerDetail,
	GetCatalogServersResponse
} from '../types/catalog.ts'
import type { GetInstalledResponse } from '../types/installed.ts'
import type {
	CreateMcpServerRequest,
	GetMcpServerResponse,
	McpDiscoveredTool,
	McpServer,
	McpSkippedTool,
	UpdateMcpServerRequest
} from '../types/mcp.ts'
import type {
	PrepareOAuthRequest,
	PrepareOAuthResponse,
	StartOAuthResponse
} from '../types/oauth.ts'
import type { ProviderProtocol } from '../types/provider.ts'
import type {
	AgentMcpPreference,
	AgentTool,
	ToggleAgentToolRequest,
	ToggleToolRequest,
	Tool
} from '../types/tool.ts'
import {
	CATALOG_DETAIL_OVERRIDES,
	type McpServerRow,
	type MockStore,
	PROVIDER_SEED_DATA,
	type ProviderModelRow,
	type ProviderRow,
	type ToolRow
} from './data.ts'

interface CursorItem {
	id: string
}

/**
 * Slice a newest-first list into a cursor page. The cursor is the id of
 * the last item of the previous page; the next page starts below it.
 */
function paginate<T extends CursorItem>(
	items: T[],
	limit: number,
	cursor: string | null
): CursorPage<T> {
	const start = cursor ? items.findIndex((item) => item.id === cursor) + 1 : 0
	const slice = items.slice(start, start + limit)
	return {
		items: slice,
		nextCursor: start + limit < items.length ? (slice.at(-1)?.id ?? null) : null
	}
}

/**
 * The backend's rowFields: a cronExpression belongs to the custom
 * frequency alone; any other pairing is refused.
 */
function cronExpressionRefused(job: CronJob): boolean {
	return job.frequency !== 'custom' && job.cronExpression != null
}

/**
 * The backend's entryToDB: a model entry names both of its strings or
 * neither; exactly one is half a model and the backend refuses it.
 */
function halfAModel(model: unknown): boolean {
	if (model === null || model === undefined || typeof model !== 'object')
		return false
	const id = 'id' in model && typeof model.id === 'string' && model.id !== ''
	const providerId =
		'providerId' in model &&
		typeof model.providerId === 'string' &&
		model.providerId !== ''
	return id !== providerId
}

/**
 * MCP server names: the backend's api.CheckServerName — the display-name
 * rule, then at least one ASCII letter or digit, so the name always
 * yields a tool prefix.
 */
function checkServerName(name: string): { name: string; problem: string } {
	const checked = checkName(name)
	if (!checked.name) return { name: '', problem: 'Server name is required' }
	if (checked.problem) return checked
	if (!/[A-Za-z0-9]/.test(checked.name))
		return {
			name: checked.name,
			problem: 'Server name must contain a letter or digit'
		}
	return checked
}

/**
 * The backend's mcp.ServerPrefix: everything outside A-Z a-z 0-9 _ - is
 * "_", a run of it one "_", the ends lose "_", case is kept, and the
 * result is cut to 32 characters and trimmed again.
 */
function serverPrefix(name: string): string {
	let out = ''
	let filler = false
	for (const ch of name) {
		if (/[A-Za-z0-9-]/.test(ch)) {
			out += ch
			filler = false
		} else {
			if (!filler) out += '_'
			filler = true
		}
	}
	return out
		.replace(/^_+|_+$/g, '')
		.slice(0, 32)
		.replace(/_+$/, '')
}

/** Display-name cap the backend's api package enforces, in characters. */
const MAX_DISPLAY_NAME_LENGTH = 100

/**
 * The display-name rule the backend's api package enforces: trimmed,
 * stored in NFC, at most MAX_DISPLAY_NAME_LENGTH characters, no control or
 * invisible character. A blank name comes back empty and without a
 * problem; the caller names the thing in its own "… name is required".
 * Two names may differ only in a way a reader can see — a subagent name
 * is listed to the model on one line and must be copied back exactly.
 */
function checkName(name: string): { name: string; problem: string } {
	const normalized = trimSpace(name).normalize('NFC')
	if ([...normalized].length > MAX_DISPLAY_NAME_LENGTH) {
		return {
			name: normalized,
			problem: `Name is limited to ${MAX_DISPLAY_NAME_LENGTH} characters`
		}
	}
	if (/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/u.test(normalized)) {
		return {
			name: normalized,
			problem: 'Name cannot contain control or invisible characters'
		}
	}
	return { name: normalized, problem: '' }
}

/** The one-line calling-agent description rule the backend enforces. */
function checkCallingAgentDescription(value: string): string {
	if (trimSpace(value) === '') return 'Calling agent description is required'
	if (/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/u.test(value)) {
		return 'Calling agent description cannot contain control or invisible characters'
	}
	return ''
}

/** Install templates the mock catalog answers, keyed by canonical name:
 * the published connection definition behind a catalog entry's +. */
const CATALOG_INSTALL_TEMPLATES: Record<string, CatalogInstallTemplate> = {
	'io.github/github-mcp-server': {
		name: 'io.github/github-mcp-server',
		installName: 'GitHub',
		transports: ['http', 'stdio'],
		remote: {
			url: 'https://api.githubcopilot.com/mcp/',
			headerNames: ['Authorization']
		}
	},
	'io.microsoft/playwright': {
		name: 'io.microsoft/playwright',
		installName: 'Playwright',
		transports: ['stdio'],
		stdio: {
			command: 'npx',
			args: ['-y', '@playwright/mcp@latest'],
			envNames: ['PLAYWRIGHT_BROWSERS_PATH']
		}
	},
	'io.demo/featured-01': {
		name: 'io.demo/featured-01',
		installName: 'Featured 1',
		transports: ['http'],
		remote: {
			url: 'https://featured.example/mcp',
			headerNames: ['Authorization']
		}
	},
	'io.demo/featured-02': {
		name: 'io.demo/featured-02',
		installName: 'Featured 2',
		transports: ['stdio'],
		stdio: {
			command: 'npx',
			args: ['-y', '@demo/featured'],
			envNames: ['DEMO_TOKEN']
		}
	}
}

/**
 * The case fold of the schema's UNIQUE COLLATE NOCASE: ASCII letters only,
 * so 'Éclair' and 'éclair' are two names and 'Eclair' and 'eclair' one.
 */
function foldCase(name: string): string {
	return name.replace(/[A-Z]/g, (letter) => letter.toLowerCase())
}

/**
 * The backend's strings.TrimSpace: it cuts Unicode White_Space, so
 * U+0085 goes and U+FEFF stays. JS `\s` is nearly that set, with U+0085
 * missing and U+FEFF extra, so a cut character is `\s` or U+0085 and
 * never U+FEFF. JS `trim()` is not used where the backend trims.
 */
const EDGE_SPACE = /^(?:(?!\uFEFF)[\s\u0085])+|(?:(?!\uFEFF)[\s\u0085])+$/g

function trimSpace(text: string): string {
	return text.replace(EDGE_SPACE, '')
}

// parseProtocol reads a JSON protocol field the way the API's decoder
// does: absent or null is absent (the pointer field cannot tell them
// apart), a string is trimmed, and any other JSON type fails decode.
function parseProtocol(
	raw: unknown
): 'absent' | 'decode' | 'blank' | 'unnamed' | ProviderProtocol {
	if (raw === undefined || raw === null) return 'absent'
	if (typeof raw !== 'string') return 'decode'
	const protocol = trimSpace(raw)
	if (protocol === '') return 'blank'
	if (protocol === 'openai' || protocol === 'anthropic') return protocol
	return 'unnamed'
}

/**
 * The backend reads each optional field through a pointer, so a JSON
 * null is an absent field: it never overwrites what is stored.
 */
function omitNull<T extends object>(body: T): T {
	return Object.fromEntries(
		Object.entries(body).filter(([, value]) => value !== null)
	) as T
}

/** The cap the backend's handlers decode their JSON bodies under. */
const MAX_BODY_BYTES = 1 << 20
/** The login exchange is reached before any authentication. */
const MAX_LOGIN_BODY_BYTES = 64 << 10

/**
 * Read the body the way the backend's handler decodes it: JSON into a
 * struct, before anything else. JSON that is not an object is not that
 * shape and is a malformed body; `null` leaves the struct empty, so it
 * reads as an empty object here. Past the cap nothing is decoded.
 */
async function readBody<T extends object>(
	request: Request,
	maxBytes = MAX_BODY_BYTES
): Promise<T | HttpResponse<ErrorResponse>> {
	let text: string
	try {
		text = await request.text()
	} catch {
		text = ''
	}
	let body: unknown
	if (new TextEncoder().encode(text).byteLength <= maxBytes) {
		try {
			body = JSON.parse(text)
		} catch {
			// Not JSON: body stays undefined, which the check below rejects.
		}
	}
	if (body === null) body = {}
	if (typeof body !== 'object' || Array.isArray(body)) {
		return HttpResponse.json<ErrorResponse>(
			{ message: 'Invalid request body' },
			{ status: 400 }
		)
	}
	return body as T
}

/**
 * Build handlers over the given store. Handlers close over the store, so
 * each consumer gets isolated state.
 */
export function createHandlers(store: MockStore): HttpHandler[] {
	// Names are unique per table, ignoring case as the schema's
	// UNIQUE COLLATE NOCASE columns do.
	const nameTaken = <T extends { id: string; name: string }>(
		rows: T[],
		name: string,
		exceptId?: string
	): boolean =>
		rows.some(
			(row) =>
				row.id !== exceptId && foldCase(row.name) === foldCase(trimSpace(name))
		)

	// The tool_prefix column's UNIQUE COLLATE NOCASE: the prefix is ASCII,
	// so the case fold is exact.
	const prefixTaken = (
		rows: McpServerRow[],
		prefix: string,
		exceptId?: string
	): boolean =>
		rows.some(
			(row) =>
				row.id !== exceptId && foldCase(row.toolPrefix) === foldCase(prefix)
		)

	// AgentConfigWithIdentity. heartbeat is the saved row or the
	// disabled default; name/icon come from the stored identity.
	const buildDetail = (id: string): AgentConfigWithIdentity | null => {
		const config = store.configurations.get(id)
		const identity = store.agents.find((agent) => agent.id === id)
		if (!config || !identity) return null
		return {
			id,
			name: identity.name,
			icon: identity.icon,
			...config,
			heartbeat: store.heartbeats.get(id) ?? createDefaultHeartbeatConfig()
		}
	}

	// SubagentConfigWithIdentity. Subagents carry identity plus their
	// prompt texts — no heartbeat, cron jobs, or user context.
	const buildSubagentDetail = (
		id: string
	): SubagentConfigWithIdentity | null => {
		const config = store.subagentConfigurations.get(id)
		const identity = store.subagents.find((subagent) => subagent.id === id)
		if (!config || !identity) return null
		return { ...identity, ...config }
	}

	// The provider catalog answers like the backend: the stored apiKey
	// never leaves in a response (hasKey is the field); rows carry
	// custom model ids only.
	const providerView = (row: ProviderRow) => ({
		id: row.id,
		name: row.name,
		baseUrl: row.baseUrl,
		protocol: row.protocol,
		hasKey: row.apiKey !== '',
		models: [...row.models].sort((a, b) => a.id.localeCompare(b.id))
	})

	// System models for a row: the template's deterministic list for
	// a well-known base URL (mock stand-in for the live fetch), []
	// otherwise.
	const systemModelsFor = (row: Pick<ProviderRow, 'baseUrl'>) =>
		PROVIDER_SEED_DATA.find((seed) => seed.baseUrl === row.baseUrl)
			?.systemModels ?? []

	// The save-time connection check, deterministic in mock mode: the
	// sentinel key fails, everything else passes — keyed or keyless,
	// mirroring the backend's always-probe save.
	const connectionCheck = (apiKey: string) =>
		apiKey === 'bad-key'
			? HttpResponse.json(
					{
						message:
							'Connection check failed: endpoint rejected the request (401) — key missing or invalid'
					},
					{ status: 400 }
				)
			: null

	// --- MCP servers ----------------------------------------------

	// The backend hides userinfo in every endpoint it renders; the mock
	// mirrors it so a userinfo leak cannot hide behind mock mode.
	const maskedUrl = (raw: string): string => {
		try {
			const u = new URL(raw)
			if (u.username === '' && u.password === '') return raw
			u.username = '[redacted]'
			u.password = '[redacted]'
			return u.toString()
		} catch {
			return raw
		}
	}

	// The catalog detail the backend derives from the registry: a seed's
	// display facts plus the version (and fuller description) the
	// listing omits. Unknown names are undefined.
	const detailFor = (name: string): CatalogServerDetail | undefined => {
		const entry = [...store.catalogServers, ...store.catalogFeatured].find(
			(seed) => seed.name === name
		)
		if (!entry) return undefined
		const extra = CATALOG_DETAIL_OVERRIDES[name]
		return {
			...entry,
			description: extra?.description ?? entry.description,
			version: extra?.version ?? '1.0.0'
		}
	}

	// The listing's card shape: display facts the grid renders, nothing
	// more — the mock mirrors the trimmed wire contract. Only an authored
	// Featured value reaches a card; registry rows stay capability-free.
	const cardView = (entry: CatalogServerDetail): CatalogServer => ({
		name: entry.name,
		...(entry.title ? { title: entry.title } : {}),
		...(entry.description ? { description: entry.description } : {}),
		...(entry.iconUrl ? { iconUrl: entry.iconUrl } : {}),
		...(entry.oauthSupported !== undefined
			? { oauthSupported: entry.oauthSupported }
			: {})
	})

	// Wire view of one server row: key names only, the tool count
	// derived from the catalog, and the fields of the row's own
	// transport.
	const serverView = (row: McpServerRow): McpServer => ({
		id: row.id,
		name: row.name,
		authMode: 'manual',
		transport: row.transport,
		...(row.url ? { url: maskedUrl(row.url) } : {}),
		...(row.command ? { command: row.command } : {}),
		...((row.args ?? []).length ? { args: row.args } : {}),
		headerKeys: row.headerKeys,
		...((row.envKeys ?? []).length ? { envKeys: row.envKeys } : {}),
		...(row.inheritEnv ? { inheritEnv: true } : {}),
		...(row.timeoutMs ? { timeoutMs: row.timeoutMs } : {}),
		enabled: row.enabled,
		toolCount: store.tools.filter((tool) => tool.serverId === row.id).length,
		skippedToolCount: row.skippedToolCount,
		...(row.skippedTools?.length ? { skippedTools: row.skippedTools } : {}),
		catalogState: row.catalogState,
		allowPrivateNetwork: row.allowPrivateNetwork,
		allowPlaintext: row.allowPlaintext,
		...(row.lastError ? { lastError: row.lastError } : {}),
		...(row.instructions ? { instructions: row.instructions } : {}),
		...(row.catalog ? { catalog: row.catalog } : {})
	})

	// The agent tool listing's server rows: id, display name, this
	// agent's gate and the global blockers — the panel's whole server
	// surface.
	const agentServerView = (
		row: McpServerRow,
		gates: Map<string, boolean>
	): AgentMcpPreference => ({
		serverId: row.id,
		name: row.name,
		agentEnabled: gates.get(row.id) ?? false,
		serverEnabled: row.enabled,
		catalogState: row.catalogState
	})

	const discoveredFor = (id: string): McpDiscoveredTool[] =>
		store.tools
			.filter((tool) => tool.serverId === id)
			.map((tool) => ({
				id: tool.id,
				name: tool.name,
				description: tool.description
			}))

	// The one URL predicate: an absolute http(s) URL. It deliberately
	// stops at the scheme — the mock admits userinfo so render-side
	// masking has rows to mask (the backend rejects credentials at
	// validation) — and create, patch and draft prepare reach it through
	// transportProblem.
	const validateServerUrl = (url: string): string | null =>
		/^https?:\/\/.+/.test(url)
			? null
			: 'url must be an http(s) URL without embedded credentials'

	// The process fingerprint the backend stores in process_ack: command
	// plus args. Any change to either clears the acknowledgment.
	const fingerprint = (command: string, args: string[]): string =>
		JSON.stringify([command, args])

	const ackRequiredMessage =
		'stdio servers run a process with your privileges: acknowledge required'

	const ackNotApplicableMessage =
		'acknowledgeProcessExecution applies to stdio servers only'

	// The transport matrix, mirroring the backend's 400s: a stdio server
	// takes a command and no endpoint or destination approvals; an http
	// server takes an endpoint and no process fields.
	const transportProblem = (shape: {
		transport: string
		url?: string
		command?: string
		args?: string[]
		env?: Record<string, string>
		inheritEnv?: boolean
		headers?: Record<string, string>
		allowPrivateNetwork?: boolean
		allowPlaintext?: boolean
	}): string | null => {
		if (shape.transport === 'stdio') {
			if (shape.url) return 'stdio transport takes no endpoint url'
			if (Object.keys(shape.headers ?? {}).length > 0)
				return 'stdio transport takes no request headers'
			if (shape.allowPrivateNetwork || shape.allowPlaintext)
				return 'stdio transport has no destination approvals'
			return trimSpace(shape.command ?? '')
				? null
				: 'stdio transport needs a command'
		}
		if (shape.transport !== 'http')
			return `unsupported transport "${shape.transport}"`
		if (
			trimSpace(shape.command ?? '') ||
			(shape.args ?? []).length > 0 ||
			Object.keys(shape.env ?? {}).length > 0 ||
			shape.inheritEnv
		)
			return 'http transport takes no command, args or environment'
		return validateServerUrl(shape.url ?? '')
	}

	// The listing a save, refresh or install answers: the saved row and
	// the server's catalog rows.
	const listingResponse = (row: McpServerRow, status = 200) =>
		HttpResponse.json(
			{
				server: serverView(row),
				tools: discoveredFor(row.id)
			},
			{ status }
		)

	// The one entry the "skipped" and "paused" cases report: a tool
	// whose input schema nests deeper than the catalog's 32 levels.
	const SKIPPED_TOOL: McpSkippedTool = {
		position: 2,
		name: 'deep_tool',
		message: 'input schema nests deeper than 32 levels'
	}

	// A created mock server deterministically reports one echo tool;
	// a re-verified server re-reports it. Discovery installs it globally
	// on, like the backend's publisher.
	const seedServerTools = (id: string): void => {
		store.tools.push({
			id: `${id}:echo`,
			name: 'echo',
			description: 'Echoes its input text.',
			enabled: true,
			kind: 'mcp',
			serverId: id,
			definitionJson: JSON.stringify({
				name: 'echo',
				description: 'Echoes its input text.',
				inputSchema: {
					type: 'object',
					properties: { text: { type: 'string' } },
					required: ['text']
				}
			})
		})
	}

	// A vanished tool id drops every owner's opt-out: agents and
	// subagents keep separate maps but share the cascade.
	const pruneDisabledToolIds = (ids: readonly string[]): void => {
		for (const map of [store.agentDisabledTools, store.subagentDisabledTools])
			for (const disabled of map.values())
				for (const id of ids) disabled.delete(id)
	}

	// Deleting a server's tools cascades every owner's opt-out and its
	// server gate: the backend's FK cascade removes both rows.
	const dropServerTools = (id: string): void => {
		const dropped = store.tools
			.filter((tool) => tool.serverId === id)
			.map((tool) => tool.id)
		store.tools = store.tools.filter((tool) => tool.serverId !== id)
		pruneDisabledToolIds(dropped)
		for (const gates of [store.agentMcpGates, store.subagentMcpGates])
			for (const owner of gates.values()) owner.delete(id)
	}

	// A re-sync keeps still-reported tools and their switches: the mock's
	// healthy listing is the fixed "echo" set, so reconcile upserts it and
	// prunes only rows the listing omits — the backend's UpsertMcpTool
	// ON CONFLICT / DeleteVanishedMcpTools semantics.
	const reconcileServerTools = (id: string): void => {
		const kept = `${id}:echo`
		const dropped = store.tools
			.filter((tool) => tool.serverId === id && tool.id !== kept)
			.map((tool) => tool.id)
		store.tools = store.tools.filter((tool) => !dropped.includes(tool.id))
		pruneDisabledToolIds(dropped)
		if (!store.tools.some((tool) => tool.id === kept)) seedServerTools(id)
	}

	// The catalog row as the wire carries it: the stored definition is
	// read through the per-tool endpoint, never in the list.
	const toolView = (row: ToolRow): Tool => ({
		id: row.id,
		name: row.name,
		description: row.description,
		enabled: row.enabled,
		definitionChanged: false,
		kind: row.kind,
		...(row.serverId ? { serverId: row.serverId } : {})
	})

	// One agent's view of a tool: the global switch plus its own opt-out.
	const agentToolView = (
		tool: ToolRow,
		disabled: ReadonlySet<string>
	): AgentTool => ({
		id: tool.id,
		name: tool.name,
		description: tool.description,
		globalEnabled: tool.enabled,
		locallyDisabled: disabled.has(tool.id),
		kind: tool.kind,
		...(tool.serverId ? { serverId: tool.serverId } : {})
	})

	// One settings owner's preference maps. Agents and subagents keep
	// separate maps, so a subagent's switches never touch an agent's.
	interface ToolOwnerMaps {
		disabled: Map<string, Set<string>>
		gates: Map<string, Map<string, boolean>>
	}

	// One owner's listing: its own opt-outs and gate states over the
	// whole catalog and server set.
	const ownerListing = (id: string, maps: ToolOwnerMaps) => {
		const disabled = maps.disabled.get(id) ?? new Set<string>()
		const gates = maps.gates.get(id) ?? new Map<string, boolean>()
		return {
			tools: store.tools.map((tool) => agentToolView(tool, disabled)),
			servers: store.mcpServers.map((server) => agentServerView(server, gates))
		}
	}

	const AGENT_MAPS: ToolOwnerMaps = {
		disabled: store.agentDisabledTools,
		gates: store.agentMcpGates
	}
	const SUBAGENT_MAPS: ToolOwnerMaps = {
		disabled: store.subagentDisabledTools,
		gates: store.subagentMcpGates
	}

	// The two tool-management routes, parameterized only by path prefix,
	// owner existence and maps. Validation, writes and response assembly
	// stay single-sourced.
	const toolOwnerHandlers = (
		base: 'agent' | 'subagent',
		ownerExists: (id: string) => boolean,
		ownerMissing: (id: string) => string,
		maps: ToolOwnerMaps
	): HttpHandler[] => [
		http.get(`*/api/${base}/:id/tools`, ({ params }) => {
			const id = String(params.id)
			if (!ownerExists(id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: ownerMissing(id) },
					{ status: 404 }
				)
			}
			return HttpResponse.json(ownerListing(id, maps))
		}),

		// A pure gate flip — it never seeds or revokes a per-tool choice.
		http.patch(
			`*/api/${base}/:id/mcp/:serverId`,
			async ({ params, request }) => {
				const id = String(params.id)
				const body = await readBody<{ enabled?: boolean }>(request)
				if (body instanceof HttpResponse) return body
				if (body.enabled === undefined || body.enabled === null) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'enabled is required' },
						{ status: 400 }
					)
				}
				// The backend decodes into *bool: another type is a malformed body.
				if (typeof body.enabled !== 'boolean') {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid request body' },
						{ status: 400 }
					)
				}
				if (!ownerExists(id)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: ownerMissing(id) },
						{ status: 404 }
					)
				}
				const serverId = String(params.serverId)
				if (!store.mcpServers.some((server) => server.id === serverId)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `MCP server "${serverId}" not found` },
						{ status: 404 }
					)
				}
				const gates = maps.gates.get(id) ?? new Map<string, boolean>()
				gates.set(serverId, body.enabled)
				maps.gates.set(id, gates)
				return HttpResponse.json(ownerListing(id, maps))
			}
		),

		http.patch(
			`*/api/${base}/:id/tools/:toolId`,
			async ({ params, request }) => {
				const id = String(params.id)
				const body = await readBody<ToggleAgentToolRequest>(request)
				if (body instanceof HttpResponse) return body
				if (body.enabled === undefined || body.enabled === null) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'enabled is required' },
						{ status: 400 }
					)
				}
				// The backend decodes into *bool: another type is a malformed body.
				if (typeof body.enabled !== 'boolean') {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid request body' },
						{ status: 400 }
					)
				}
				if (!ownerExists(id)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: ownerMissing(id) },
						{ status: 404 }
					)
				}
				const toolId = String(params.toolId)
				const tool = store.tools.find((row) => row.id === toolId)
				if (!tool) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `Tool "${toolId}" not found` },
						{ status: 404 }
					)
				}
				const disabled = maps.disabled.get(id) ?? new Set<string>()
				// Disabling records an opt-out; enabling clears it and the tool
				// is inherited again.
				if (body.enabled) disabled.delete(toolId)
				else disabled.add(toolId)
				maps.disabled.set(id, disabled)
				return HttpResponse.json(ownerListing(id, maps))
			}
		)
	]

	return [
		// The list mirrors the backend query: system ids (the `_` prefix)
		// never appear. Per-id endpoints (config, thread) resolve them
		// from the same stored identities.

		http.get('*/api/agents', () =>
			HttpResponse.json<GetAgentsResponse>({
				agents: store.agents.filter((agent) => !agent.id.startsWith('_'))
			})
		),

		http.post('*/api/auth/exchange', async ({ request }) => {
			const body = await readBody<{ token: string }>(
				request,
				MAX_LOGIN_BODY_BYTES
			)
			if (body instanceof HttpResponse) return body
			if (body.token !== store.token) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Invalid token' },
					{ status: 401 }
				)
			}
			return new HttpResponse(null, {
				status: 200,
				headers: {
					'Set-Cookie':
						'ava_session=mock-session; Path=/; HttpOnly; SameSite=Strict'
				}
			})
		}),

		http.get('*/api/auth/me', ({ request }) =>
			request.headers.get('cookie')?.includes('ava_session=')
				? new HttpResponse(null, { status: 200 })
				: HttpResponse.json<ErrorResponse>(
						{ message: 'No session' },
						{ status: 401 }
					)
		),

		http.post(
			'*/api/auth/logout',
			() =>
				new HttpResponse(null, {
					status: 204,
					headers: {
						'Set-Cookie':
							'ava_session=; Path=/; Max-Age=0; HttpOnly; SameSite=Strict'
					}
				})
		),

		// Per-agent thread, matching the backend: one thread per page,
		// the no-cursor read starting at the active one, and the
		// cursor walking inside a thread and across its predecessor
		// boundary. Known agents serve their thread page (only the
		// superagent has messages today; others page empty), unknown
		// agents 404.
		http.get('*/api/agent/:id/thread', ({ request, params }) => {
			const url = new URL(request.url)
			const id = String(params.id)
			const known = store.agents.some((agent) => agent.id === id)
			if (!known) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			const threads = store.threads.get(id) ?? []
			const active = threads.at(-1)
			// The backend clamps a page to 100 and floors it at 1.
			const limit = Math.min(
				100,
				Math.max(1, Number(url.searchParams.get('limit')) || 20)
			)
			const raw = url.searchParams.get('cursor')

			let thread = active
			let anchorId = ''
			if (raw) {
				const cut = raw.indexOf(':')
				if (cut < 0) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid cursor' },
						{ status: 400 }
					)
				}
				const threadId = raw.slice(0, cut)
				anchorId = raw.slice(cut + 1)
				thread = threads.find((candidate) => candidate.id === threadId)
				if (!thread) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid cursor' },
						{ status: 400 }
					)
				}
				if (
					anchorId &&
					!thread.messages.some((message) => message.id === anchorId)
				) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid cursor' },
						{ status: 400 }
					)
				}
			}
			if (!thread) {
				// Every agent owns a thread from creation; a known agent
				// without a stored row gets one minted now, so the id it
				// answers is stable across reads.
				const seeded = {
					id: crypto.randomUUID(),
					previousId: null,
					createdAt: new Date().toISOString(),
					messages: []
				}
				store.threads.set(id, [seeded])
				return HttpResponse.json({
					items: [],
					nextCursor: null,
					threadId: seeded.id
				})
			}

			// Newest-first storage: the page starts below the anchor.
			const start = anchorId
				? thread.messages.findIndex((message) => message.id === anchorId) + 1
				: 0
			const window = thread.messages.slice(start, start + limit + 1)
			const hasOlder = window.length > limit
			const rows = hasOlder ? window.slice(0, limit) : window

			// The wire answers oldest→newest.
			const items = [...rows].reverse()
			let nextCursor: string | null = null
			if (hasOlder) {
				nextCursor = `${thread.id}:${rows[rows.length - 1].id}`
			} else if (thread.previousId) {
				// The thread is exhausted: its boundary leads the page,
				// then the predecessor's newest page follows.
				items.unshift({
					id: thread.id,
					role: 'divider',
					content: thread.kind === 'compacted' ? 'Compacted' : 'New session',
					createdAt: thread.createdAt
				} as (typeof items)[number])
				nextCursor = `${thread.previousId}:`
			}
			return HttpResponse.json({ items, nextCursor, threadId: thread.id })
		}),

		http.get('*/api/agent/:id/activity', ({ request, params }) => {
			const id = String(params.id)
			if (!store.agents.some((agent) => agent.id === id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			const url = new URL(request.url)
			const items = store.activity.get(id) ?? []
			const cursor = url.searchParams.get('cursor')
			if (cursor && !items.some((item) => item.id === cursor)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Invalid cursor' },
					{ status: 400 }
				)
			}
			return HttpResponse.json(
				paginate(
					items,
					Math.max(1, Number(url.searchParams.get('limit')) || 20),
					cursor
				)
			)
		}),

		http.get('*/api/agent/:id/config', ({ params }) => {
			const id = String(params.id)
			const detail = buildDetail(id)
			if (!detail) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			return HttpResponse.json(detail)
		}),

		http.patch('*/api/agent/:id/config', async ({ request, params }) => {
			const id = String(params.id)
			const body = await readBody<
				Partial<AgentConfig> & Partial<Pick<AgentIdentity, 'name' | 'icon'>>
			>(request)
			if (body instanceof HttpResponse) return body
			const current = store.configurations.get(id)
			if (!current) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			// name/icon update the list entry, text updates the config;
			// heartbeat has its own endpoint.
			const { name, icon, soul, heartbeat: _hb, ...configText } = omitNull(body)
			// Null is not a name: the backend treats JSON null as an absent
			// field, so the mock does too. The name is normalised before
			// every rule runs, and the normalised value is what is stored.
			let nextName: string | undefined
			if (typeof name === 'string') {
				const checked = checkName(name)
				if (!checked.name) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Agent name is required' },
						{ status: 400 }
					)
				}
				if (checked.problem) {
					return HttpResponse.json<ErrorResponse>(
						{ message: checked.problem },
						{ status: 400 }
					)
				}
				nextName = checked.name
				if (nameTaken(store.agents, nextName, id)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `An agent named "${nextName}" already exists` },
						{ status: 409 }
					)
				}
			}
			const next: Omit<AgentConfig, 'heartbeat'> = {
				...current,
				...configText,
				...(soul !== undefined && { soul })
			}
			store.configurations.set(id, next)
			// Keep the stored identity in sync so refetches reflect
			// renames/icon changes.
			store.agents = store.agents.map((agent) =>
				agent.id === id
					? {
							...agent,
							...(nextName !== undefined && { name: nextName }),
							...(icon !== undefined && { icon: icon as AgentIconName })
						}
					: agent
			)
			return HttpResponse.json(buildDetail(id))
		}),

		// The heartbeat row: one per agent, written whole.
		http.patch('*/api/agent/:id/heartbeat', async ({ request, params }) => {
			const id = String(params.id)
			const heartbeat = await readBody<HeartbeatConfig>(request)
			if (heartbeat instanceof HttpResponse) return heartbeat
			if (!store.configurations.has(id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			if (halfAModel(heartbeat.model)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'model needs both id and providerId' },
					{ status: 400 }
				)
			}
			// The backend stores its four columns and drops every other
			// key; an absent field lands as its zero value.
			store.heartbeats.set(id, {
				model: heartbeat.model,
				enabled: heartbeat.enabled ?? false,
				duration: heartbeat.duration ?? '',
				content: heartbeat.content ?? ''
			})
			return HttpResponse.json(buildDetail(id))
		}),

		// Cron jobs: per-row endpoints, fetched lazily — the list only
		// loads when the Cron Jobs panel opens. A cronExpression is
		// carried only while the frequency is 'custom'; any other
		// pairing answers 400, the same row rule the backend enforces.
		http.get('*/api/agent/:id/cron-jobs', ({ params }) => {
			const id = String(params.id)
			if (!store.configurations.has(id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			return HttpResponse.json({ cronJobs: store.cronJobs.get(id) ?? [] })
		}),

		http.post('*/api/agent/:id/cron-jobs', async ({ request, params }) => {
			const id = String(params.id)
			const body = await readBody<CronJob>(request)
			if (body instanceof HttpResponse) return body
			if (!store.configurations.has(id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			if (cronExpressionRefused(body)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'cronExpression applies only to frequency "custom"' },
					{ status: 400 }
				)
			}
			if (halfAModel(body.model)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'model needs both id and providerId' },
					{ status: 400 }
				)
			}
			const stored = { ...body, id: crypto.randomUUID() }
			const jobs = store.cronJobs.get(id) ?? []
			store.cronJobs.set(id, [...jobs, stored])
			return HttpResponse.json(stored, { status: 201 })
		}),

		http.patch(
			'*/api/agent/:id/cron-jobs/:jobId',
			async ({ request, params }) => {
				const id = String(params.id)
				const jobId = String(params.jobId)
				const job = await readBody<CronJob>(request)
				if (job instanceof HttpResponse) return job
				const jobs = store.cronJobs.get(id) ?? []
				if (!jobs.some((existing) => existing.id === jobId)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `Cron job "${jobId}" not found` },
						{ status: 404 }
					)
				}
				if (cronExpressionRefused(job)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'cronExpression applies only to frequency "custom"' },
						{ status: 400 }
					)
				}
				if (halfAModel(job.model)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'model needs both id and providerId' },
						{ status: 400 }
					)
				}
				const stored = { ...job, id: jobId }
				store.cronJobs.set(
					id,
					jobs.map((existing) => (existing.id === jobId ? stored : existing))
				)
				return HttpResponse.json(stored)
			}
		),

		http.delete('*/api/agent/:id/cron-jobs/:jobId', ({ params }) => {
			const id = String(params.id)
			const jobId = String(params.jobId)
			const jobs = store.cronJobs.get(id) ?? []
			if (!jobs.some((job) => job.id === jobId)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Cron job "${jobId}" not found` },
					{ status: 404 }
				)
			}
			store.cronJobs.set(
				id,
				jobs.filter((job) => job.id !== jobId)
			)
			return new HttpResponse(null, { status: 204 })
		}),

		// Create: the server mints the id; the name must be non-blank
		// and free (ignoring case).
		http.post('*/api/agent', async ({ request }) => {
			const body = await readBody<
				Partial<Pick<AgentIdentity, 'name' | 'icon'>> & AgentConfig
			>(request)
			if (body instanceof HttpResponse) return body
			const checked = checkName(body.name ?? '')
			if (!checked.name) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Agent name is required' },
					{ status: 400 }
				)
			}
			if (checked.problem) {
				return HttpResponse.json<ErrorResponse>(
					{ message: checked.problem },
					{ status: 400 }
				)
			}
			const storedName = checked.name
			if (nameTaken(store.agents, storedName)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `An agent named "${storedName}" already exists` },
					{ status: 409 }
				)
			}

			const id = crypto.randomUUID()

			// Create ignores heartbeat/cronJobs like the backend (they
			// have their own endpoints); userContext persists with the
			// row, also like the backend.
			store.configurations.set(id, {
				soul: body.soul,
				userContext: body.userContext,
				operatingInstructions: body.operatingInstructions,
				toolsContext: body.toolsContext
			})
			const agent: AgentIdentity = {
				id,
				name: storedName,
				icon: body.icon as AgentIconName
			}
			store.agents.push(agent)
			// A new agent inherits the catalog: no per-tool rows are
			// written, and its own empty thread is seeded like the backend
			// does in the creation transaction.
			store.agentDisabledTools.set(id, new Set())
			store.threads.set(id, [
				{
					id: crypto.randomUUID(),
					previousId: null,
					createdAt: new Date().toISOString(),
					messages: []
				}
			])
			return HttpResponse.json({ id }, { status: 201 })
		}),

		// Subagents: the list mirrors the backend query (creation
		// order), and the per-id endpoints answer 404 with the
		// backend's message for unknown ids.
		http.get('*/api/subagents', () =>
			HttpResponse.json<GetSubagentsResponse>({ subagents: store.subagents })
		),

		http.get('*/api/subagent/:id/config', ({ params }) => {
			const detail = buildSubagentDetail(String(params.id))
			if (!detail) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Subagent "${String(params.id)}" not found` },
					{ status: 404 }
				)
			}
			return HttpResponse.json(detail)
		}),

		http.patch('*/api/subagent/:id/config', async ({ request, params }) => {
			const id = String(params.id)
			const parsed = await readBody<
				Partial<SubagentConfig> &
					Partial<Pick<SubagentIdentity, 'name' | 'icon'>>
			>(request)
			if (parsed instanceof HttpResponse) return parsed
			const body = omitNull(parsed)
			// model is the one field the backend reads raw: an explicit
			// null clears the override instead of being an absent field.
			const model = parsed.model
			const current = store.subagentConfigurations.get(id)
			if (!current) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Subagent "${id}" not found` },
					{ status: 404 }
				)
			}
			// Null is not a name: the backend treats JSON null as an absent
			// field, so the mock does too. The name is normalised before
			// every rule runs, and the normalised value is what is stored.
			let nextName: string | undefined
			if (typeof body.name === 'string') {
				const checked = checkName(body.name)
				if (!checked.name) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Subagent name is required' },
						{ status: 400 }
					)
				}
				if (checked.problem) {
					return HttpResponse.json<ErrorResponse>(
						{ message: checked.problem },
						{ status: 400 }
					)
				}
				nextName = checked.name
			}
			if (
				body.callingAgentDescription !== undefined &&
				body.callingAgentDescription !== null
			) {
				if (typeof body.callingAgentDescription !== 'string') {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid request body' },
						{ status: 400 }
					)
				}
				const problem = checkCallingAgentDescription(
					body.callingAgentDescription
				)
				if (problem) {
					return HttpResponse.json<ErrorResponse>(
						{ message: problem },
						{ status: 400 }
					)
				}
			}
			// null clears the override; an object must name a real provider.
			if (model != null) {
				if (
					!model.id ||
					!model.providerId ||
					!store.providers.some((provider) => provider.id === model.providerId)
				) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid model selection' },
						{ status: 400 }
					)
				}
			}
			// The unique index answers at the write, after every field rule.
			if (nextName !== undefined && nameTaken(store.subagents, nextName, id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `A subagent named "${nextName}" already exists` },
					{ status: 409 }
				)
			}
			// Present fields overwrite; absent fields keep their stored
			// value. soul replaces both columns as a unit.
			store.subagentConfigurations.set(id, {
				...current,
				...(typeof body.callingAgentDescription === 'string' && {
					callingAgentDescription: body.callingAgentDescription
				}),
				...(model !== undefined && { model }),
				...(body.soul !== undefined && { soul: body.soul }),
				...(body.operatingInstructions !== undefined && {
					operatingInstructions: body.operatingInstructions
				}),
				...(body.toolsContext !== undefined && {
					toolsContext: body.toolsContext
				})
			})
			// Keep the list entry in sync so refetches reflect
			// renames/icon changes, like the backend.
			store.subagents = store.subagents.map((subagent) =>
				subagent.id === id
					? {
							...subagent,
							...(nextName !== undefined && { name: nextName }),
							...(body.icon !== undefined && {
								icon: body.icon as AgentIconName
							})
						}
					: subagent
			)
			return HttpResponse.json(buildSubagentDetail(id))
		}),

		http.delete('*/api/subagent/:id', ({ params }) => {
			const id = String(params.id)
			if (!store.subagentConfigurations.has(id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Subagent "${id}" not found` },
					{ status: 404 }
				)
			}
			store.subagentConfigurations.delete(id)
			store.subagents = store.subagents.filter((subagent) => subagent.id !== id)
			// The DB cascade for this owner's preferences: they are
			// deleted with the subagent, never left behind.
			store.subagentDisabledTools.delete(id)
			store.subagentMcpGates.delete(id)
			// The DB's ON DELETE CASCADE: the deleted subagent's pairs go
			// with it, leaving every other pair untouched.
			for (const memberships of store.subagentMemberships.values()) {
				memberships.delete(id)
			}
			return new HttpResponse(null, { status: 204 })
		}),

		// Team memberships: the inverse read behind the Used by list.
		// Every stored identity is included once, system ones too.
		http.get('*/api/subagent/:id/agents', ({ params }) => {
			const id = String(params.id)
			if (!store.subagentConfigurations.has(id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Subagent "${id}" not found` },
					{ status: 404 }
				)
			}
			const agents: AgentWithMembership[] = store.agents.map((agent) => ({
				...agent,
				enabled: store.subagentMemberships.get(agent.id)?.get(id) ?? false
			}))
			return HttpResponse.json({ agents })
		}),

		// The forward read: every configuration, disabled rows included.
		http.get('*/api/agent/:id/subagents', ({ params }) => {
			const id = String(params.id)
			if (!store.agents.some((agent) => agent.id === id)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Agent "${id}" not found` },
					{ status: 404 }
				)
			}
			const subagents: SubagentWithMembership[] = store.subagents.map(
				(subagent) => ({
					...subagent,
					enabled: store.subagentMemberships.get(id)?.get(subagent.id) ?? false
				})
			)
			return HttpResponse.json({ subagents })
		}),

		// The one membership write: desired state per pair, confirmed by
		// the response. Never touches configuration or thread state.
		http.patch(
			'*/api/agent/:id/subagents/:subagentId',
			async ({ request, params }) => {
				const agentId = String(params.id)
				const subagentId = String(params.subagentId)
				const body = await readBody<{ enabled?: unknown }>(request)
				if (body instanceof HttpResponse) return body
				if (body.enabled === undefined || body.enabled === null) {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'enabled is required' },
						{ status: 400 }
					)
				}
				if (typeof body.enabled !== 'boolean') {
					return HttpResponse.json<ErrorResponse>(
						{ message: 'Invalid request body' },
						{ status: 400 }
					)
				}
				if (!store.agents.some((agent) => agent.id === agentId)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `Agent "${agentId}" not found` },
						{ status: 404 }
					)
				}
				if (!store.subagentConfigurations.has(subagentId)) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `Subagent "${subagentId}" not found` },
						{ status: 404 }
					)
				}
				let memberships = store.subagentMemberships.get(agentId)
				if (!memberships) {
					memberships = new Map()
					store.subagentMemberships.set(agentId, memberships)
				}
				memberships.set(subagentId, body.enabled)
				return HttpResponse.json({
					agentId,
					subagentId,
					enabled: body.enabled
				})
			}
		),

		// Create: the server mints the id; the name must be non-blank
		// and free (ignoring case).
		http.post('*/api/subagent', async ({ request }) => {
			const body = await readBody<
				Partial<Pick<SubagentIdentity, 'name' | 'icon'>> &
					Partial<SubagentConfig>
			>(request)
			if (body instanceof HttpResponse) return body
			const checked = checkName(body.name ?? '')
			if (!checked.name) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Subagent name is required' },
					{ status: 400 }
				)
			}
			if (checked.problem) {
				return HttpResponse.json<ErrorResponse>(
					{ message: checked.problem },
					{ status: 400 }
				)
			}
			const storedName = checked.name
			const rawDescription = body.callingAgentDescription
			if (
				rawDescription !== undefined &&
				rawDescription !== null &&
				typeof rawDescription !== 'string'
			) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Invalid request body' },
					{ status: 400 }
				)
			}
			const callingAgentDescription = rawDescription ?? ''
			const descriptionProblem = checkCallingAgentDescription(
				callingAgentDescription
			)
			if (descriptionProblem) {
				return HttpResponse.json<ErrorResponse>(
					{ message: descriptionProblem },
					{ status: 400 }
				)
			}
			const model = body.model ?? null
			if (
				model !== null &&
				(!model.id ||
					!model.providerId ||
					!store.providers.some((provider) => provider.id === model.providerId))
			) {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Invalid model selection' },
					{ status: 400 }
				)
			}
			if (nameTaken(store.subagents, storedName)) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `A subagent named "${storedName}" already exists` },
					{ status: 409 }
				)
			}

			const id = crypto.randomUUID()

			store.subagentConfigurations.set(id, {
				callingAgentDescription,
				model,
				soul: body.soul ?? { personality: '', identity: '' },
				operatingInstructions: body.operatingInstructions ?? '',
				toolsContext: body.toolsContext ?? ''
			})
			store.subagents.push({
				id,
				name: storedName,
				icon: (body.icon ?? 'bot') as AgentIconName
			})
			// Inheritance is the default: no per-tool rows are written.
			store.subagentDisabledTools.set(id, new Set())
			store.subagentMcpGates.set(id, new Map())
			return HttpResponse.json({ id }, { status: 201 })
		}),

		// The provider catalog. GET answers the merged view; writes:
		// opaque uuid ids (nothing derives from the name), custom
		// model ids as typed, and keyed saves pass a connection check
		// (the sentinel key 'bad-key' fails it deterministically).
		http.get('*/api/providers', () =>
			HttpResponse.json({
				providers: store.providers.map(providerView)
			})
		),

		// Merged catalog: starters' system lists plus custom ids.
		http.get('*/api/models', () => {
			const names: string[] = []
			const grouped: Record<
				string,
				Array<{ id: string; providerId: string }>
			> = {}
			for (const row of store.providers) {
				const seen = new Set<string>()
				const ids: string[] = []
				for (const id of [
					...row.models.map((m) => m.id),
					...systemModelsFor(row)
				]) {
					if (seen.has(id)) continue
					seen.add(id)
					ids.push(id)
				}
				if (ids.length === 0) continue
				const entries = ids
					.map((id) => ({ id, providerId: row.id }))
					.sort((a, b) => a.id.localeCompare(b.id))
				const existing = grouped[row.name]
				if (existing) {
					grouped[row.name] = [...existing, ...entries].sort((a, b) =>
						a.id.localeCompare(b.id)
					)
				} else {
					names.push(row.name)
					grouped[row.name] = entries
				}
			}
			return HttpResponse.json({
				groups: names.map((name) => ({
					providerName: name,
					models: grouped[name]
				}))
			})
		}),

		// One provider's system model ids, for the settings-page expand.
		http.get('*/api/providers/:id/models', ({ params }) => {
			const id = String(params.id)
			const row = store.providers.find((provider) => provider.id === id)
			if (!row) {
				return HttpResponse.json(
					{ message: `Provider "${id}" not found` },
					{ status: 404 }
				)
			}
			return HttpResponse.json({
				systemModels: systemModelsFor(row)
			})
		}),

		// One catalog row: the built-in plugin page's read, then the
		// global switch.
		http.get('*/api/tools/:id', ({ params }) => {
			const id = String(params.id)
			const row = store.tools.find((tool) => tool.id === id)
			if (!row) {
				return HttpResponse.json(
					{ message: `Tool "${id}" not found` },
					{ status: 404 }
				)
			}
			return HttpResponse.json(toolView(row))
		}),

		http.patch('*/api/tools/:id', async ({ params, request }) => {
			const id = String(params.id)
			const body = await readBody<ToggleToolRequest>(request)
			if (body instanceof HttpResponse) return body
			if (body.enabled === undefined || body.enabled === null) {
				return HttpResponse.json(
					{ message: 'enabled is required' },
					{ status: 400 }
				)
			}
			// The backend decodes into *bool: another type is a malformed body.
			if (typeof body.enabled !== 'boolean') {
				return HttpResponse.json(
					{ message: 'Invalid request body' },
					{ status: 400 }
				)
			}
			const row = store.tools.find((tool) => tool.id === id)
			if (!row) {
				return HttpResponse.json(
					{ message: `Tool "${id}" not found` },
					{ status: 404 }
				)
			}
			row.enabled = body.enabled
			return HttpResponse.json(toolView(row))
		}),

		// The Plugins sidebar's lean listing: entries and global switches
		// only — detail data is each page's own read.
		http.get('*/api/plugins/installed', () =>
			HttpResponse.json<GetInstalledResponse>({
				servers: store.mcpServers.map((row) => ({
					id: row.id,
					name: row.name,
					enabled: row.enabled
				})),
				builtinTools: store.tools
					.filter((tool) => tool.kind === 'builtin')
					.map((tool) => ({
						id: tool.id,
						name: tool.name,
						enabled: tool.enabled
					}))
			})
		),

		// One server with its persisted tool rows: the installed MCP
		// page's read.
		http.get('*/api/mcp/servers/:id', ({ params }) => {
			const id = String(params.id)
			const row = store.mcpServers.find((server) => server.id === id)
			if (!row) {
				return HttpResponse.json(
					{ message: `MCP server "${id}" not found` },
					{ status: 404 }
				)
			}
			return HttpResponse.json<GetMcpServerResponse>({
				server: serverView(row),
				tools: store.tools.filter((tool) => tool.serverId === id).map(toolView)
			})
		}),

		http.get('*/api/catalog/servers', ({ request }) => {
			const url = new URL(request.url)
			// Empty means registry, mirroring the backend's omission default.
			const source = url.searchParams.get('source') || 'registry'
			if (source !== 'featured' && source !== 'registry') {
				return HttpResponse.json(
					{ message: 'Unknown catalog source' },
					{ status: 400 }
				)
			}
			const pool =
				source === 'featured' ? store.catalogFeatured : store.catalogServers
			const search = trimSpace(
				url.searchParams.get('search') ?? ''
			).toLowerCase()
			if (search.length > 0 && search.length < 3) {
				return HttpResponse.json(
					{ message: 'Search must contain at least 3 characters' },
					{ status: 400 }
				)
			}
			// strconv.Atoi, then the 1..100 range, as the backend: a
			// non-numeric or out-of-range limit is a 400, never clamped.
			const rawLimit = url.searchParams.get('limit')
			let limit = 20
			if (rawLimit !== null && rawLimit !== '') {
				if (!/^[+-]?\d+$/.test(rawLimit)) {
					return HttpResponse.json(
						{ message: 'Invalid limit' },
						{ status: 400 }
					)
				}
				limit = Number(rawLimit)
				if (limit < 1 || limit > 100) {
					return HttpResponse.json(
						{ message: 'Invalid limit' },
						{ status: 400 }
					)
				}
			}
			const matched = pool.filter((s) => s.name.toLowerCase().includes(search))
			const rawCursor = url.searchParams.get('cursor') ?? ''
			let cursor = 0
			if (rawCursor !== '') {
				// strconv.Atoi on the offset, then the backend's bounds: at
				// least 1 and strictly inside the match count — a cursor past
				// the last match is invalid, not an empty page. The f:
				// dialect is the mock's own paging format for both pools —
				// opaque to the UI, like real cursors.
				const digits = rawCursor.slice(2)
				const invalid = () =>
					HttpResponse.json(
						{ message: 'Invalid featured cursor' },
						{ status: 400 }
					)
				if (!rawCursor.startsWith('f:') || !/^[+-]?\d+$/.test(digits)) {
					return invalid()
				}
				const offset = Number(digits)
				if (
					!Number.isSafeInteger(offset) ||
					offset < 1 ||
					offset >= matched.length
				) {
					return invalid()
				}
				cursor = offset
			}
			const slice = matched.slice(cursor, cursor + limit)
			return HttpResponse.json<GetCatalogServersResponse>({
				servers: slice.map(cardView),
				nextCursor: cursor + limit < matched.length ? `f:${cursor + limit}` : ''
			})
		}),

		http.get('*/api/catalog/server', ({ request }) => {
			const name = new URL(request.url).searchParams.get('name') ?? ''
			if (!name) {
				return HttpResponse.json(
					{ message: 'Missing server name' },
					{ status: 400 }
				)
			}
			const detail = detailFor(name)
			if (!detail) {
				return HttpResponse.json(
					{ message: 'Server not found in registry' },
					{ status: 404 }
				)
			}
			return HttpResponse.json<CatalogServerDetail>(detail)
		}),

		http.get('*/api/catalog/install', ({ request }) => {
			const name = new URL(request.url).searchParams.get('name') ?? ''
			if (!name) {
				return HttpResponse.json(
					{ message: 'Missing server name' },
					{ status: 400 }
				)
			}
			if (!Object.hasOwn(CATALOG_INSTALL_TEMPLATES, name)) {
				return HttpResponse.json(
					{ message: 'Server not found in registry' },
					{ status: 404 }
				)
			}
			return HttpResponse.json(CATALOG_INSTALL_TEMPLATES[name])
		}),

		http.post('*/api/mcp/oauth/prepare', async ({ request }) => {
			const body = (await request.json()) as PrepareOAuthRequest
			const targets =
				(body.catalogName ? 1 : 0) +
				(body.serverId ? 1 : 0) +
				(body.request ? 1 : 0)
			if (targets !== 1) {
				return HttpResponse.json(
					{
						message: 'Provide exactly one of catalogName, serverId or request'
					},
					{ status: 400 }
				)
			}
			if (body.serverId) {
				const row = store.mcpServers.find(
					(server) => server.id === body.serverId
				)
				if (!row) {
					return HttpResponse.json(
						{ message: 'That plugin or server was not found' },
						{ status: 404 }
					)
				}
				return HttpResponse.json<PrepareOAuthResponse>({
					attemptId: `attempt-${row.id}`,
					authorizeUrl: 'https://provider.example/authorize?state=mock'
				})
			}
			// A draft signs the dialog's own fields in: create's timeout,
			// transport and acknowledgment rules first, then the HTTP-only,
			// Authorization, catalog name, name, prefix and catalog entry
			// checks.
			const draft = body.request
			if (draft) {
				const timeoutMs = draft.timeoutMs ?? undefined
				if (
					timeoutMs !== undefined &&
					(timeoutMs <= 0 || timeoutMs > 600_000)
				) {
					return HttpResponse.json(
						{ message: 'timeoutMs must be between 1 and 600000' },
						{ status: 400 }
					)
				}
				const rawTransport: unknown = draft.transport
				if (rawTransport != null && typeof rawTransport !== 'string') {
					return HttpResponse.json(
						{ message: 'Invalid request body' },
						{ status: 400 }
					)
				}
				const requestedTransport =
					typeof rawTransport === 'string' ? rawTransport : ''
				if (
					requestedTransport !== '' &&
					requestedTransport !== 'http' &&
					requestedTransport !== 'stdio'
				) {
					return HttpResponse.json(
						{ message: `unsupported transport "${requestedTransport}"` },
						{ status: 400 }
					)
				}
				const transport = requestedTransport === 'stdio' ? 'stdio' : 'http'
				const shapeProblem = transportProblem({
					transport,
					url: draft.url,
					command: draft.command,
					args: draft.args,
					env: draft.env,
					inheritEnv: draft.inheritEnv,
					headers: draft.headers,
					allowPrivateNetwork: draft.allowPrivateNetwork,
					allowPlaintext: draft.allowPlaintext
				})
				if (shapeProblem) {
					return HttpResponse.json({ message: shapeProblem }, { status: 400 })
				}
				if (transport === 'stdio' && !draft.acknowledgeProcessExecution) {
					return HttpResponse.json(
						{ message: ackRequiredMessage },
						{ status: 400 }
					)
				}
				if (transport === 'http' && draft.acknowledgeProcessExecution) {
					return HttpResponse.json(
						{ message: ackNotApplicableMessage },
						{ status: 400 }
					)
				}
				if (transport !== 'http') {
					return HttpResponse.json(
						{ message: 'Only HTTP servers support sign-in' },
						{ status: 400 }
					)
				}
				const headers: Record<string, unknown> = draft.headers ?? {}
				for (const value of Object.values(headers)) {
					if (value !== null && typeof value !== 'string') {
						return HttpResponse.json(
							{ message: 'Invalid request body' },
							{ status: 400 }
						)
					}
				}
				for (const [key, value] of Object.entries(headers)) {
					if (key.toLowerCase() !== 'authorization') continue
					if (typeof value !== 'string' || value.trim() === '') continue
					return HttpResponse.json(
						{
							message:
								'The sign-in manages the Authorization header; remove it from the request.'
						},
						{ status: 400 }
					)
				}
				const catalogName = trimSpace(draft.catalogName ?? '')
				if (catalogName.length > 256) {
					return HttpResponse.json(
						{ message: 'Catalog name too long' },
						{ status: 400 }
					)
				}
				const checked = checkServerName(draft.name ?? '')
				if (checked.problem) {
					return HttpResponse.json(
						{ message: checked.problem },
						{ status: 400 }
					)
				}
				const prefix = serverPrefix(checked.name)
				if (prefixTaken(store.mcpServers, prefix)) {
					return HttpResponse.json(
						{
							message: `Another server already uses the tool prefix "${prefix}". Change the name.`
						},
						{ status: 409 }
					)
				}
				if (catalogName && !detailFor(catalogName)) {
					return HttpResponse.json(
						{ message: 'That plugin is no longer available in the catalog' },
						{ status: 400 }
					)
				}
				return HttpResponse.json<PrepareOAuthResponse>({
					attemptId: 'attempt-draft',
					authorizeUrl: 'https://provider.example/authorize?state=mock'
				})
			}
			const catalogName = body.catalogName ?? ''
			const installName = CATALOG_INSTALL_TEMPLATES[catalogName]?.installName
			const checked = checkServerName(installName || catalogName)
			if (checked.problem) {
				return HttpResponse.json({ message: checked.problem }, { status: 400 })
			}
			const prefix = serverPrefix(checked.name)
			if (prefixTaken(store.mcpServers, prefix)) {
				return HttpResponse.json(
					{
						message: `Another server already uses the tool prefix "${prefix}". Change the name.`
					},
					{ status: 409 }
				)
			}
			return HttpResponse.json<PrepareOAuthResponse>({
				attemptId: `attempt-${catalogName}`,
				authorizeUrl: 'https://provider.example/authorize?state=mock'
			})
		}),

		http.post('*/api/mcp/oauth/attempts/:id/start', ({ params }) =>
			HttpResponse.json<StartOAuthResponse>({
				authorizeUrl: `https://provider.example/authorize?state=${String(params.id)}`
			})
		),

		http.post('*/api/mcp/servers', async ({ request }) => {
			const body = await readBody<CreateMcpServerRequest>(request)
			if (body instanceof HttpResponse) return body
			const checked = checkServerName(body.name ?? '')
			if (checked.problem) {
				return HttpResponse.json({ message: checked.problem }, { status: 400 })
			}
			const name = checked.name
			const prefix = serverPrefix(name)
			// The backend checks the timeout before the transport's shape;
			// a null timeoutMs is an absent one, like the backend's pointer.
			const timeoutMs = body.timeoutMs ?? undefined
			if (timeoutMs !== undefined && (timeoutMs <= 0 || timeoutMs > 600_000)) {
				return HttpResponse.json(
					{ message: 'timeoutMs must be between 1 and 600000' },
					{ status: 400 }
				)
			}
			// The backend defaults an absent or empty transport to http and
			// rejects a value it does not know, before the transport's shape.
			if (
				body.transport !== undefined &&
				body.transport !== '' &&
				body.transport !== 'http' &&
				body.transport !== 'stdio'
			) {
				return HttpResponse.json(
					{ message: `unsupported transport "${body.transport}"` },
					{ status: 400 }
				)
			}
			const transport = body.transport === 'stdio' ? 'stdio' : 'http'
			const problem = transportProblem({
				transport,
				url: body.url,
				command: body.command,
				args: body.args,
				env: body.env,
				inheritEnv: body.inheritEnv,
				headers: body.headers,
				allowPrivateNetwork: body.allowPrivateNetwork,
				allowPlaintext: body.allowPlaintext
			})
			if (problem)
				return HttpResponse.json({ message: problem }, { status: 400 })
			if (transport === 'stdio' && !body.acknowledgeProcessExecution) {
				return HttpResponse.json(
					{ message: ackRequiredMessage },
					{ status: 400 }
				)
			}
			if (transport === 'http' && body.acknowledgeProcessExecution) {
				return HttpResponse.json(
					{ message: ackNotApplicableMessage },
					{ status: 400 }
				)
			}
			if (prefixTaken(store.mcpServers, prefix)) {
				return HttpResponse.json(
					{
						message: `Another server already uses the tool prefix "${prefix}". Change the name.`
					},
					{ status: 409 }
				)
			}
			const stdio = transport === 'stdio'
			const command = trimSpace(body.command ?? '')
			const args = body.args ?? []
			// A catalog-origin install keeps the entry's display
			// snapshot, exactly like the backend's row columns.
			let catalog: CatalogServerDetail | undefined
			if (body.catalogName) {
				catalog = detailFor(body.catalogName)
				if (!catalog) {
					return HttpResponse.json(
						{ message: 'That plugin is no longer available in the catalog' },
						{ status: 400 }
					)
				}
			}
			const row: McpServerRow = {
				id: crypto.randomUUID(),
				name,
				toolPrefix: prefix,
				transport,
				...(stdio
					? {
							command,
							args,
							envKeys: Object.keys(body.env ?? {}),
							...(body.inheritEnv ? { inheritEnv: true } : {}),
							processAck: fingerprint(command, args)
						}
					: { url: body.url ?? '' }),
				headerKeys: stdio ? [] : Object.keys(body.headers ?? {}),
				...(body.timeoutMs !== undefined ? { timeoutMs: body.timeoutMs } : {}),
				enabled: true,
				skippedToolCount: 0,
				catalogState: 'active',
				allowPrivateNetwork: stdio ? false : body.allowPrivateNetwork === true,
				allowPlaintext: stdio ? false : body.allowPlaintext === true,
				...(catalog ? { catalog } : {})
			}
			store.mcpServers.push(row)
			seedServerTools(row.id)
			// "skipped" simulates a listing with one bad tool beside echo.
			if (`${row.url ?? ''}`.includes('skipped')) {
				row.skippedToolCount = 1
				row.skippedTools = [{ ...SKIPPED_TOOL }]
			}
			return listingResponse(row, 201)
		}),

		http.patch('*/api/mcp/servers/:id', async ({ params, request }) => {
			const id = String(params.id)
			const body = await readBody<UpdateMcpServerRequest>(request)
			if (body instanceof HttpResponse) return body
			const row = store.mcpServers.find((server) => server.id === id)
			if (!row) {
				return HttpResponse.json(
					{ message: `MCP server "${id}" not found` },
					{ status: 404 }
				)
			}
			const checkedName =
				body.name !== undefined ? checkServerName(body.name) : null
			if (checkedName?.problem) {
				return HttpResponse.json(
					{ message: checkedName.problem },
					{ status: 400 }
				)
			}
			if (
				body.timeoutMs !== undefined &&
				(body.timeoutMs <= 0 || body.timeoutMs > 600_000)
			) {
				return HttpResponse.json(
					{ message: 'timeoutMs must be between 1 and 600000' },
					{ status: 400 }
				)
			}

			// Fold the patch into the next row state; a transport change
			// folds the old transport's fields away, exactly like the
			// backend.
			const requested = body.transport ?? row.transport
			if (requested !== 'http' && requested !== 'stdio') {
				return HttpResponse.json(
					{ message: `unsupported transport "${requested}"` },
					{ status: 400 }
				)
			}
			const transport: McpServerRow['transport'] = requested
			const transportChanged = transport !== row.transport
			const urlChanged = body.url !== undefined && body.url !== row.url
			let url = body.url !== undefined ? body.url : (row.url ?? '')
			let command =
				body.command !== undefined
					? trimSpace(body.command)
					: (row.command ?? '')
			let args = body.args !== undefined ? body.args : (row.args ?? [])
			let inheritEnv =
				body.inheritEnv !== undefined
					? body.inheritEnv
					: row.inheritEnv === true
			// A destination change invalidates its approvals; the same
			// patch may re-approve them, so the flags apply after the
			// reset — the backend's order.
			let allowPrivateNetwork = urlChanged ? false : row.allowPrivateNetwork
			let allowPlaintext = urlChanged ? false : row.allowPlaintext
			if (body.allowPrivateNetwork !== undefined)
				allowPrivateNetwork = body.allowPrivateNetwork
			if (body.allowPlaintext !== undefined)
				allowPlaintext = body.allowPlaintext
			if (transportChanged) {
				if (transport === 'stdio') {
					url = ''
					allowPrivateNetwork = false
					allowPlaintext = false
				} else {
					command = ''
					args = []
					inheritEnv = false
				}
			}

			const problem = transportProblem({
				transport,
				url,
				command,
				args,
				env: body.env,
				inheritEnv,
				headers: body.headers,
				allowPrivateNetwork,
				allowPlaintext
			})
			if (problem)
				return HttpResponse.json({ message: problem }, { status: 400 })

			// The acknowledgment covers command and args: a changed
			// process — or a switch into stdio — re-prompts.
			const processChanged =
				transport === 'stdio' &&
				(row.transport !== 'stdio' ||
					row.processAck !== fingerprint(command, args))
			if (processChanged && !body.acknowledgeProcessExecution) {
				return HttpResponse.json(
					{ message: ackRequiredMessage },
					{ status: 400 }
				)
			}
			if (transport === 'http' && body.acknowledgeProcessExecution) {
				return HttpResponse.json(
					{ message: ackNotApplicableMessage },
					{ status: 400 }
				)
			}
			const connectionChanged =
				urlChanged ||
				transportChanged ||
				processChanged ||
				body.timeoutMs !== undefined ||
				body.headers !== undefined ||
				body.env !== undefined

			// The snapshot names the service the row was installed from;
			// a connection-target edit clears it (backend parity — a
			// name, credential or timeout edit keeps it).
			const catalogCleared =
				transportChanged ||
				urlChanged ||
				command !== (row.command ?? '') ||
				JSON.stringify(args) !== JSON.stringify(row.args ?? [])

			// The name conflict lands after every validation and just
			// before the row write, exactly like the backend: the prefix
			// the edited name generates must be free.
			const prefix =
				checkedName !== null ? serverPrefix(checkedName.name) : row.toolPrefix
			if (checkedName !== null && prefixTaken(store.mcpServers, prefix, id)) {
				return HttpResponse.json(
					{
						message: `Another server already uses the tool prefix "${prefix}". Change the name.`
					},
					{ status: 409 }
				)
			}

			// The global switch is a pure state flip: no connection
			// check, no config rewrite (mirrors the backend) — and it
			// lands only after every validation passed, so a rejected
			// patch leaves the row untouched.
			if (body.enabled !== undefined) {
				row.enabled = body.enabled
				if (!row.enabled) row.lastError = undefined
			}
			if (checkedName !== null) {
				row.name = checkedName.name
				row.toolPrefix = prefix
			}
			row.transport = transport
			row.allowPrivateNetwork = allowPrivateNetwork
			row.allowPlaintext = allowPlaintext
			row.timeoutMs =
				body.timeoutMs !== undefined ? body.timeoutMs : row.timeoutMs
			if (body.clearTimeoutMs) delete row.timeoutMs
			if (transport === 'stdio') {
				row.command = command
				row.args = args
				if (inheritEnv) row.inheritEnv = true
				else delete row.inheritEnv
				row.processAck = processChanged
					? fingerprint(command, args)
					: row.processAck
				if (body.env !== undefined) row.envKeys = Object.keys(body.env)
				delete row.url
				row.headerKeys = []
			} else {
				row.url = url
				row.headerKeys =
					body.headers !== undefined
						? Object.keys(body.headers)
						: row.headerKeys
				delete row.command
				delete row.args
				delete row.inheritEnv
				delete row.processAck
				delete row.envKeys
			}
			if (catalogCleared) delete row.catalog
			if (connectionChanged) {
				reconcileServerTools(id)
				row.catalogState = 'active'
				row.lastError = undefined
				// The new connection publishes its own listing, so the
				// skipped list follows the URL, like the refresh path.
				if (`${row.url ?? ''}`.includes('skipped')) {
					row.skippedToolCount = 1
					row.skippedTools = [{ ...SKIPPED_TOOL }]
				} else {
					row.skippedToolCount = 0
					row.skippedTools = undefined
				}
			}
			return listingResponse(row)
		}),

		http.delete('*/api/mcp/servers/:id', ({ params }) => {
			const id = String(params.id)
			const index = store.mcpServers.findIndex((server) => server.id === id)
			if (index === -1) {
				return HttpResponse.json(
					{ message: `MCP server "${id}" not found` },
					{ status: 404 }
				)
			}
			store.mcpServers.splice(index, 1)
			dropServerTools(id)
			return HttpResponse.json({ message: 'MCP server deleted' })
		}),

		http.post('*/api/mcp/servers/:id/refresh', ({ params }) => {
			const id = String(params.id)
			const row = store.mcpServers.find((server) => server.id === id)
			if (!row) {
				return HttpResponse.json(
					{ message: `MCP server "${id}" not found` },
					{ status: 404 }
				)
			}
			if (!row.enabled) {
				return HttpResponse.json(
					{ message: 'Server is disabled — enable it before refreshing' },
					{ status: 400 }
				)
			}
			// "flaky" simulates a server that verifies at install but is
			// down at refresh: the one path that exercises lastError and
			// the 502 branch in the UI.
			const flaky = `${row.url ?? ''}`.includes('flaky')
			if (flaky) {
				row.lastError = `mcp server ${id}: initialize: connection refused`
				return HttpResponse.json(
					{ message: `Connection check failed: ${row.lastError}` },
					{ status: 502 }
				)
			}
			// "paused" simulates a rejected generation: the catalog pauses
			// and a later healthy refresh unpauses it.
			if (
				`${row.url ?? ''}`.includes('paused') &&
				row.catalogState === 'active'
			) {
				// The backend stores diagnosticMessage(err): the code, then
				// the wrapped cause that repeats it before the listing text.
				const cause =
					'mcp listing unavailable: catalog_invalid_schema: every tool was rejected: echo: input schema nests deeper than 32 levels'
				row.catalogState = 'paused'
				row.lastError = `catalog_invalid_schema: ${cause}`
				row.skippedToolCount = 1
				row.skippedTools = [{ ...SKIPPED_TOOL, position: 1, name: 'echo' }]
				return HttpResponse.json(
					{ message: `Connection check failed: ${cause}` },
					{ status: 502 }
				)
			}
			row.catalogState = 'active'
			row.lastError = undefined
			// A "skipped" listing still has its bad tool; every healthy
			// listing has none, like the backend's publisher.
			if (`${row.url ?? ''}`.includes('skipped')) {
				row.skippedToolCount = 1
				row.skippedTools = [{ ...SKIPPED_TOOL }]
			} else {
				row.skippedToolCount = 0
				row.skippedTools = undefined
			}
			return listingResponse(row)
		}),

		// The stored definition the plugins page inspects — nothing
		// else rides along.
		http.get('*/api/mcp/servers/:id/tools/:toolId/definition', ({ params }) => {
			const id = String(params.id)
			const toolId = String(params.toolId)
			// The backend's read order: server, then the tool, then the
			// ownership pair — so the messages match it.
			const server = store.mcpServers.find((row) => row.id === id)
			if (!server) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `MCP server "${id}" not found` },
					{ status: 404 }
				)
			}
			const tool = store.tools.find((row) => row.id === toolId)
			if (!tool) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Tool "${toolId}" not found` },
					{ status: 404 }
				)
			}
			if (tool.serverId !== id) {
				return HttpResponse.json<ErrorResponse>(
					{ message: `Tool "${toolId}" not found on server "${id}"` },
					{ status: 404 }
				)
			}
			return HttpResponse.json({
				definitionJson: tool.definitionJson ?? '{}'
			})
		}),

		// Recording a review clears the changed flag server-side; the
		// mock never sets the flag, so this only mirrors the lookup
		// chain and answers the page's fire-and-forget marker — without
		// it the POST falls through to the dev proxy and surfaces as a
		// session expiry whenever a real backend listens behind it.
		http.post(
			'*/api/mcp/servers/:id/tools/:toolId/definition/viewed',
			({ params }) => {
				const id = String(params.id)
				const toolId = String(params.toolId)
				const server = store.mcpServers.find((row) => row.id === id)
				if (!server) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `MCP server "${id}" not found` },
						{ status: 404 }
					)
				}
				const tool = store.tools.find((row) => row.id === toolId)
				if (!tool) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `Tool "${toolId}" not found` },
						{ status: 404 }
					)
				}
				if (tool.serverId !== id) {
					return HttpResponse.json<ErrorResponse>(
						{ message: `Tool "${toolId}" not found on server "${id}"` },
						{ status: 404 }
					)
				}
				return new HttpResponse(null, { status: 204 })
			}
		),

		// The tool view and live toggles, once per owner kind: inheritance
		// by default, an explicit opt-out per tool, and every server's gate
		// state.
		...toolOwnerHandlers(
			'agent',
			(id) => store.configurations.has(id),
			(id) => `Agent "${id}" not found`,
			AGENT_MAPS
		),
		...toolOwnerHandlers(
			'subagent',
			(id) => store.subagentConfigurations.has(id),
			(id) => `Subagent "${id}" not found`,
			SUBAGENT_MAPS
		),

		http.post('*/api/providers', async ({ request }) => {
			const body = await readBody<{
				name?: string
				baseUrl?: string
				protocol?: unknown
				apiKey?: string
			}>(request)
			if (body instanceof HttpResponse) return body
			const parsed = parseProtocol(body.protocol)
			if (parsed === 'decode') {
				return HttpResponse.json(
					{ message: 'Invalid request body' },
					{ status: 400 }
				)
			}
			const name = trimSpace(body.name ?? '')
			if (name === '') {
				return HttpResponse.json(
					{ message: 'Provider name is required' },
					{ status: 400 }
				)
			}
			const baseUrl = body.baseUrl ?? ''
			if (!/^https?:\/\/\S+/.test(baseUrl)) {
				return HttpResponse.json(
					{ message: 'Invalid baseUrl: must be an http(s) URL' },
					{ status: 400 }
				)
			}
			if (parsed === 'unnamed') {
				return HttpResponse.json(
					{ message: 'protocol must be openai or anthropic' },
					{ status: 400 }
				)
			}
			const protocol: ProviderProtocol =
				parsed === 'absent' || parsed === 'blank' ? 'openai' : parsed
			const failure = connectionCheck(body.apiKey ?? '')
			if (failure) return failure
			const row = {
				id: crypto.randomUUID(),
				name,
				baseUrl,
				protocol,
				apiKey: body.apiKey ?? '',
				models: [] as ProviderModelRow[]
			}
			store.providers.push(row)
			return HttpResponse.json({ id: row.id }, { status: 201 })
		}),

		http.patch('*/api/providers/:id', async ({ request, params }) => {
			const id = String(params.id)
			const body = await readBody<{
				name?: string
				baseUrl?: string
				protocol?: unknown
				apiKey?: string
				models?: ProviderModelRow[]
			}>(request)
			if (body instanceof HttpResponse) return body
			const parsed = parseProtocol(body.protocol)
			if (parsed === 'decode') {
				return HttpResponse.json(
					{ message: 'Invalid request body' },
					{ status: 400 }
				)
			}
			if (body.name !== undefined && trimSpace(body.name) === '') {
				return HttpResponse.json(
					{ message: 'Provider name is required' },
					{ status: 400 }
				)
			}
			if (body.baseUrl !== undefined && !/^https?:\/\/\S+/.test(body.baseUrl)) {
				return HttpResponse.json(
					{ message: 'Invalid baseUrl: must be an http(s) URL' },
					{ status: 400 }
				)
			}
			if (parsed === 'blank' || parsed === 'unnamed') {
				return HttpResponse.json(
					{ message: 'protocol must be openai or anthropic' },
					{ status: 400 }
				)
			}
			let protocol: ProviderProtocol | undefined
			if (parsed !== 'absent') {
				protocol = parsed
			}
			if (body.models !== undefined) {
				const kept = new Set<string>()
				for (const model of body.models) {
					if (trimSpace(model.id) === '') {
						return HttpResponse.json(
							{ message: 'Model id cannot be empty' },
							{ status: 400 }
						)
					}
					if (kept.has(model.id)) {
						return HttpResponse.json(
							{ message: `Duplicate model id "${model.id}"` },
							{ status: 400 }
						)
					}
					kept.add(model.id)
					if (model.contextWindow && model.contextWindow > 10_000_000) {
						return HttpResponse.json(
							{ message: 'Context window must be at most 10000000 tokens' },
							{ status: 400 }
						)
					}
				}
			}
			const row = store.providers.find((provider) => provider.id === id)
			if (!row) {
				return HttpResponse.json(
					{ message: `Provider "${id}" not found` },
					{ status: 404 }
				)
			}
			if (body.models !== undefined) {
				// Custom ids are globally unique across providers.
				for (const model of body.models) {
					const owner = store.providers.find(
						(provider) =>
							provider.id !== id &&
							provider.models.some((m) => m.id === model.id)
					)
					if (owner) {
						return HttpResponse.json(
							{
								message: `Model "${model.id}" already belongs to another provider`
							},
							{ status: 409 }
						)
					}
				}
				row.models = body.models
			}
			// A connection-touching patch re-checks the effective
			// configuration — keyed or keyless — before anything mutates.
			if (
				body.apiKey !== undefined ||
				body.baseUrl !== undefined ||
				protocol !== undefined
			) {
				const failure = connectionCheck(
					body.apiKey === undefined ? row.apiKey : body.apiKey
				)
				if (failure) return failure
			}
			if (body.name !== undefined) row.name = body.name
			if (body.baseUrl !== undefined) row.baseUrl = body.baseUrl
			if (protocol !== undefined) row.protocol = protocol
			if (body.apiKey !== undefined) row.apiKey = body.apiKey
			return HttpResponse.json(providerView(row))
		}),

		http.delete('*/api/providers/:id', ({ params }) => {
			const id = String(params.id)
			const index = store.providers.findIndex((provider) => provider.id === id)
			if (index === -1) {
				return HttpResponse.json(
					{ message: `Provider "${id}" not found` },
					{ status: 404 }
				)
			}
			store.providers.splice(index, 1)
			// The DB's ON DELETE SET NULL: rows pinned to the deleted
			// provider fall back to default routing (no model).
			for (const heartbeat of store.heartbeats.values()) {
				if (heartbeat.model?.providerId === id) heartbeat.model = undefined
			}
			for (const jobs of store.cronJobs.values()) {
				for (const job of jobs) {
					if (job.model?.providerId === id) job.model = undefined
				}
			}
			return HttpResponse.json({ message: 'Provider deleted' })
		}),

		// PUT /api/vault/{name}: the body is write-only, and no endpoint
		// ever returns the value.
		http.put('*/api/vault/:name', async ({ request, params }) => {
			const body = await readBody<PutSecretRequest>(request)
			if (body instanceof HttpResponse) return body
			const name = trimSpace(String(params.name))
			if (trimSpace(body.kind ?? '') === '') {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Secret kind is required' },
					{ status: 400 }
				)
			}
			if ((body.value ?? '') === '') {
				return HttpResponse.json<ErrorResponse>(
					{ message: 'Secret value is required' },
					{ status: 400 }
				)
			}
			store.vault.set(name, {
				kind: body.kind,
				value: body.value,
				meta: body.meta
			})
			return HttpResponse.json<PutSecretResponse>({ message: 'Secret saved' })
		})
	]
}

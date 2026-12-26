import {
	afterEach,
	beforeEach,
	describe,
	expect,
	it,
	type Mock,
	vi
} from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as mcpService from '#lib/services/mcp'
import type { CatalogInstallTemplate } from '#lib/types/catalog'
import type { McpServer, McpServerWithToolsResponse } from '#lib/types/mcp'
import McpServerDialog from '#routes/plugins/McpServerDialog.svelte'

const NOTES_SERVER_ID = '71db25de-e64b-49c1-b580-22b160ae00af'
const LOCAL_NOTES_SERVER_ID = '972f1d36-c54b-485d-bdf5-26bd29ac43d4'

// The form never hits the network; the service layer is a spy.
vi.mock('#lib/services/mcp', () => ({
	createMcpServer: vi.fn(),
	updateMcpServer: vi.fn()
}))

// One HTTP server with a loopback endpoint and both approvals granted:
// the state an operator reaches by editing the flags.
const server: McpServer = {
	id: NOTES_SERVER_ID,
	authMode: 'manual',
	name: 'Notes MCP',
	transport: 'http',
	url: 'http://127.0.0.1:3333/mcp',
	headerKeys: ['Authorization'],
	enabled: true,
	toolCount: 2,
	skippedToolCount: 0,
	catalogState: 'active',
	allowPrivateNetwork: true,
	allowPlaintext: true,
	inheritEnv: false
}

/** The two callbacks the dialog reports through. */
interface DialogCallbacks {
	onsaved: Mock
	onclose: Mock
}

function renderDialog(
	row: McpServer = server,
	onclose = vi.fn()
): DialogCallbacks {
	const onsaved = vi.fn()
	render(McpServerDialog, { open: true, server: row, onsaved, onclose })
	return { onsaved, onclose }
}

describe('McpServerDialog edit patch', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('sends only the name for a rename — the connection fields stay absent', async () => {
		const { onsaved } = renderDialog()
		await page.getByLabelText('Name').fill('Notes MCP Renamed')
		await page.getByRole('button', { name: 'Save changes' }).click({
			force: true
		})

		// The patch shape is the claim: a rename carries no connection
		// fields, whatever the shared browser page's render count.
		expect(mcpService.updateMcpServer).toHaveBeenCalledWith(NOTES_SERVER_ID, {
			name: 'Notes MCP Renamed'
		})
		expect(onsaved).toHaveBeenCalledOnce()
	})

	it('closes without a request when nothing changed', async () => {
		const { onclose, onsaved } = renderDialog()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })

		expect(mcpService.updateMcpServer).not.toHaveBeenCalled()
		expect(onsaved).not.toHaveBeenCalled()
		expect(onclose).toHaveBeenCalledOnce()
	})

	it('replaces typed headers and sends the empty map when the clear box is checked', async () => {
		renderDialog()
		await page
			.getByLabelText('Headers — KEY: VALUE per line')
			.fill('Authorization: Bearer abc')
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{ headers: { Authorization: 'Bearer abc' } }
		)

		vi.clearAllMocks()
		cleanup()
		renderDialog()
		await page.getByRole('checkbox', { name: /Clear the 1 sealed/ }).click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{ headers: {} }
		)
	})

	it('lets a ticked clear win over leftover header text', async () => {
		renderDialog()
		await page
			.getByLabelText('Headers — KEY: VALUE per line')
			.fill('Authorization: Bearer abc')
		// The textarea keeps its state while disabled: the tick is the
		// operator's latest word, so the clear must win.
		await page.getByRole('checkbox', { name: /Clear the 1 sealed/ }).click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{ headers: {} }
		)
	})

	it('clears a stored timeout when the field is emptied', async () => {
		const onsaved = vi.fn()
		render(McpServerDialog, {
			open: true,
			server: { ...server, timeoutMs: 30000 },
			onsaved,
			onclose: vi.fn()
		})
		await page.getByLabelText('Per-call timeout (ms, optional)').fill('')
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{ clearTimeoutMs: true }
		)
	})

	// Out-of-range input is blocked before any request: the form's own
	// range guard mirrors the backend rule.
	it('never sends an out-of-range timeout', async () => {
		const { onclose } = renderDialog()
		const field = page.getByLabelText('Per-call timeout (ms, optional)')
		for (const value of ['0', '600001']) {
			await field.fill(value)
			await page
				.getByRole('button', { name: 'Save changes' })
				.click({ force: true })
		}

		await vi.waitFor(() =>
			expect(mcpService.updateMcpServer).not.toHaveBeenCalled()
		)
		expect(onclose).not.toHaveBeenCalled()
	})

	// Present-but-unparseable input is an error, never a silent clear:
	// the save is blocked before any request leaves the form.
	it('rejects garbage in the timeout field instead of clearing it', async () => {
		const { onclose } = renderDialog()
		await page.getByLabelText('Per-call timeout (ms, optional)').fill('12x')
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })

		await expect
			.element(page.getByText(/Timeout must be a whole number/))
			.toBeInTheDocument()
		expect(mcpService.updateMcpServer).not.toHaveBeenCalled()
		expect(onclose).not.toHaveBeenCalled()
	})

	it('names malformed secret lines instead of dropping them', async () => {
		renderDialog()
		await page.getByLabelText('Headers — KEY: VALUE per line').fill('TOKEN=abc')
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })

		expect(mcpService.updateMcpServer).not.toHaveBeenCalled()
		await expect
			.element(page.getByText(/Headers: "TOKEN=abc" needs "KEY: VALUE"/))
			.toBeInTheDocument()
	})

	it('diffs both approvals, including an explicit clear', async () => {
		renderDialog()
		await page
			.getByRole('checkbox', {
				name: /Allow non-public destinations/
			})
			.click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{ allowPrivateNetwork: false }
		)

		vi.clearAllMocks()
		cleanup()
		renderDialog({ ...server, allowPlaintext: false })
		await page
			.getByRole('checkbox', { name: /Allow credentials over insecure HTTP/ })
			.click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{ allowPlaintext: true }
		)
	})

	// A destination change invalidates its approvals: the UI mirrors the
	// server's reset instead of sending an approval it would drop.
	it('resets both approvals when the URL changes', async () => {
		renderDialog()
		await page.getByLabelText('URL').fill('https://mcp.example.com/mcp')
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{
				url: 'https://mcp.example.com/mcp',
				allowPrivateNetwork: false,
				allowPlaintext: false
			}
		)
	})

	it('re-approves a changed destination in the same save', async () => {
		renderDialog()
		await page.getByLabelText('URL').fill('https://mcp.example.com/mcp')
		// The reset ran on input; the operator approves the new endpoint.
		await page.getByRole('checkbox', { name: /Allow non-public/ }).click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{
				url: 'https://mcp.example.com/mcp',
				allowPrivateNetwork: true,
				allowPlaintext: false
			}
		)
	})
})

// The create path serves both transports: an http endpoint, or an stdio
// process the operator must acknowledge before it is ever spawned.
describe('McpServerDialog create', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('creates an HTTP server with headers and approvals', async () => {
		const onsaved = vi.fn()
		render(McpServerDialog, { open: true, onsaved, onclose: vi.fn() })

		await page.getByLabelText('Name').fill('Search MCP')
		await page.getByLabelText('URL').fill('http://192.168.1.50/mcp')
		await page
			.getByLabelText('Headers — KEY: VALUE per line')
			.fill('Authorization: Bearer abc')
		await page.getByRole('checkbox', { name: /Allow non-public/ }).click()
		await page
			.getByRole('checkbox', { name: /Allow credentials over insecure HTTP/ })
			.click()
		await page
			.getByRole('button', { name: 'Add server' })
			.click({ force: true })

		expect(mcpService.createMcpServer).toHaveBeenCalledExactlyOnceWith({
			name: 'Search MCP',
			url: 'http://192.168.1.50/mcp',
			allowPrivateNetwork: true,
			allowPlaintext: true,
			headers: { Authorization: 'Bearer abc' }
		})
		expect(onsaved).toHaveBeenCalledOnce()
	})

	it('trims the name and URL before they leave the form', async () => {
		render(McpServerDialog, { open: true, onsaved: vi.fn(), onclose: vi.fn() })

		await page.getByLabelText('Name').fill('  Notes  ')
		await page.getByLabelText('URL').fill(' http://127.0.0.1:4444/mcp ')
		await page
			.getByRole('button', { name: 'Add server' })
			.click({ force: true })

		expect(mcpService.createMcpServer).toHaveBeenCalledExactlyOnceWith({
			name: 'Notes',
			url: 'http://127.0.0.1:4444/mcp',
			headers: {}
		})
	})
})

// One stdio server with a sealed env value: the state an operator
// reaches by installing a local process.
const stdioServer: McpServer = {
	id: LOCAL_NOTES_SERVER_ID,
	name: 'Local Notes',
	authMode: 'manual',
	transport: 'stdio',
	command: 'npx',
	args: ['-y', 'notes-server'],
	envKeys: ['NOTES_TOKEN'],
	enabled: true,
	toolCount: 2,
	skippedToolCount: 0,
	catalogState: 'active',
	allowPrivateNetwork: false,
	allowPlaintext: false,
	inheritEnv: false
}

describe('McpServerDialog stdio', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('reveals the process view and creates an acknowledged stdio server', async () => {
		render(McpServerDialog, { open: true, onsaved: vi.fn(), onclose: vi.fn() })
		await page.getByRole('radio', { name: 'stdio (local process)' }).click()
		await expect
			.element(page.getByRole('textbox', { name: 'Command' }))
			.toBeInTheDocument()
		await expect.element(page.getByLabelText('URL')).not.toBeInTheDocument()
		await page.getByLabelText('Name').fill('Local Notes')
		await page.getByRole('textbox', { name: 'Command' }).fill('npx')
		await page
			.getByLabelText('Arguments — one per line')
			.fill('-y\nnotes-server')
		await page
			.getByLabelText('Environment — KEY: VALUE per line')
			.fill('NOTES_TOKEN: abc')
		await page
			.getByRole('checkbox', { name: /I understand this server runs/ })
			.click()
		await page
			.getByRole('button', { name: 'Add server' })
			.click({ force: true })

		expect(mcpService.createMcpServer).toHaveBeenCalledExactlyOnceWith({
			name: 'Local Notes',
			transport: 'stdio',
			command: 'npx',
			args: ['-y', 'notes-server'],
			env: { NOTES_TOKEN: 'abc' },
			acknowledgeProcessExecution: true
		})
	})

	it('blocks the save until the process privilege is acknowledged', async () => {
		render(McpServerDialog, { open: true, onsaved: vi.fn(), onclose: vi.fn() })
		await page.getByRole('radio', { name: 'stdio (local process)' }).click()
		await page.getByLabelText('Name').fill('Local Notes')
		await page.getByRole('textbox', { name: 'Command' }).fill('npx')
		await page
			.getByRole('button', { name: 'Add server' })
			.click({ force: true })

		await expect
			.element(page.getByText(/Acknowledge that this server runs a process/))
			.toBeInTheDocument()
		expect(mcpService.createMcpServer).not.toHaveBeenCalled()
	})

	it('parses and clears the sealed env on an stdio edit', async () => {
		render(McpServerDialog, {
			open: true,
			server: stdioServer,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})
		await page
			.getByLabelText('Environment — KEY: VALUE per line')
			.fill('NOTES_TOKEN: abc')
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			LOCAL_NOTES_SERVER_ID,
			{ env: { NOTES_TOKEN: 'abc' } }
		)

		vi.clearAllMocks()
		cleanup()
		render(McpServerDialog, {
			open: true,
			server: stdioServer,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})
		await page.getByRole('checkbox', { name: /Clear the 1 sealed/ }).click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			LOCAL_NOTES_SERVER_ID,
			{ env: {} }
		)
	})

	it('carries the acknowledgment when a command edit re-prompts it', async () => {
		render(McpServerDialog, {
			open: true,
			server: stdioServer,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})
		await page.getByRole('textbox', { name: 'Command' }).fill('uvx')
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		await expect
			.element(page.getByText(/Acknowledge that this server runs a process/))
			.toBeInTheDocument()
		expect(mcpService.updateMcpServer).not.toHaveBeenCalled()

		await page
			.getByRole('checkbox', { name: /I understand this server runs/ })
			.click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			LOCAL_NOTES_SERVER_ID,
			{ command: 'uvx', acknowledgeProcessExecution: true }
		)
	})

	it('switches an http server into an acknowledged stdio process', async () => {
		render(McpServerDialog, {
			open: true,
			server,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})
		await page.getByRole('radio', { name: 'stdio (local process)' }).click()
		await page.getByRole('textbox', { name: 'Command' }).fill('npx')
		await page
			.getByRole('checkbox', { name: /I understand this server runs/ })
			.click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			NOTES_SERVER_ID,
			{ transport: 'stdio', command: 'npx', acknowledgeProcessExecution: true }
		)
	})
})

// The save response carries the listing, so the form hands it back to
// the page instead of dropping it.
describe('McpServerDialog saved response', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('passes the created listing back to the page', async () => {
		const created = {
			server: { ...server, id: 'new-mcp', name: 'New MCP' },
			tools: []
		}
		vi.mocked(mcpService.createMcpServer).mockResolvedValue(created)
		const onsaved = vi.fn()
		render(McpServerDialog, { open: true, onsaved, onclose: vi.fn() })

		await page.getByLabelText('Name').fill('New MCP')
		await page.getByLabelText('URL').fill('http://127.0.0.1:4444/mcp')
		await page
			.getByRole('button', { name: 'Add server' })
			.click({ force: true })

		await vi.waitFor(() => {
			expect(onsaved).toHaveBeenCalledWith(created)
		})
	})
})

// Catalog install templates: a catalog + starts a prefilled new-server
// draft in the same dialog. Manual Add and Edit are untouched.
function templateSaved(): McpServerWithToolsResponse {
	return {
		server: {
			id: 'saved-1',
			name: 'Saved',
			authMode: 'manual',
			transport: 'http',
			url: 'https://mcp.example/mcp',
			enabled: true,
			toolCount: 0,
			skippedToolCount: 0,
			catalogState: 'active',
			allowPrivateNetwork: false,
			allowPlaintext: false
		},
		tools: []
	}
}

const remoteTemplate: CatalogInstallTemplate = {
	name: 'io.github.github/github-mcp-server',
	installName: 'GitHub',
	transports: ['http', 'stdio'],
	remote: {
		url: 'https://api.githubcopilot.com/mcp/',
		headerNames: ['Authorization']
	}
}

const stdioOnlyTemplate: CatalogInstallTemplate = {
	name: 'io.google.chrome-devtools/chrome-devtools-mcp',
	installName: 'Chrome DevTools',
	transports: ['stdio'],
	stdio: {
		command: 'npx',
		args: ['-y', 'chrome-devtools-mcp'],
		envNames: ['DEVTOOLS_API_KEY']
	}
}

describe('McpServerDialog catalog template', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('prefills the http draft from a remote template', async () => {
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await expect.element(page.getByLabelText('Name')).toHaveValue('GitHub')
		await expect
			.element(page.getByLabelText('URL'))
			.toHaveValue('https://api.githubcopilot.com/mcp/')
		// Both transports offered: HTTP is the default, same as backup.
		await expect
			.element(page.getByRole('radio', { name: 'HTTP' }))
			.toBeChecked()
		// Header names arrive as blank-value lines the user fills in.
		await expect
			.element(page.getByLabelText(/Headers — KEY: VALUE per line/))
			.toHaveValue('Authorization: ')
	})

	it('prefills the stdio draft from a package template', async () => {
		render(McpServerDialog, {
			open: true,
			template: stdioOnlyTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await expect
			.element(page.getByRole('radio', { name: 'stdio (local process)' }))
			.toBeChecked()
		await expect.element(page.getByLabelText('Command')).toHaveValue('npx')
		await expect
			.element(page.getByLabelText(/Arguments — one per line/))
			.toHaveValue('-y\nchrome-devtools-mcp')
		await expect
			.element(page.getByLabelText(/Environment — KEY: VALUE per line/))
			.toHaveValue('DEVTOOLS_API_KEY: ')
	})

	it('lets a blank template value through: the connection check decides', async () => {
		vi.mocked(mcpService.createMcpServer).mockResolvedValue(templateSaved())
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await page.getByRole('button', { name: 'Add server' }).click()

		// The blank "Authorization: " line is an offer, not a gate:
		// save submits it as an empty value and the check rejects it
		// when the server truly requires a credential.
		await vi.waitFor(() =>
			expect(mcpService.createMcpServer).toHaveBeenCalledTimes(1)
		)
		expect(mcpService.createMcpServer).toHaveBeenCalledWith(
			expect.objectContaining({
				name: 'GitHub',
				url: 'https://api.githubcopilot.com/mcp/',
				headers: { Authorization: '' }
			})
		)
	})

	it('tags the create with the catalog entry while the draft targets the template', async () => {
		vi.mocked(mcpService.createMcpServer).mockResolvedValue(templateSaved())
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await page.getByRole('button', { name: 'Add server' }).click()
		await vi.waitFor(() =>
			expect(mcpService.createMcpServer).toHaveBeenCalledTimes(1)
		)
		expect(mcpService.createMcpServer).toHaveBeenCalledWith(
			expect.objectContaining({ catalogName: remoteTemplate.name })
		)
	})

	// The association names the service installed: a draft pointed at
	// another URL or command line is a different service, and the saved
	// snapshot must not label it with the entry's identity.
	it('drops the catalog entry once the URL is edited away from the template', async () => {
		vi.mocked(mcpService.createMcpServer).mockResolvedValue(templateSaved())
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await page.getByLabelText('URL').fill('https://elsewhere.example/mcp')
		await page.getByRole('button', { name: 'Add server' }).click()
		await vi.waitFor(() =>
			expect(mcpService.createMcpServer).toHaveBeenCalledTimes(1)
		)
		expect(mcpService.createMcpServer).toHaveBeenCalledWith(
			expect.not.objectContaining({ catalogName: remoteTemplate.name })
		)
	})

	it('drops the catalog entry once the stdio arguments are edited', async () => {
		vi.mocked(mcpService.createMcpServer).mockResolvedValue(templateSaved())
		render(McpServerDialog, {
			open: true,
			template: stdioOnlyTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await page.getByLabelText(/Arguments — one per line/).fill('-y\nother-mcp')
		await page
			.getByRole('checkbox', { name: /I understand this server runs/ })
			.click()
		await page.getByRole('button', { name: 'Add server' }).click()
		await vi.waitFor(() =>
			expect(mcpService.createMcpServer).toHaveBeenCalledTimes(1)
		)
		expect(mcpService.createMcpServer).toHaveBeenCalledWith(
			expect.not.objectContaining({ catalogName: stdioOnlyTemplate.name })
		)
	})

	it('removing the template credential line submits an empty map', async () => {
		vi.mocked(mcpService.createMcpServer).mockResolvedValue(templateSaved())
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await page.getByLabelText(/Headers — KEY: VALUE per line/).fill('')
		await page.getByRole('button', { name: 'Add server' }).click()
		await vi.waitFor(() =>
			expect(mcpService.createMcpServer).toHaveBeenCalledTimes(1)
		)
		expect(mcpService.createMcpServer).toHaveBeenCalledWith(
			expect.objectContaining({ headers: {} })
		)
	})

	it('submits the prefilled stdio payload once acknowledged', async () => {
		vi.mocked(mcpService.createMcpServer).mockResolvedValue(templateSaved())
		render(McpServerDialog, {
			open: true,
			template: stdioOnlyTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await page
			.getByLabelText(/Environment — KEY: VALUE per line/)
			.fill('DEVTOOLS_API_KEY: sekrit')
		await page
			.getByRole('checkbox', { name: /I understand this server runs/ })
			.click()
		await page.getByRole('button', { name: 'Add server' }).click()

		await vi.waitFor(() =>
			expect(mcpService.createMcpServer).toHaveBeenCalledTimes(1)
		)
		expect(mcpService.createMcpServer).toHaveBeenCalledWith(
			expect.objectContaining({
				name: 'Chrome DevTools',
				transport: 'stdio',
				command: 'npx',
				args: ['-y', 'chrome-devtools-mcp'],
				env: { DEVTOOLS_API_KEY: 'sekrit' },
				acknowledgeProcessExecution: true
			})
		)
	})

	it('ignores a template when editing a saved server', async () => {
		render(McpServerDialog, {
			open: true,
			server,
			template: remoteTemplate,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await expect.element(page.getByLabelText('Name')).toHaveValue('Notes MCP')
		await expect
			.element(page.getByLabelText('URL'))
			.toHaveValue('http://127.0.0.1:3333/mcp')
	})

	it('starts a blank draft when reopened without a template', async () => {
		const onsaved = vi.fn()
		const onclose = vi.fn()
		const { rerender } = render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			onsaved,
			onclose
		})
		await expect.element(page.getByLabelText('Name')).toHaveValue('GitHub')

		await rerender({ open: false, template: undefined, onsaved, onclose })
		await rerender({ open: true, template: undefined, onsaved, onclose })

		await expect.element(page.getByLabelText('Name')).toHaveValue('')
		await expect.element(page.getByLabelText('URL')).toHaveValue('')
	})
})

describe('McpServerDialog connect mode', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('renders the connect title, the banner and the submit action', async () => {
		const notice =
			'Another server already uses the tool prefix "GitHub". Change the name.'
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			connect: true,
			notice,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Sign in and connect' }))
			.toBeVisible()
		await expect.element(page.getByText(notice)).toBeVisible()
		// Every field stays editable: the user fixes the name here.
		await expect.element(page.getByLabelText('Name')).toHaveValue('GitHub')
		await expect.element(page.getByLabelText('URL')).toBeEnabled()
	})

	it('submits the dialog body to the sign-in', async () => {
		const onsignin = vi.fn().mockResolvedValue(undefined)
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			connect: true,
			onsignin,
			onsaved: vi.fn(),
			onclose: vi.fn()
		})

		await page.getByLabelText('Name').fill('My GitHub')
		await page.getByRole('button', { name: 'Sign in and connect' }).click()

		await vi.waitFor(() => expect(onsignin).toHaveBeenCalledTimes(1))
		expect(onsignin).toHaveBeenCalledWith(
			expect.objectContaining({
				name: 'My GitHub',
				url: 'https://api.githubcopilot.com/mcp/',
				catalogName: remoteTemplate.name,
				headers: { Authorization: '' }
			})
		)
		expect(mcpService.createMcpServer).not.toHaveBeenCalled()
	})

	it('keeps the dialog open with the failure and the fields', async () => {
		const onsignin = vi
			.fn()
			.mockRejectedValue(new Error('The sign-in provider refused the request'))
		const onsaved = vi.fn()
		const onclose = vi.fn()
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			connect: true,
			onsignin,
			onsaved,
			onclose
		})

		await page.getByLabelText('Name').fill('My GitHub')
		await page.getByRole('button', { name: 'Sign in and connect' }).click()

		await expect
			.element(page.getByText('The sign-in provider refused the request'))
			.toBeVisible()
		await expect.element(page.getByLabelText('Name')).toHaveValue('My GitHub')
		expect(mcpService.createMcpServer).not.toHaveBeenCalled()
		expect(onsaved).not.toHaveBeenCalled()
		expect(onclose).not.toHaveBeenCalled()
	})

	it('never reports a save when the sign-in starts', async () => {
		const onsignin = vi.fn().mockResolvedValue(undefined)
		const onsaved = vi.fn()
		render(McpServerDialog, {
			open: true,
			template: remoteTemplate,
			connect: true,
			onsignin,
			onsaved,
			onclose: vi.fn()
		})

		await page.getByRole('button', { name: 'Sign in and connect' }).click()

		await vi.waitFor(() => expect(onsignin).toHaveBeenCalledTimes(1))
		expect(onsaved).not.toHaveBeenCalled()
		expect(mcpService.createMcpServer).not.toHaveBeenCalled()
	})
})

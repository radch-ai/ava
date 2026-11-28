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
import type { McpServer } from '#lib/types/mcp'
import McpServerDialog from '#routes/plugins/McpServerDialog.svelte'

// The form never hits the network; the service layer is a spy.
vi.mock('#lib/services/mcp', () => ({
	createMcpServer: vi.fn(),
	updateMcpServer: vi.fn()
}))

// One HTTP server with a loopback endpoint and both approvals granted:
// the state an operator reaches by editing the flags.
const server: McpServer = {
	id: 'notes-mcp',
	name: 'Notes MCP',
	transport: 'http',
	url: 'http://127.0.0.1:3333/mcp',
	headerKeys: ['Authorization'],
	enabled: true,
	toolCount: 2,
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
		expect(mcpService.updateMcpServer).toHaveBeenCalledWith('notes-mcp', {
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
			'notes-mcp',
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
			'notes-mcp',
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
			'notes-mcp',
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
			'notes-mcp',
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
			'notes-mcp',
			{ allowPrivateNetwork: false }
		)

		vi.clearAllMocks()
		cleanup()
		renderDialog({ ...server, allowPlaintext: false })
		await page.getByRole('checkbox', { name: /Allow insecure HTTP/ }).click()
		await page
			.getByRole('button', { name: 'Save changes' })
			.click({ force: true })
		expect(mcpService.updateMcpServer).toHaveBeenCalledExactlyOnceWith(
			'notes-mcp',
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
			'notes-mcp',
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
			'notes-mcp',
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
		await page.getByRole('checkbox', { name: /Allow insecure HTTP/ }).click()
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
	id: 'local-notes',
	name: 'Local Notes',
	transport: 'stdio',
	command: 'npx',
	args: ['-y', 'notes-server'],
	envKeys: ['NOTES_TOKEN'],
	enabled: true,
	toolCount: 2,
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
			'local-notes',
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
			'local-notes',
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
			'local-notes',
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
			'notes-mcp',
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

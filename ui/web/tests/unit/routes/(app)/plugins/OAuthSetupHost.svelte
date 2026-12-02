<script lang="ts">
	import type { OAuthNotice } from '#lib/services/oauth'
	import type { OAuthClientSetup } from '#lib/types/oauth'
	import OAuthSetupDialog from '#routes/plugins/OAuthSetupDialog.svelte'

	let {
		setup,
		attemptId = 'a2',
		name = 'Notes MCP',
		onnotice = () => {},
		navigate
	}: {
		setup: OAuthClientSetup | null
		attemptId?: string
		name?: string
		onnotice?: (notice: OAuthNotice) => void
		navigate?: (url: string) => void
	} = $props()

	let open = $state(false)
</script>

<button type="button" onclick={() => (open = true)}>open setup</button>
<OAuthSetupDialog bind:open {setup} {attemptId} {name} {onnotice} {navigate} />

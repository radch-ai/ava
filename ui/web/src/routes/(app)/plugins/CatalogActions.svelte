<script lang="ts">
	import { LoaderCircle, Plug, Plus } from '@lucide/svelte'
	import { Button } from '#components/ui/button'

	let {
		entry,
		size = 'icon',
		busyAdd = false,
		busyConnect = false,
		onadd,
		onconnect
	}: {
		/** The resolved entry data; sign-in is offered only when proven. */
		entry: { name: string; title?: string; oauthSupported?: boolean }
		/** `icon` in a catalog row, `sm` in a page header. */
		size?: 'icon' | 'sm'
		busyAdd?: boolean
		busyConnect?: boolean
		onadd: () => void
		onconnect: () => void
	} = $props()

	// The published title is an offer; the canonical name is the truth.
	let label = $derived(entry.title || entry.name)
	let connectable = $derived(entry.oauthSupported === true)
	let disabled = $derived(busyAdd || busyConnect)
</script>

{#if size === 'icon'}
	<div class="flex shrink-0 items-center gap-1">
		<Button
			size="icon-sm"
			variant={connectable ? 'secondary' : 'ghost'}
			aria-label={`Add ${label}`}
			title="Add"
			{disabled}
			onclick={() => onadd()}
		>
			{#if busyAdd}
				<LoaderCircle class="size-4 animate-spin" />
			{:else}
				<Plus class="size-4" />
			{/if}
		</Button>
		{#if connectable}
			<Button
				size="icon-sm"
				variant="default"
				aria-label={`Connect ${label}`}
				title="Connect"
				{disabled}
				onclick={() => onconnect()}
			>
				{#if busyConnect}
					<LoaderCircle class="size-4 animate-spin" />
				{:else}
					<Plug class="size-4" />
				{/if}
			</Button>
		{/if}
	</div>
{:else}
	<div class="flex shrink-0 items-center gap-2">
		<Button
			size="sm"
			variant={connectable ? 'secondary' : 'default'}
			{disabled}
			onclick={() => onadd()}
		>
			{#if busyAdd}
				<LoaderCircle class="size-4 animate-spin" />
			{:else}
				<Plus class="size-4" />
			{/if}
			Add plugin
		</Button>
		{#if connectable}
			<Button
				size="sm"
				variant="default"
				{disabled}
				onclick={() => onconnect()}
			>
				{#if busyConnect}
					<LoaderCircle class="size-4 animate-spin" />
				{:else}
					<Plug class="size-4" />
				{/if}
				Connect
			</Button>
		{/if}
	</div>
{/if}

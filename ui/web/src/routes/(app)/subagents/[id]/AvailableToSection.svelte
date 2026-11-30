<script lang="ts">
	import { untrack } from 'svelte'
	import { SvelteMap, SvelteSet } from 'svelte/reactivity'
	import AgentIcon from '#components/agent-icons/index.svelte'
	import { Switch } from '#components/ui/switch'
	import { setAgentSubagentEnabled } from '#lib/services/subagent'
	import type { AgentWithMembership } from '#lib/types/agent'
	import { errorMessage } from '#lib/utils/errors'

	interface Props {
		/** The subagent whose team this section edits. */
		subagentId: string
		/** The subagent's display name, carried in the switch labels. */
		subagentName: string
		/** Every agent, as the route loaded it. */
		agents: AgentWithMembership[]
		/** A read failure, rendered instead of pretending the team is empty. */
		loadError?: string | null
	}

	let { subagentId, subagentName, agents, loadError = null }: Props = $props()

	// Confirmed state per agent, initialized from the route read. Team
	// state is deliberately separate from the editor's saved baseline:
	// toggling never dirties the configuration.
	const saved = new SvelteMap<string, boolean>(
		untrack(() =>
			agents.map((agent): [string, boolean] => [agent.id, agent.enabled])
		)
	)
	// The desired state while a request is in flight; rendered in place
	// of the confirmed value so the switch answers the click at once.
	const pending = new SvelteMap<string, boolean>()
	const inFlight = new SvelteSet<string>()

	// A failed team write, shown until the next attempt; the load's own
	// failure comes back through the route and always wins.
	let writeError = $state<string | null>(null)
	const error = $derived(loadError ?? writeError)

	// A post-save invalidation re-runs the team read and hands the still-
	// mounted section fresh rows: adopt them for every row without a write
	// in flight, so confirmed state never goes stale against the server.
	$effect(() => {
		const rows = agents
		untrack(() => {
			for (const agent of rows) {
				if (!inFlight.has(agent.id)) saved.set(agent.id, agent.enabled)
			}
			for (const id of saved.keys()) {
				if (!rows.some((row) => row.id === id)) saved.delete(id)
			}
		})
	})

	async function toggle(agent: AgentWithMembership): Promise<void> {
		if (inFlight.has(agent.id)) return
		const target = !(
			pending.get(agent.id) ??
			saved.get(agent.id) ??
			agent.enabled
		)
		writeError = null
		pending.set(agent.id, target)
		inFlight.add(agent.id)
		try {
			// No debounce and no confirmation: one click is one write.
			const confirmed = await setAgentSubagentEnabled(
				agent.id,
				subagentId,
				target
			)
			saved.set(agent.id, confirmed.enabled)
		} catch (e) {
			// Pending state drops in finally, restoring the confirmed value.
			writeError = errorMessage(e, 'Failed to update the team')
		} finally {
			pending.delete(agent.id)
			inFlight.delete(agent.id)
		}
	}
</script>

<section
	class="flex min-h-0 flex-1 flex-col"
	aria-labelledby="available-to-heading"
>
	<div class="shrink-0 pb-4">
		<h2 id="available-to-heading" class="text-sm font-semibold">
			Available to
		</h2>
		<p class="text-muted-foreground text-xs">
			Agents that can call {subagentName} in their team. Each switch takes
			effect immediately and is not part of Save/Cancel.
		</p>
	</div>

	{#if error}
		<p
			role="alert"
			class="bg-destructive/10 text-destructive mb-2 shrink-0 rounded-md px-4 py-3 text-sm"
		>
			{error}
		</p>
	{/if}

	<div class="min-h-0 flex-1 overflow-y-auto">
		{#if agents.length === 0}
			{#if !error}
				<p class="text-muted-foreground px-4 py-3 text-sm">No agents yet.</p>
			{/if}
		{:else}
			<ul class="space-y-2">
				{#each agents as agent (agent.id)}
					<li
						class="bg-muted/30 flex items-center justify-between gap-4 rounded-md px-4 py-3"
					>
						<span class="flex min-w-0 items-center gap-3">
							<AgentIcon name={agent.icon} size={20} />
							<span class="truncate text-sm font-medium">{agent.name}</span>
						</span>
						<Switch
							id="available-to-{agent.id}"
							aria-label={`Use ${agent.name} in ${subagentName}`}
							checked={pending.get(agent.id) ??
								saved.get(agent.id) ??
								agent.enabled}
							disabled={inFlight.has(agent.id)}
							onCheckedChange={() => void toggle(agent)}
						/>
					</li>
				{/each}
			</ul>
		{/if}
	</div>
</section>

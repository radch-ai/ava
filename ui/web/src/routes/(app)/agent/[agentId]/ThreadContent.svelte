<script lang="ts">
	import { BrainCircuit, FoldVertical } from '@lucide/svelte'
	import { Separator } from '#components/ui/separator'
	import {
		isTaskUpdate,
		parseTaskUpdate,
		threadRowKey
	} from '#lib/services/agent/thread'
	import type { ThreadItem } from '#lib/types/agent'
	import MarkdownBody from './MarkdownBody.svelte'
	import SummaryLine from './SummaryLine.svelte'
	import ToolLine from './ToolLine.svelte'

	interface Props {
		threadItems: ThreadItem[]
	}

	let { threadItems }: Props = $props()

	/** Tool arguments arrive as JSON: strings stay verbatim, other JSON
	 * values render as their compact JSON text. */
	function argsText(args: unknown): string {
		if (typeof args === 'string') return args
		if (args === undefined || args === null) return ''
		return JSON.stringify(args) ?? ''
	}
</script>

{#if threadItems.length > 0}
	<!-- A divider's id is its thread id: the row key keeps the two id
	namespaces apart. -->
	{#each threadItems as message (threadRowKey(message))}
		{#if message.role === 'user' &&
			message.isHost &&
			isTaskUpdate(message.content)}
			{@const head = parseTaskUpdate(message.content)}
			{#if head}
				<ToolLine
					name="task"
					args={`${head.kind} · ${head.event} · ${head.taskId}`}
					result={message.content}
					pending={false}
				/>
			{/if}
		{:else if message.role === 'user'}
			<div
				class="bg-overlay-dark/70 text-foreground/90 hover:bg-overlay-dark/90 hover:text-foreground ml-auto w-fit max-w-[75%] rounded-2xl rounded-br-[4px] px-5 py-3 text-[15px] leading-relaxed shadow-sm"
			>
				{message.content}
			</div>
		{:else if message.role === 'divider'}
			<div class="my-6 flex w-full items-center gap-3">
				<Separator class="flex-1" />
				<span class="text-muted-foreground text-xs tracking-wide uppercase">
					{message.content}
				</span>
				<Separator class="flex-1" />
			</div>
		{:else if message.role === 'error'}
			<p
				class="bg-destructive/10 text-destructive mr-auto max-w-[75%] rounded-lg px-4 py-2 text-sm leading-relaxed"
			>
				{message.content}
			</p>
		{:else if message.role === 'tool'}
			{@const tool = message.tool}
			<ToolLine
				name={tool?.name ?? ''}
				args={argsText(tool?.args)}
				result={tool?.result}
				error={tool?.error ?? null}
				pending={message.pending}
			/>
		{:else if message.role === 'assistant' && message.isSummary}
			<!-- A compaction successor's seeded summary: collapsed behind
		its boundary like a tool outcome, never a page of prose. -->
			<SummaryLine content={message.content} />
		{:else if message.role === 'compacting'}
			<!-- The lane's compacting signal, the same in-stream indicator
		the thinking pulse renders; it shows only while the signal is
		up. -->
			<div
				class="text-muted-foreground mr-auto mb-4 flex w-full items-center gap-2 py-1.5"
			>
				<FoldVertical class="size-3.5 shrink-0" />
				<span class="text-xs">Compacting</span>
				<span class="flex gap-0.5">
					{#each [0, 150, 300] as delay (delay)}
						<span
							class="bg-foreground/50 size-1 animate-pulse rounded-full"
							style="animation-delay: {delay}ms"
						></span>
					{/each}
				</span>
			</div>
		{:else if message.role === 'assistant' && !message.content}
			<!-- The lane's reasoning signal stands in for an answer row
		that does not exist yet; it renders only while the signal is
		up. -->
			<div
				class="text-muted-foreground mr-auto mb-4 flex w-full items-center gap-2 py-1.5"
			>
				<BrainCircuit class="size-3.5 shrink-0" />
				<span class="text-xs">Thinking</span>
				<span class="flex gap-0.5">
					{#each [0, 150, 300] as delay (delay)}
						<span
							class="bg-foreground/50 size-1 animate-pulse rounded-full"
							style="animation-delay: {delay}ms"
						></span>
					{/each}
				</span>
			</div>
		{:else}
			<MarkdownBody content={message.content} />
		{/if}
	{/each}
{/if}

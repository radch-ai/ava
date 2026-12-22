<script lang="ts">
	import { untrack } from 'svelte'
	import ModelSelector from '#components/ModelSelector.svelte'
	import {
		isModelSelection,
		type ModelSelection,
		modelsStore
	} from '#lib/models'
	import {
		type ActivityFeed,
		type AgentSocketState,
		createConversation,
		getAgentActivityFeed
	} from '#lib/services/agent'
	import type { PageData } from './$types'
	import AgentShell from './AgentShell.svelte'
	import QueueList from './QueueList.svelte'
	import StopDrawer from './StopDrawer.svelte'
	import SubagentsPill from './SubagentsPill.svelte'
	import TextArea from './TextArea.svelte'

	let { data }: { data: PageData } = $props()

	let activeTab = $state<'conversation' | 'activity'>('conversation')

	// The composer draft stays on the page so an edit can load a queue
	// entry's content into the bindable textarea, and resets when the
	// editing session or agent is lost.
	let composerDraft = $state('')
	let trackedEditingItemId: string | null = null
	let seenEditLostVersion = 0

	let activityFeed = $state<ActivityFeed | null>(null)
	let activityError = $state<string | null>(null)
	let isLoadingActivity = $state(false)

	// The conversation store owns everything the gateway feeds: thread
	// segments, live tail, queue, lane, and the socket itself. One
	// store per agent — the swap below replaces it whole, so no
	// projection field is ever reset by hand.
	let conversation = $state.raw(
		untrack(() =>
			createConversation(data.agent.id, {
				thread: data.thread,
				threadError: data.threadError
			})
		)
	)
	let conversationAgentId = untrack(() => data.agent.id)

	// The id changes only on a real agent switch — never on a
	// same-agent reload, whose loaded pages and followed thread must
	// survive — and the effect swaps the store when it does. The
	// cleanup closes whichever store is current: the old lane's socket
	// dies before its replacement connects, and on unmount. A switch
	// also resets the per-agent view state and restores that agent's
	// model choice.
	const agentId = $derived(data.agent.id)
	$effect(() => {
		const nextId = agentId
		if (nextId !== conversationAgentId) {
			conversationAgentId = nextId
			conversation = createConversation(
				nextId,
				untrack(() => ({
					thread: data.thread,
					threadError: data.threadError
				}))
			)
			activeTab = 'conversation'
			activityFeed = null
			activityError = null
			isLoadingActivity = false
			selectedModel = untrack(() => readStoredModel())
			composerDraft = ''
			trackedEditingItemId = null
			seenEditLostVersion = 0
		}
		return () => {
			conversation.dispose()
		}
	})

	// The selected model rides each prompt frame; localStorage
	// keeps the browser's choice across reloads, scoped per agent.
	const modelStorageKey = $derived(`ava.model.${data.agent.id}`)
	let selectedModel = $state<ModelSelection>(readStoredModel())

	function readStoredModel(): ModelSelection {
		try {
			const raw = localStorage.getItem(modelStorageKey)
			const entry: unknown = raw ? JSON.parse(raw) : null
			return isModelSelection(entry) ? entry : null
		} catch {
			return null
		}
	}

	/** Drops an unknown selection from the live selector without erasing a
	 * different model the browser still has saved. */
	function discardStaleModel(selection: NonNullable<ModelSelection>) {
		selectedModel = null
		try {
			const stored = readStoredModel()
			if (
				stored?.id === selection.id &&
				stored.providerId === selection.providerId
			) {
				localStorage.removeItem(modelStorageKey)
			}
		} catch {
			// Storage unavailable: only the live selector clears.
		}
	}

	function handleModelChange(selection: ModelSelection) {
		selectedModel = selection
		try {
			if (selection) {
				localStorage.setItem(modelStorageKey, JSON.stringify(selection))
			} else {
				localStorage.removeItem(modelStorageKey)
			}
		} catch {
			// Storage unavailable: the selection lives for this session.
		}
	}

	async function handleQueueEdit(itemId: string) {
		if (conversation.editingItemId === itemId) return
		const item = await conversation.beginEdit(itemId)
		if (!item || conversation.editingItemId !== item.id) return
		trackedEditingItemId = item.id
		composerDraft = item.content
		// Loading an entry sets this edit's selector choice without
		// replacing the browser's saved default model.
		selectedModel = item.model
			? { id: item.model.id, providerId: item.model.provider_id }
			: null
	}

	// A lost edit session drops its loaded draft instead of letting the
	// next Enter submit it as a new prompt; validation rejections keep the
	// session and its draft, and accepted/unconfirmed submit completion
	// leaves the draft to TextArea’s clear-only-if-unchanged contract.
	$effect(() => {
		const editingId = conversation.editingItemId
		const lost = conversation.editLostVersion
		if (lost !== seenEditLostVersion) {
			seenEditLostVersion = lost
			if (trackedEditingItemId !== null) {
				composerDraft = ''
			}
		}
		trackedEditingItemId = editingId
	})

	$effect(() => {
		// A selection must name a catalog entry: providers change, and
		// a stored pair the selector cannot display would still ride
		// every prompt frame as a phantom. Once the catalog has
		// loaded, an unknown selection reverts to default routing and is
		// forgotten only when it is also the stored choice; a failed
		// catalog load clears nothing.
		if (!modelsStore.loaded) return
		const selection = selectedModel
		if (selection === null) return
		const known = modelsStore.groups.some((g) =>
			g.models.some(
				(m) => m.id === selection.id && m.providerId === selection.providerId
			)
		)
		if (!known) discardStaleModel(selection)
	})

	// The shell's forced scroll: a submit always drops the view to
	// the newest content. A queued item claiming later must NOT —
	// the reader may have gone up to check something.
	let shell = $state<AgentShell>()

	// Busy is gateway truth — a run in flight from claim through finish
	// — and only while the lane is live: during recovery the strip's
	// state is stale, so the stop control stays hidden rather than
	// acting on it.
	const composerWorking = $derived(
		conversation.socketState === 'live' &&
			(conversation.laneStatus?.working ?? false)
	)

	async function loadActivity() {
		if (activityFeed || activityError || isLoadingActivity) return
		const requestedAgentId = data.agent.id
		isLoadingActivity = true
		activityError = null

		try {
			const feed = await getAgentActivityFeed(requestedAgentId)
			// A fetch resolved after an agent switch belongs to the old page.
			if (data.agent.id === requestedAgentId) {
				activityFeed = feed
			}
		} catch (e) {
			if (data.agent.id === requestedAgentId) {
				activityError =
					e instanceof Error ? e.message : 'Failed to load activity'
			}
		} finally {
			if (data.agent.id === requestedAgentId) {
				isLoadingActivity = false
			}
		}
	}

	function selectTab(tab: 'conversation' | 'activity') {
		if (tab === 'activity') {
			loadActivity()
		}
		activeTab = tab
	}

	async function handleComposerSubmit(text: string): Promise<void> {
		activeTab = 'conversation'
		// A submit always drops the view to the newest content —
		// before any ack or claim, wherever the reader was.
		shell?.scrollToBottom()
		const op = conversation.editingItemId
			? await conversation.submitEdit(text, selectedModel)
			: await conversation.sendPrompt(text, selectedModel)
		// Unconfirmed is not rejected: the ack never arrived, so the queue
		// snapshot decides. Only a real rejection keeps the draft.
		if (op.unconfirmed) {
			return
		}
		if (!op.accepted) {
			throw new Error(op.error || 'the gateway rejected the prompt')
		}
	}

	function handleActivityLoadMore(feed: ActivityFeed) {
		activityFeed = feed
		activityError = null
	}

	// The strip's label for each phase; the count comes from the queue
	// projection, not the lane broadcast, so a stale broadcast cannot
	// lower it.
	const laneStatusLabel = $derived(
		conversation.laneStatus
			? `lane ${conversation.laneStatus.active ? 'active' : 'idle'} · ${conversation.laneStatus.model || 'Default'} · queue ${conversation.queueLen()}`
			: ''
	)

	// The connection strip is one line of state: live reads as the lane
	// (or plain connected), every earlier phase as recovery.
	const STRIP_TEXT: Record<AgentSocketState, string> = {
		connecting: 'connecting…',
		syncing: 'syncing…',
		reconnecting: 'reconnecting…',
		live: 'connected',
		failed: 'connection failed'
	}

	const strip = $derived.by(() => {
		if (conversation.socketState === 'live') {
			return {
				tone: 'bg-emerald-500',
				text: conversation.laneStatus ? laneStatusLabel : STRIP_TEXT.live
			}
		}
		if (conversation.socketState === 'failed') {
			return { tone: 'bg-red-500', text: STRIP_TEXT.failed }
		}
		return { tone: 'bg-amber-500', text: STRIP_TEXT[conversation.socketState] }
	})
</script>

<AgentShell
	bind:this={shell}
	agent={data.agent}
	configuration={data.configuration}
	{activeTab}
	onTabChange={selectTab}
	threadItems={conversation.threadItems}
	liveItems={conversation.liveItems}
	threadError={conversation.threadError}
	threadNextCursor={conversation.historyCursor}
	threadIsLoadingMore={conversation.isLoadingMore}
	threadLoadMoreError={conversation.loadMoreError}
	onThreadLoadMore={conversation.loadMore}
	{activityFeed}
	{activityError}
	{isLoadingActivity}
	onActivityLoadMore={handleActivityLoadMore}
	queueRows={conversation.queueLen()}
>
	<div class="mx-auto w-full md:max-w-[calc(var(--content-max-width)+2rem)]">
		{#if conversation.stopDrawerOpen &&
			conversation.runningSubagents.length > 0}
			<StopDrawer
				names={conversation.runningSubagents.map((run) => run.subagentName)}
				onStopThem={() => conversation.stopAllSubagents()}
			/>
		{/if}
		{#if conversation.runningSubagents.length > 0}
			<div class="mb-2 flex justify-end">
				<SubagentsPill
					runs={conversation.runningSubagents}
					onStop={(executionId) => conversation.stopSubagent(executionId)}
				/>
			</div>
		{/if}
		<!-- The queue renders only with waiting work: an empty queue
		hides the whole block, giving the thread its space back. -->
		{#if conversation.queueItems.length > 0}
			<div class="mb-2">
				<QueueList
					items={conversation.queueItems}
					held={conversation.queueHeld}
					pendingIds={conversation.pendingItemIds}
					onedit={(itemId) => void handleQueueEdit(itemId)}
					onsendnow={(itemId) => void conversation.sendNow(itemId)}
				/>
			</div>
		{/if}
		<div class="mr-3.25 mb-1 flex items-center justify-end gap-1">
			<span class="text-muted-foreground text-sm">Model:</span>
			<ModelSelector
				value={selectedModel}
				onChange={handleModelChange}
				class="!bg-overlay-dark/70 hover:!bg-overlay-light hover:!ring-ring hover:!ring-1"
			/>
		</div>
		<TextArea
			bind:value={composerDraft}
			onsubmit={handleComposerSubmit}
			working={composerWorking}
			editing={conversation.editingItemId !== null}
			oninterrupt={() => conversation.interrupt()}
			blocked={conversation.socketState !== 'live'}
		/>
	</div>

	<div
		class="text-muted-foreground mx-auto mt-1 flex w-fit items-center gap-2 text-xs"
	>
		<span class="size-1.5 rounded-full {strip.tone}"></span>
		<span>{strip.text}</span>
	</div>
</AgentShell>

package memories

// Scoped recall: resolve banks, ensure their missions, query both under
// one bounded deadline, and render whole facts inside the budgets. A
// failing bank is reported as unavailable, never as empty.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	hindsight "github.com/vectorize-io/hindsight/hindsight-clients/go"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/memory"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/utils"
)

type bankTarget struct {
	scope   string
	bankID  string
	mission string
}

// clientFrom builds the point-of-use SDK client from the current
// setup; callers never pass a saved configuration. It returns the
// destination and its credential so a query can be scrubbed with the
// same values.
func clientFrom(ctx context.Context, conn ConnFunc) (*hindsight.APIClient, string, string, error) {
	baseURL, apiKey, mode, err := conn(ctx)
	if err != nil {
		return nil, "", "", err
	}
	if mode == "" || mode == apitypes.MemoryModeOff || baseURL == "" {
		return nil, "", "", ErrMemoryOff
	}
	return memory.NewHindsightClient(baseURL, apiKey), baseURL, apiKey, nil
}

// scrubbedQuery removes the destination credential and recognizable
// secret shapes from an outbound search or reflect query.
func scrubbedQuery(query, apiKey string) string {
	scrubbed, _ := security.NewScrubber([]string{apiKey}).ScrubString(query)
	return scrubbed
}

// scopeBanks resolves a read scope to its targets, user bank first.
func (s *Service) scopeBanks(ctx context.Context, agentID, scope string) ([]bankTarget, error) {
	switch scope {
	case ScopeUser, ScopeAgent, ScopeBoth:
	default:
		return nil, ErrBadScope
	}
	var targets []bankTarget
	if scope == ScopeUser || scope == ScopeBoth {
		bankID, err := s.banks.EnsureUserBank(ctx)
		if err != nil {
			return nil, err
		}
		targets = append(targets, bankTarget{scope: ScopeUser, bankID: bankID, mission: SharedUserRetainMission})
	}
	if scope == ScopeAgent || scope == ScopeBoth {
		bankID, err := s.banks.EnsureAgentBank(ctx, agentID)
		if err != nil {
			return nil, err
		}
		targets = append(targets, bankTarget{scope: ScopeAgent, bankID: bankID, mission: PrivateAgentRetainMission})
	}
	return targets, nil
}

func (s *Service) scopeBank(ctx context.Context, agentID, scope string) (bankTarget, error) {
	targets, err := s.scopeBanks(ctx, agentID, scope)
	if err != nil {
		return bankTarget{}, err
	}
	return targets[0], nil
}

// Recall is the tool path. Automatic selects the tighter per-request
// budget; the tool path gets its own cap.
func (s *Service) Recall(ctx context.Context, agentID string, req RecallRequest) (RecallResult, error) {
	block, unavailable, omitted, err := s.recall(ctx, agentID, req, false)
	return RecallResult{Block: block, Unavailable: unavailable, Omitted: omitted}, err
}

// recall is the shared core. wrap adds the request-local block framing
// to the output and counts it against the budget.
func (s *Service) recall(ctx context.Context, agentID string, req RecallRequest, wrap bool) (string, []string, int, error) {
	if req.Scope != ScopeUser && req.Scope != ScopeAgent && req.Scope != ScopeBoth {
		return "", nil, 0, ErrBadScope
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return "", nil, 0, nil
	}
	client, baseURL, apiKey, err := clientFrom(ctx, s.conn)
	if err != nil {
		return "", nil, 0, err
	}
	query = scrubbedQuery(query, apiKey)
	targets, err := s.scopeBanks(ctx, agentID, req.Scope)
	if err != nil {
		return "", nil, 0, err
	}

	// One shared deadline covers bank ensuring and every query; no
	// inline retry. Ensuring and fetching run per bank, so one slow
	// create cannot consume the other bank's budget.
	stageCtx, cancel := context.WithTimeout(ctx, recallDeadline)
	defer cancel()

	type bankResult struct {
		target bankTarget
		facts  []hindsight.RecallResult
		err    error
	}
	results := make(chan bankResult, len(targets))
	var wg sync.WaitGroup
	for _, t := range targets {
		wg.Add(1)
		go func(t bankTarget) {
			defer wg.Done()
			if err := s.banks.EnsureRemote(stageCtx, client, baseURL, t.bankID, t.mission); err != nil {
				results <- bankResult{target: t, err: err}
				return
			}
			facts, err := fetchRecall(stageCtx, client, t.bankID, query, softFor(req, t.scope))
			results <- bankResult{target: t, facts: facts, err: err}
		}(t)
	}
	wg.Wait()
	close(results)

	var unavailable []string
	factsByScope := map[string][]hindsight.RecallResult{}
	for r := range results {
		if r.err != nil {
			unavailable = append(unavailable, r.target.scope)
			continue
		}
		factsByScope[r.target.scope] = r.facts
	}

	lines, omitted := allocate(factsByScope, req)
	block := strings.Join(lines, "\n")
	if wrap && block != "" {
		block = MemoryBlockOpen + block + MemoryBlockClose
	}
	sort.Strings(unavailable)
	return block, unavailable, omitted, nil
}

// softFor is the per-bank request share. The SDK budget counts fact
// text only; the rendered cap is enforced on our side.
func softFor(req RecallRequest, scope string) int {
	if !req.Automatic {
		if req.Scope == ScopeBoth && scope == ScopeUser {
			return toolUserSoft
		}
		return toolTotal
	}
	if scope == ScopeUser {
		return autoUserSoft
	}
	return autoAgentSoft
}

// allocate renders whole facts within the budget. Shares are soft:
// agent relevance leads spillover, then user facts fill what is left.
// A fact that does not fit ends its bank's list, so relevance order
// survives truncation; the rest are reported as omitted.
func allocate(factsByScope map[string][]hindsight.RecallResult, req RecallRequest) ([]string, int) {
	total := toolTotal
	if req.Automatic {
		total = autoTotal
	}
	if req.MaxTokens > 0 && req.MaxTokens < total {
		total = req.MaxTokens
	}
	if req.Automatic {
		total -= utils.EstimateTokens(MemoryBlockOpen + MemoryBlockClose)
	}
	if total < 0 {
		total = 0
	}

	userSoft := toolUserSoft
	if req.Automatic {
		userSoft = autoUserSoft
	}
	// The requested cap scales the user share down with it for every
	// scope; the agent share takes only what the user's floor leaves.
	userSoft = min(userSoft, total)
	agentSoft := total
	if req.Scope == ScopeBoth {
		agentSoft = total - userSoft
	}
	if req.Automatic && req.Scope == ScopeBoth {
		agentSoft = autoAgentSoft
	}

	type plan struct {
		scope string
		facts []hindsight.RecallResult
		next  int
		taken []string
		used  int
	}
	plans := map[string]*plan{}
	for scope, facts := range factsByScope {
		plans[scope] = &plan{scope: scope, facts: facts}
	}
	order := []string{ScopeUser, ScopeAgent}
	if req.Scope == ScopeAgent {
		order = []string{ScopeAgent}
	}
	if req.Scope == ScopeUser {
		order = []string{ScopeUser}
	}

	usedTotal := 0
	take := func(p *plan, limit int) {
		if p == nil {
			return
		}
		for p.next < len(p.facts) {
			f := p.facts[p.next]
			text := strings.TrimSpace(f.Text)
			if text == "" {
				p.next++
				continue
			}
			line := RenderFact(p.scope, nullableString(f.OccurredStart), text,
				unconsolidated(nullableString(f.Type)))
			sep := 0
			if len(p.taken) > 0 {
				sep = 1
			}
			if usedTotal+sep+utils.EstimateTokens(line) > limit {
				// Capacity degrades before relevance does: drop the
				// optional date and marker, then stop at the first
				// fact that still cannot fit.
				compact := RenderFact(p.scope, "", text, false)
				if compact == line || usedTotal+sep+utils.EstimateTokens(compact) > limit {
					return
				}
				line = compact
			}
			p.taken = append(p.taken, line)
			p.used += sep + utils.EstimateTokens(line)
			usedTotal += sep + utils.EstimateTokens(line)
			p.next++
		}
	}

	// Soft shares first, in order.
	for _, scope := range order {
		if p := plans[scope]; p != nil {
			var limit int
			if scope == ScopeUser {
				limit = userSoft
			} else {
				limit = agentSoft
			}
			take(p, limit)
		}
	}
	// Spillover: agent first, then user.
	for _, scope := range []string{ScopeAgent, ScopeUser} {
		if p := plans[scope]; p != nil {
			take(p, total)
		}
	}

	// Assembly interleaves the banks by rank — user[0], agent[0],
	// user[1], … — preserving each bank's own relevance order.
	maxTaken := 0
	for _, p := range plans {
		if len(p.taken) > maxTaken {
			maxTaken = len(p.taken)
		}
	}
	lines := make([]string, 0, maxTaken*2)
	for i := range maxTaken {
		for _, scope := range []string{ScopeUser, ScopeAgent} {
			if p := plans[scope]; p != nil && i < len(p.taken) {
				lines = append(lines, p.taken[i])
			}
		}
	}
	omitted := 0
	for _, scope := range []string{ScopeUser, ScopeAgent} {
		if p := plans[scope]; p != nil {
			omitted += len(p.facts) - p.next
		}
	}
	return lines, omitted
}

func boolPtr(v bool) *bool { return &v }

// unconsolidated marks raw facts that no observation covers yet.
func unconsolidated(factType string) bool {
	return factType == "world" || factType == "experience"
}

// fetchRecall is one bank's search. It asks for all three fact types
// and prefers observations, so fresh facts stay eligible while
// consolidated ones suppress their supporting raw facts upstream.
func fetchRecall(ctx context.Context, client *hindsight.APIClient, bankID, query string, maxTokens int) ([]hindsight.RecallResult, error) {
	mt := int32(maxTokens)
	resp, _, err := client.MemoryAPI.RecallMemories(ctx, bankID).RecallRequest(hindsight.RecallRequest{
		Query:              query,
		Types:              []string{"world", "experience", "observation"},
		PreferObservations: *hindsight.NewNullableBool(boolPtr(true)),
		MaxTokens:          &mt,
	}).Execute()
	if err != nil {
		return nil, fmt.Errorf("recall %s: %w", bankID, err)
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Results, nil
}

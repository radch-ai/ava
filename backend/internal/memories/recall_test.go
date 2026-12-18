package memories

// Scoped recall and reflect against the fake Hindsight: bank selection,
// budgets, degradation, and the tool-visible output shape.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/utils"
)

// recallCount counts the recall requests a fake received.
func recallCount(f *fakeHindsight) int {
	n := 0
	for _, r := range f.requestsLog() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/memories/recall") {
			n++
		}
	}
	return n
}

// Every memory call resolves the setup when it is made: a call after the
// setup moved talks to the new server, and one after Off reports Off.
func TestServiceUsesTheSetupAtItsOwnCall(t *testing.T) {
	before, after := newFakeHindsight(t), newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	var current atomic.Value
	conn := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		base := current.Load().(string)
		if base == "" {
			return "", "", apitypes.MemoryModeOff, nil
		}
		return base, "", apitypes.MemoryModeExternal, nil
	}
	s := NewService(sqlDB, conn, zerolog.Nop())
	ctx := context.Background()
	if _, err := s.banks.AgentBankID(ctx, "a"); err != nil {
		t.Fatalf("agent bank: %v", err)
	}

	current.Store(before.url())
	if _, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeAgent}); err != nil {
		t.Fatalf("recall at the first setup: %v", err)
	}
	if n := recallCount(before); n != 1 {
		t.Fatalf("requests at the first setup = %d, want 1", n)
	}
	if n := recallCount(after); n != 0 {
		t.Fatalf("requests at the switched setup = %d, want 0", n)
	}

	current.Store(after.url())
	if _, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeAgent}); err != nil {
		t.Fatalf("recall at the switched setup: %v", err)
	}
	if n := recallCount(after); n != 1 {
		t.Fatalf("requests at the switched setup = %d, want 1", n)
	}

	current.Store("")
	if _, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeAgent}); !errors.Is(err, ErrMemoryOff) {
		t.Fatalf("recall after Off err = %v, want ErrMemoryOff", err)
	}
}

func serviceForTest(t *testing.T, baseURL string) (*Service, *Banks) {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	conn := func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return baseURL, "", apitypes.MemoryModeExternal, nil
	}
	s := NewService(sqlDB, conn, zerolog.Nop())
	return s, s.banks
}

func recallBody(t *testing.T, f *fakeHindsight) map[string]any {
	t.Helper()
	for _, r := range f.requestsLog() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/memories/recall") {
			var body map[string]any
			if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
				t.Fatalf("decode recall body: %v", err)
			}
			return body
		}
	}
	t.Fatal("no recall request recorded")
	return nil
}

func TestRecallBothBanksWithApprovedOptions(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, err := banks.UserBankID(ctx)
	if err != nil {
		t.Fatalf("user bank: %v", err)
	}
	agentBank, err := banks.AgentBankID(ctx, "a")
	if err != nil {
		t.Fatalf("agent bank: %v", err)
	}
	fake.mu.Lock()
	fake.recallByBank[userBank] = []map[string]any{
		{"id": "m1", "text": "Prefers concise answers.", "type": "observation", "occurred_start": "2026-12-01T10:00:00Z"},
	}
	fake.recallByBank[agentBank] = []map[string]any{
		{"id": "m2", "text": "Project X uses Redis.", "type": "world", "occurred_start": "2026-12-02T10:00:00Z"},
	}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "what do we know", Scope: ScopeBoth, Automatic: true})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(out.Block, "[user · 2026-12-01] Prefers concise answers.") {
		t.Errorf("block lacks the user fact with date: %s", out.Block)
	}
	if !strings.Contains(out.Block, "[agent · 2026-12-02 · unconsolidated] Project X uses Redis.") {
		t.Errorf("block lacks the agent fact with date: %s", out.Block)
	}
	if len(out.Unavailable) != 0 {
		t.Errorf("unavailable = %v, want none", out.Unavailable)
	}

	body := recallBody(t, fake)
	types, _ := body["types"].([]any)
	if len(types) != 3 {
		t.Errorf("types = %v, want world/experience/observation", body["types"])
	}
	if body["prefer_observations"] != true {
		t.Errorf("prefer_observations = %v, want true", body["prefer_observations"])
	}
	if mt, ok := body["max_tokens"].(float64); !ok || mt <= 0 || mt > 1024 {
		t.Errorf("max_tokens = %v, want a bounded positive value", body["max_tokens"])
	}

	created := fake.createdBanks()
	if created[userBank] != SharedUserRetainMission {
		t.Errorf("user bank mission = %q", created[userBank])
	}
	if created[agentBank] != PrivateAgentRetainMission {
		t.Errorf("agent bank mission = %q", created[agentBank])
	}
}

func TestEveryRecallEnsuresBankMission(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)
	agentBank, _ := banks.AgentBankID(ctx, "a")
	for i := 0; i < 2; i++ {
		if _, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth}); err != nil {
			t.Fatalf("recall %d: %v", i, err)
		}
	}
	counts := fake.bankCreatesCount()
	if counts[userBank] != 2 || counts[agentBank] != 2 {
		t.Fatalf("bank creates = %v, want user and agent each ensured twice", counts)
	}
}

func TestRecallEnsureFailureSkipsRecallCall(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)
	agentBank, _ := banks.AgentBankID(ctx, "a")
	fake.mu.Lock()
	fake.bankCreateFail = map[string]int{userBank: http.StatusServiceUnavailable}
	fake.recallByBank[agentBank] = []map[string]any{{"id": "a1", "text": "agent fact", "type": "observation"}}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(out.Block, "agent fact") {
		t.Fatalf("block = %q, want the healthy bank's fact", out.Block)
	}
	if len(out.Unavailable) != 1 || out.Unavailable[0] != ScopeUser {
		t.Fatalf("unavailable = %v, want the user bank alone", out.Unavailable)
	}
	for _, r := range fake.requestsLog() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/banks/"+userBank+"/memories/recall") {
			t.Fatalf("recall was called after ensure failed: %s", r.Path)
		}
	}
	fake.mu.Lock()
	_, created := fake.banks[userBank]
	fake.mu.Unlock()
	if created {
		t.Fatal("failed ensure allowed a blank bank to be created")
	}
}

func TestReflectEnsureFailureSkipsReflectCall(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	agentBank, _ := banks.AgentBankID(ctx, "a")
	fake.mu.Lock()
	fake.bankCreateFail = map[string]int{agentBank: http.StatusServiceUnavailable}
	fake.mu.Unlock()

	out, err := s.Reflect(ctx, "a", ReflectRequest{Query: "q", Scope: ScopeAgent})
	if err != nil {
		t.Fatalf("reflect: %v", err)
	}
	if len(out.Unavailable) != 1 || out.Unavailable[0] != ScopeAgent || out.Text != "" {
		t.Fatalf("result = %+v, want only the agent bank unavailable", out)
	}
	for _, r := range fake.requestsLog() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/reflect") {
			t.Fatalf("reflect was called after ensure failed: %s", r.Path)
		}
	}
}

func TestRecallOneBankFailingStillReturnsTheOther(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)
	agentBank, _ := banks.AgentBankID(ctx, "a")

	fake.mu.Lock()
	fake.recallFail[userBank] = 500
	fake.recallByBank[agentBank] = []map[string]any{
		{"id": "m2", "text": "Project X uses Redis.", "type": "world"},
	}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth, Automatic: true})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(out.Block, "Project X uses Redis.") {
		t.Errorf("healthy bank's fact missing: %s", out.Block)
	}
	if len(out.Unavailable) != 1 || !strings.Contains(out.Unavailable[0], "user") {
		t.Errorf("unavailable = %v, want the user bank reported (not as empty)", out.Unavailable)
	}
}

func TestRecallBothFailingIsEmptyNotAnError(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)
	agentBank, _ := banks.AgentBankID(ctx, "a")

	fake.mu.Lock()
	fake.recallFail[userBank] = 500
	fake.recallFail[agentBank] = 500
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth, Automatic: true})
	if err != nil {
		t.Fatalf("recall returned an error for unavailable memory: %v", err)
	}
	if out.Block != "" {
		t.Errorf("block = %q, want empty when both banks fail", out.Block)
	}
	if len(out.Unavailable) != 2 {
		t.Errorf("unavailable = %v, want both banks", out.Unavailable)
	}
}

func TestRecallRejectsUnknownScope(t *testing.T) {
	s, _ := serviceForTest(t, "")
	_, err := s.Recall(context.Background(), "a", RecallRequest{Query: "q", Scope: "everywhere"})
	if !errors.Is(err, ErrBadScope) {
		t.Fatalf("err = %v, want ErrBadScope", err)
	}
}

func TestRecallOffIsAnError(t *testing.T) {
	off := NewService(nil, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return "", "", apitypes.MemoryModeOff, nil
	}, zerolog.Nop())
	if _, err := off.Recall(context.Background(), "a", RecallRequest{Query: "q", Scope: ScopeUser}); !errors.Is(err, ErrMemoryOff) {
		t.Fatalf("err = %v, want ErrMemoryOff", err)
	}
}

// The automatic budget counts rendered tokens: the block may be longer
// than the token cap in characters while staying within it.
func TestAutomaticBudgetCountsTokens(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	agentBank, _ := banks.AgentBankID(ctx, "a")

	fake.mu.Lock()
	for i := range 8 {
		fake.recallByBank[agentBank] = append(fake.recallByBank[agentBank], map[string]any{
			"id": "m" + itoa(i), "text": strings.Repeat("measurement observation record ", 60), "type": "observation",
		})
	}
	fake.mu.Unlock()

	out, err := s.RecallForTurn(ctx, "a", "q", nil)
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if tokens := utils.EstimateTokens(out.Text); tokens > autoTotal {
		t.Fatalf("block = %d tokens, want ≤ %d", tokens, autoTotal)
	}
	if len(out.Text) <= autoTotal {
		t.Errorf("block = %d characters, want more than %d to show token budgeting", len(out.Text), autoTotal)
	}
	if out.Text == "" {
		t.Fatal("block is empty; the budget should admit several facts")
	}
}

func TestRecallTruncationReportsOmitted(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	agentBank, _ := banks.AgentBankID(ctx, "a")

	fake.mu.Lock()
	for i := range 3 {
		fake.recallByBank[agentBank] = append(fake.recallByBank[agentBank], map[string]any{
			"id": "m" + itoa(i), "text": strings.Repeat("measurement observation record ", 450), "type": "world",
		})
	}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeAgent, Automatic: true})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if out.Block != "" {
		t.Errorf("block = %q, want whole facts only (none fit)", out.Block)
	}
	if out.Omitted != 3 {
		t.Errorf("omitted = %d, want 3", out.Omitted)
	}
}

func TestReflectSendsApprovedShapeAndAnswersFirst(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	_, _ = banks.AgentBankID(ctx, "a")

	fake.mu.Lock()
	fake.reflectText = "You switched to Redis in December."
	fake.reflectFacts = []map[string]any{
		{"id": "m1", "text": "Project X uses Redis.", "type": "world", "occurred_start": "2026-12-01T10:00:00Z"},
	}
	fake.mu.Unlock()

	out, err := s.Reflect(ctx, "a", ReflectRequest{Query: "what should I do", Scope: ScopeAgent})
	if err != nil {
		t.Fatalf("reflect: %v", err)
	}
	if !strings.HasPrefix(out.Text, "You switched to Redis in December.") {
		t.Errorf("answer is not first: %q", out.Text)
	}
	if !strings.Contains(out.Text, "<based on>") || !strings.Contains(out.Text, "[agent · 2026-12-01 · unconsolidated] Project X uses Redis.") {
		t.Errorf("cited facts missing or unformatted: %q", out.Text)
	}

	var body map[string]any
	for _, r := range fake.requestsLog() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/reflect") {
			if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
				t.Fatalf("decode reflect body: %v", err)
			}
		}
	}
	if body == nil {
		t.Fatal("no reflect request recorded")
	}
	if body["budget"] != "mid" {
		t.Errorf("budget = %v, want mid", body["budget"])
	}
	include, _ := body["include"].(map[string]any)
	if include == nil {
		t.Errorf("include missing: %v", body)
	} else if _, ok := include["facts"]; !ok {
		t.Errorf("include.facts missing: %v", include)
	}
	if mt, _ := body["max_tokens"].(float64); mt <= 0 || mt >= 1024 {
		t.Errorf("max_tokens = %v, want a positive value below the 1,024 answer cap", body["max_tokens"])
	}
}

func TestReflectRejectsBothAndMissingScope(t *testing.T) {
	s, _ := serviceForTest(t, "")
	for _, scope := range []string{"both", ""} {
		if _, err := s.Reflect(context.Background(), "a", ReflectRequest{Query: "q", Scope: scope}); !errors.Is(err, ErrBadScope) {
			t.Errorf("scope %q err = %v, want ErrBadScope", scope, err)
		}
	}
}

// The rendered cap counts the <based on> wrapper: a fact admitted only
// because the wrapper was not counted pushes the output over the cap.
func TestReflectCountsItsWrapperWithinTheCap(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	_, _ = banks.AgentBankID(ctx, "a")

	answer := ""
	for utils.EstimateTokens(answer) < 285 {
		answer += "measurement observation record "
	}
	wrapper := utils.EstimateTokens(basedOnOpen + basedOnClose)
	var fact string
	for n := 1; n < 500 && fact == ""; n++ {
		candidate := strings.TrimSpace(strings.Repeat("fact ", n))
		line := RenderFact(ScopeAgent, "", candidate, false)
		oldFits := utils.EstimateTokens(answer)+1+utils.EstimateTokens(line) <= 300
		fitsWithWrapper := utils.EstimateTokens(answer)+wrapper+1+utils.EstimateTokens(line) <= 300
		if oldFits && !fitsWithWrapper {
			fact = candidate
		}
	}
	if fact == "" {
		t.Fatalf("could not size a fact that only fits without the wrapper (answer %d, wrapper %d)",
			utils.EstimateTokens(answer), wrapper)
	}

	fake.mu.Lock()
	fake.reflectText = answer
	fake.reflectFacts = []map[string]any{{"id": "m1", "text": fact, "type": "observation"}}
	fake.mu.Unlock()

	out, err := s.Reflect(ctx, "a", ReflectRequest{Query: "q", Scope: ScopeAgent, MaxTokens: 300})
	if err != nil {
		t.Fatalf("reflect: %v", err)
	}
	if got := utils.EstimateTokens(out.Text); got > 300 {
		t.Fatalf("rendered tokens = %d, want at most 300 (the wrapper counts)", got)
	}
	if out.Omitted != 1 {
		t.Fatalf("omitted = %d, want the fact that only fit without the wrapper", out.Omitted)
	}
}

// A fact that does not fit ends the list: later facts are not admitted
// after it, as recall does.
func TestReflectDropsFactsFromTheEnd(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	_, _ = banks.AgentBankID(ctx, "a")

	fake.mu.Lock()
	fake.reflectText = "short answer"
	fake.reflectFacts = []map[string]any{
		{"id": "m1", "text": strings.TrimSpace(strings.Repeat("fact detail ", 300)), "type": "observation"},
		{"id": "m2", "text": "later fact", "type": "observation"},
	}
	fake.mu.Unlock()

	out, err := s.Reflect(ctx, "a", ReflectRequest{Query: "q", Scope: ScopeAgent, MaxTokens: 300})
	if err != nil {
		t.Fatalf("reflect: %v", err)
	}
	if strings.Contains(out.Text, "later fact") {
		t.Fatalf("a later fact was admitted after one did not fit: %s", out.Text)
	}
	if out.Omitted != 2 {
		t.Fatalf("omitted = %d, want both facts", out.Omitted)
	}
}

// Reflect degrades like recall and never cuts the answer: dates and the
// unconsolidated marker go first, then facts that still do not fit.
func TestReflectNeverCutsTheAnswer(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	_, _ = banks.AgentBankID(ctx, "a")

	answer := ""
	for utils.EstimateTokens(answer) < 800 {
		answer += "measurement observation record "
	}
	remaining := reflectAnswerCap - utils.EstimateTokens(answer) - utils.EstimateTokens(basedOnOpen+basedOnClose)
	if remaining <= 0 {
		t.Fatalf("answer estimate left no fact budget: %d", remaining)
	}

	// Size a fact whose dated, marked line exceeds the room while its
	// compact form fits.
	var kept string
	for n := 1; n < 2000 && kept == ""; n++ {
		candidate := strings.TrimSpace(strings.Repeat("fact detail ", n))
		full := RenderFact(ScopeAgent, "2026-12-01T10:00:00Z", candidate, true)
		compact := RenderFact(ScopeAgent, "", candidate, false)
		if utils.EstimateTokens(full)+1 > remaining && utils.EstimateTokens(compact)+1 <= remaining {
			kept = candidate
		}
	}
	if kept == "" {
		t.Fatal("could not size a degradable fact for the remaining budget")
	}
	dropped := kept + kept

	fake.mu.Lock()
	fake.reflectText = answer
	fake.reflectFacts = []map[string]any{
		{"id": "m1", "text": kept, "type": "world", "occurred_start": "2026-12-01T10:00:00Z"},
		{"id": "m2", "text": dropped, "type": "world"},
	}
	fake.mu.Unlock()

	out, err := s.Reflect(ctx, "a", ReflectRequest{Query: "q", Scope: ScopeAgent})
	if err != nil {
		t.Fatalf("reflect: %v", err)
	}
	if !strings.Contains(out.Text, answer) {
		t.Error("the answer was cut; it must be generated to fit and returned whole")
	}
	if !strings.Contains(out.Text, kept) {
		t.Errorf("the cited fact was dropped instead of degrading: %s", out.Text)
	}
	if strings.Contains(out.Text, "2026-12-01") || strings.Contains(out.Text, "unconsolidated") {
		t.Errorf("the tight budget should have dropped the date and marker first: %s", out.Text)
	}
	if out.Omitted != 1 {
		t.Errorf("omitted = %d, want only the fact that cannot fit even compact", out.Omitted)
	}
}

func TestRecallDropsDatesBeforeFacts(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	agentBank, _ := banks.AgentBankID(ctx, "a")

	first := strings.TrimSpace(strings.Repeat("measurement observation record ", 40))
	second := strings.TrimSpace(strings.Repeat("alpha beta gamma delta ", 60))
	firstLine := RenderFact(ScopeAgent, "", first, false)
	compactSecond := RenderFact(ScopeAgent, "", second, false)
	// The cap fits the first fact and the second only once its date and
	// marker are dropped — the degradation order, in the estimator's unit.
	cap := utils.EstimateTokens(firstLine) + 1 + utils.EstimateTokens(compactSecond)

	fake.mu.Lock()
	fake.recallByBank[agentBank] = []map[string]any{
		{"id": "m1", "text": first, "type": "observation"},
		{"id": "m2", "text": second, "type": "world", "occurred_start": "2026-12-01T10:00:00Z"},
	}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeAgent, MaxTokens: cap})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(out.Block, second) {
		t.Fatalf("the second fact was dropped instead of degrading its prefix: %s", out.Block)
	}
	if strings.Contains(out.Block, "2026-12-01") || strings.Contains(out.Block, "unconsolidated") {
		t.Errorf("the tight budget should have dropped the date and marker first: %s", out.Block)
	}
	if out.Omitted != 0 {
		t.Errorf("omitted = %d, want 0", out.Omitted)
	}
}

func TestRecallToolBothBudgetsSplitByBank(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)
	agentBank, _ := banks.AgentBankID(ctx, "a")
	_, _ = userBank, agentBank

	if _, err := s.Recall(ctx, "a", RecallRequest{
		Query: "q", Scope: ScopeBoth, Automatic: false,
	}); err != nil {
		t.Fatalf("recall: %v", err)
	}

	maxByBank := map[string]float64{}
	for _, r := range fake.requestsLog() {
		if r.Method != "POST" || !strings.HasSuffix(r.Path, "/memories/recall") {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		maxByBank[r.Path] = body["max_tokens"].(float64)
	}
	if len(maxByBank) != 2 {
		t.Fatalf("recall requests = %d, want one per bank", len(maxByBank))
	}
	for path, mt := range maxByBank {
		switch {
		case strings.Contains(path, userBank):
			if mt != 512 {
				t.Errorf("user bank max_tokens = %v, want the 512 soft target", mt)
			}
		case strings.Contains(path, agentBank):
			if mt != 2048 {
				t.Errorf("agent bank max_tokens = %v, want the 2,048 remainder", mt)
			}
		default:
			t.Errorf("unexpected bank path %s", path)
		}
	}
}

// A requested cap below the user soft share scales that share down;
// the agent share gets nothing and the cap is never exceeded.
func TestMaxTokensFloorScalesUserShare(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)
	agentBank, _ := banks.AgentBankID(ctx, "a")

	var userText string
	for n := 1; n <= 500 && userText == ""; n++ {
		candidate := strings.TrimSpace(strings.Repeat("user preference detail ", n))
		line := RenderFact(ScopeUser, "", candidate, false)
		if tokens := utils.EstimateTokens(line); tokens >= 296 && tokens <= 300 {
			userText = candidate
		}
	}
	if userText == "" {
		t.Fatal("could not size a user fact that fills the cap")
	}

	fake.mu.Lock()
	fake.recallByBank[userBank] = []map[string]any{{"id": "u1", "text": userText, "type": "observation"}}
	fake.recallByBank[agentBank] = []map[string]any{{"id": "a1", "text": "agent only fact", "type": "observation"}}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth, MaxTokens: 300})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if tokens := utils.EstimateTokens(out.Block); tokens > 300 {
		t.Fatalf("block = %d tokens, want ≤ 300", tokens)
	}
	if strings.Contains(out.Block, "agent only fact") {
		t.Errorf("agent fact appeared though the user share consumed the cap: %s", out.Block)
	}
}

// Rank order interleaves the banks instead of concatenating them.
func TestInterleaveByRank(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)
	agentBank, _ := banks.AgentBankID(ctx, "a")

	fake.mu.Lock()
	fake.recallByBank[userBank] = []map[string]any{
		{"id": "u1", "text": "user-first", "type": "observation"},
		{"id": "u2", "text": "user-second", "type": "observation"},
	}
	fake.recallByBank[agentBank] = []map[string]any{
		{"id": "a1", "text": "agent-first", "type": "observation"},
		{"id": "a2", "text": "agent-second", "type": "observation"},
	}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth, MaxTokens: 2000})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	order := []string{"user-first", "agent-first", "user-second", "agent-second"}
	prev := -1
	for _, text := range order {
		at := strings.Index(out.Block, text)
		if at < 0 {
			t.Fatalf("fact %q missing from %s", text, out.Block)
		}
		if at <= prev {
			t.Fatalf("facts out of rank order (interleaved expected): %s", out.Block)
		}
		prev = at
	}
}

// A user-only recall below the soft target must clamp that share; the
// requested cap is never exceeded.
func TestMaxTokensClampsUserScope(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, _ := banks.UserBankID(ctx)

	var text string
	for n := 1; n <= 800 && text == ""; n++ {
		candidate := strings.TrimSpace(strings.Repeat("user preference detail ", n))
		if utils.EstimateTokens(RenderFact(ScopeUser, "", candidate, false)) > 400 {
			text = candidate
		}
	}
	if text == "" {
		t.Fatal("could not size a user fact above the cap")
	}
	fake.mu.Lock()
	fake.recallByBank[userBank] = []map[string]any{{"id": "u1", "text": text, "type": "observation"}}
	fake.mu.Unlock()

	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeUser, MaxTokens: 300})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if tokens := utils.EstimateTokens(out.Block); tokens > 300 {
		t.Fatalf("block = %d tokens, want ≤ 300", tokens)
	}
	if out.Block != "" {
		t.Fatalf("block = %q, want the oversized fact omitted", out.Block)
	}
}

// The outbound search and reflect queries carry the same scrubber as
// retention: the destination credential must not leave ava through a
// query.
func TestRecallAndReflectQueriesAreScrubbed(t *testing.T) {
	fake := newFakeHindsight(t)
	sqlDB := testdb.Open(t, true)
	s := NewService(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return fake.url(), "tenant-key", apitypes.MemoryModeExternal, nil
	}, zerolog.Nop())

	if _, err := s.Recall(context.Background(), "a", RecallRequest{
		Query: "what about tenant-key?", Scope: ScopeAgent,
	}); err != nil {
		t.Fatalf("recall: %v", err)
	}
	body := recallBody(t, fake)
	if q, _ := body["query"].(string); strings.Contains(q, "tenant-key") {
		t.Fatalf("recall query = %q, want the destination credential scrubbed", q)
	}

	if _, err := s.Reflect(context.Background(), "a", ReflectRequest{
		Query: "tenant-key?", Scope: ScopeAgent,
	}); err != nil {
		t.Fatalf("reflect: %v", err)
	}
	for _, r := range fake.requestsLog() {
		if r.Method != "POST" || !strings.HasSuffix(r.Path, "/reflect") {
			continue
		}
		var rb map[string]any
		if err := json.Unmarshal([]byte(r.Body), &rb); err != nil {
			t.Fatalf("decode reflect body: %v", err)
		}
		if q, _ := rb["query"].(string); strings.Contains(q, "tenant-key") {
			t.Fatalf("reflect query = %q, want it scrubbed", q)
		}
		return
	}
	t.Fatal("no reflect request recorded")
}

// A hung bank lookup is bounded by the stage deadline and never fails
// the turn: both banks report unavailable and the block is empty.
func TestRecallHungBanksAreBounded(t *testing.T) {
	fake := newFakeHindsight(t)
	s, _ := serviceForTest(t, fake.url())
	fake.mu.Lock()
	fake.recallHang = true
	fake.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth, Automatic: true})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if out.Block != "" {
		t.Fatalf("block = %q, want no block", out.Block)
	}
	if len(out.Unavailable) != 2 {
		t.Fatalf("unavailable = %v, want both banks", out.Unavailable)
	}
}

// A bank whose create hangs must not consume the other bank's budget:
// ensuring and fetching run per bank, so the healthy bank still answers.
func TestRecallHungBankCreateLeavesOtherBankUsable(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	userBank, err := banks.UserBankID(ctx)
	if err != nil {
		t.Fatalf("user bank: %v", err)
	}
	agentBank, err := banks.AgentBankID(ctx, "a")
	if err != nil {
		t.Fatalf("agent bank: %v", err)
	}
	fake.mu.Lock()
	fake.bankHang = map[string]bool{userBank: true}
	fake.recallByBank[agentBank] = []map[string]any{{"id": "a1", "text": "agent fact", "type": "observation"}}
	fake.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan RecallResult, 1)
	failed := make(chan error, 1)
	go func() {
		out, err := s.Recall(ctx, "a", RecallRequest{Query: "q", Scope: ScopeBoth, Automatic: true})
		if err != nil {
			failed <- err
			return
		}
		done <- out
	}()
	// The healthy bank must be reached while the other bank's create
	// hangs, not after it gives up.
	select {
	case <-fake.recallSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("the healthy bank was never reached while the user bank create hangs")
	}
	var out RecallResult
	select {
	case out = <-done:
	case err := <-failed:
		t.Fatalf("recall: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("recall did not return after the stage deadline")
	}
	if !strings.Contains(out.Block, "agent fact") {
		t.Fatalf("block = %q, want the healthy bank's fact", out.Block)
	}
	if len(out.Unavailable) != 1 || out.Unavailable[0] != ScopeUser {
		t.Fatalf("unavailable = %v, want the hung user bank alone", out.Unavailable)
	}
}

// max_tokens lowers the rendered reflect output cap, not only the
// answer budget.
func TestReflectMaxTokensCapsRenderedTotal(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	_, _ = banks.AgentBankID(ctx, "a")

	answer := strings.Repeat("answer detail ", 40)
	var fact string
	for n := 1; n <= 500 && fact == ""; n++ {
		candidate := strings.TrimSpace(strings.Repeat("fact detail ", n))
		if utils.EstimateTokens(RenderFact(ScopeAgent, "", candidate, false)) > 350 {
			fact = candidate
		}
	}
	if fact == "" {
		t.Fatal("could not size a fact above the lowered cap")
	}
	fake.mu.Lock()
	fake.reflectText = answer
	fake.reflectFacts = []map[string]any{{"id": "m1", "text": fact, "type": "observation"}}
	fake.mu.Unlock()

	out, err := s.Reflect(ctx, "a", ReflectRequest{Query: "q", Scope: ScopeAgent, MaxTokens: 300})
	if err != nil {
		t.Fatalf("reflect: %v", err)
	}
	if tokens := utils.EstimateTokens(out.Text); tokens > 300 {
		t.Fatalf("output = %d tokens, want ≤ 300", tokens)
	}
	if strings.Contains(out.Text, fact) {
		t.Fatal("fact admitted past the lowered cap")
	}
}

// A max_tokens above the int32 range must not wrap into a negative or
// absurd answer cap: the request stays inside the 1,024 cap.
func TestReflectMaxTokensOverflowCannotBypassCap(t *testing.T) {
	fake := newFakeHindsight(t)
	s, banks := serviceForTest(t, fake.url())
	ctx := context.Background()
	_, _ = banks.AgentBankID(ctx, "a")

	if _, err := s.Reflect(ctx, "a", ReflectRequest{Query: "q", Scope: ScopeAgent, MaxTokens: 1 << 31}); err != nil {
		t.Fatalf("reflect: %v", err)
	}
	var body map[string]any
	for _, r := range fake.requestsLog() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/reflect") {
			if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
				t.Fatalf("decode reflect body: %v", err)
			}
		}
	}
	if body == nil {
		t.Fatal("no reflect request recorded")
	}
	if mt, _ := body["max_tokens"].(float64); mt < 1 || mt > reflectAnswerCap {
		t.Fatalf("max_tokens = %v, want 1..%d", body["max_tokens"], reflectAnswerCap)
	}
}

package backend

// The native memory tools: exact descriptions, strict arguments, and
// results that never pretend an asynchronous save is searchable.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/memories"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

type stubMemory struct {
	recallResult memories.RecallResult
	recallErr    error
	recallReq    memories.RecallRequest

	reflectResult memories.ReflectResult
	reflectErr    error
	reflectReq    memories.ReflectRequest

	saveStatuses []memories.DeliveryStatus
	saveErr      error
	saveAgent    string
	saveTrigger  string
	saveContent  string
	saveCategory string
	saveStamp    string
	saves        int
}

func (s *stubMemory) Recall(_ context.Context, _ string, req memories.RecallRequest) (memories.RecallResult, error) {
	s.recallReq = req
	return s.recallResult, s.recallErr
}

func (s *stubMemory) Reflect(_ context.Context, _ string, req memories.ReflectRequest) (memories.ReflectResult, error) {
	s.reflectReq = req
	return s.reflectResult, s.reflectErr
}

func (s *stubMemory) EnqueueSave(_ context.Context, agentID, trigger, content, category, timestamp string) ([]memories.DeliveryStatus, error) {
	s.saves++
	s.saveAgent, s.saveTrigger, s.saveContent, s.saveCategory, s.saveStamp = agentID, trigger, content, category, timestamp
	return s.saveStatuses, s.saveErr
}

func memoryToolsForTest(t *testing.T, stub *stubMemory) map[string]*memoryToolEntry {
	t.Helper()
	entries := memoryToolEntries(stub, "agent-1", "user")
	byName := map[string]*memoryToolEntry{}
	for i := range entries {
		byName[entries[i].info.Name] = &entries[i]
	}
	return byName
}

func TestMemoryToolDescriptionsAreVerbatim(t *testing.T) {
	tools := memoryToolsForTest(t, &stubMemory{})
	want := map[string]string{
		"recall":  memoryRecallDescription,
		"reflect": memoryReflectDescription,
		"retain":  memoryRetainDescription,
	}
	for name, desc := range want {
		tool, ok := tools[name]
		if !ok {
			t.Fatalf("tool %q not registered", name)
		}
		if tool.info.Desc != desc {
			t.Errorf("%s description drifted:\n got %q\nwant %q", name, tool.info.Desc, desc)
		}
	}
}

func TestRecallDefaultsToBothScope(t *testing.T) {
	stub := &stubMemory{recallResult: memories.RecallResult{Block: "[user] x"}}
	tools := memoryToolsForTest(t, stub)

	out, err := tools["recall"].impl.InvokableRun(context.Background(), `{"query":"what do I prefer"}`)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if out != "[user] x" {
		t.Errorf("out = %q", out)
	}
	if stub.recallReq.Scope != memories.ScopeBoth {
		t.Errorf("scope = %q, want both by default", stub.recallReq.Scope)
	}
}

func TestRecallReportsOmittedFacts(t *testing.T) {
	stub := &stubMemory{recallResult: memories.RecallResult{Block: "[user] x", Omitted: 3}}
	out, _ := memoryToolsForTest(t, stub)["recall"].impl.InvokableRun(context.Background(), `{"query":"q"}`)
	if !strings.Contains(out, "3 more facts omitted") {
		t.Errorf("out = %q, want the omitted count", out)
	}
}

func TestReflectRequiresScopeAndRejectsBoth(t *testing.T) {
	stub := &stubMemory{}
	reflect := memoryToolsForTest(t, stub)["reflect"].impl

	out, err := reflect.InvokableRun(context.Background(), `{"query":"q"}`)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if !strings.Contains(out, `"scope" is required`) {
		t.Errorf("missing scope out = %q", out)
	}

	stub.reflectErr = memories.ErrBadScope
	out, _ = reflect.InvokableRun(context.Background(), `{"query":"q","scope":"both"}`)
	if !strings.Contains(out, "unsupported scope") {
		t.Errorf("both scope out = %q", out)
	}
}

func TestReflectForwardsBudgetAndAnswer(t *testing.T) {
	stub := &stubMemory{reflectResult: memories.ReflectResult{Text: "answer\n<based on>\nfacts"}}
	out, _ := memoryToolsForTest(t, stub)["reflect"].impl.InvokableRun(context.Background(),
		`{"query":"q","scope":"agent","budget":"low"}`)
	if out != "answer\n<based on>\nfacts" {
		t.Errorf("out = %q", out)
	}
	if stub.reflectReq.Budget != "low" || stub.reflectReq.Scope != "agent" {
		t.Errorf("forwarded = %+v", stub.reflectReq)
	}
}

func TestRetainForwardsAndFormatsPerBankStatus(t *testing.T) {
	stub := &stubMemory{saveStatuses: []memories.DeliveryStatus{
		{Scope: "user", State: "queued locally"},
		{Scope: "agent", State: "queued locally"},
	}}
	out, _ := memoryToolsForTest(t, stub)["retain"].impl.InvokableRun(context.Background(),
		`{"content":"prefers Go"}`)
	if out != "retain: user=queued locally, agent=queued locally" {
		t.Errorf("out = %q", out)
	}
	if stub.saveContent != "prefers Go" || stub.saveTrigger != "user" || stub.saveAgent != "agent-1" {
		t.Errorf("forwarded = %+v", stub)
	}
}

func TestRetainRejectsUnknownArgument(t *testing.T) {
	stub := &stubMemory{}
	out, _ := memoryToolsForTest(t, stub)["retain"].impl.InvokableRun(context.Background(),
		`{"content":"x","bank_id":"someone-else"}`)
	if !strings.Contains(out, `unknown argument "bank_id"`) {
		t.Errorf("out = %q", out)
	}
	if stub.saves != 0 {
		t.Error("a malformed call must not enqueue a save")
	}
}

func TestRetainOffSavesNothing(t *testing.T) {
	stub := &stubMemory{}
	out, _ := memoryToolsForTest(t, stub)["retain"].impl.InvokableRun(context.Background(),
		`{"content":"x"}`)
	if !strings.Contains(out, "memory is off") {
		t.Errorf("out = %q", out)
	}
}

func TestRetainProviderFailureIsResultText(t *testing.T) {
	stub := &stubMemory{saveErr: errors.New("boom")}
	out, err := memoryToolsForTest(t, stub)["retain"].impl.InvokableRun(context.Background(),
		`{"content":"x"}`)
	if err != nil {
		t.Fatalf("a provider failure must stay result text, got run error %v", err)
	}
	if !strings.Contains(out, "boom") {
		t.Errorf("out = %q", out)
	}
}

// hasToolName reports whether a resolved run set advertises name.
func hasToolName(resolved RunTools, name string) bool {
	for _, info := range resolved.Infos {
		if info.Name == name {
			return true
		}
	}
	return false
}

// memoryToolset builds a service whose connection lookup counts calls
// and answers the given mode and error.
func memoryToolset(t *testing.T, mode apitypes.MemoryMode, connErr error, calls *int) *RunService {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	svc := &RunService{queries: queries}
	svc.memSvc = memories.NewService(sqlDB, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		*calls++
		return "http://hindsight.local", "tenant-key", mode, connErr
	}, zerolog.Nop())
	return svc
}

// The assembly decision alone gates the memory tools: off registers
// none and consults no setup.
func TestMemoryOffAdvertisesNoTools(t *testing.T) {
	calls := 0
	svc := memoryToolset(t, apitypes.MemoryModeExternal, nil, &calls)
	resolved, err := svc.AgentTools(context.Background(), "research", "user", false)
	if err != nil {
		t.Fatalf("AgentTools: %v", err)
	}
	for _, name := range []string{"recall", "reflect", "retain"} {
		if hasToolName(resolved, name) {
			t.Errorf("memory off advertised %q", name)
		}
	}
	if calls != 0 {
		t.Errorf("memory setup consulted %d times while off", calls)
	}
}

// Enabled keeps the tools even when the connection is unusable — the
// mode decides the advertised set, not a live probe.
func TestMemoryEnabledStillAdvertisesWhenRecallFails(t *testing.T) {
	calls := 0
	svc := memoryToolset(t, apitypes.MemoryModeExternal, errors.New("hindsight down"), &calls)
	resolved, err := svc.AgentTools(context.Background(), "research", "user", true)
	if err != nil {
		t.Fatalf("AgentTools: %v", err)
	}
	for _, name := range []string{"recall", "reflect", "retain"} {
		if !hasToolName(resolved, name) {
			t.Errorf("memory enabled but %q missing", name)
		}
	}
}

// The scope hint names each tool's actual options.
func TestRecallScopeErrorNamesBoth(t *testing.T) {
	stub := &stubMemory{recallErr: memories.ErrBadScope}
	out, err := memoryToolsForTest(t, stub)["recall"].impl.InvokableRun(context.Background(),
		`{"query":"q","scope":"everywhere"}`)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if out != "recall: unsupported scope (use user, agent, or both)" {
		t.Errorf("out = %q", out)
	}
}

func TestReflectScopeErrorOmitsBoth(t *testing.T) {
	stub := &stubMemory{reflectErr: memories.ErrBadScope}
	out, err := memoryToolsForTest(t, stub)["reflect"].impl.InvokableRun(context.Background(),
		`{"query":"q","scope":"both"}`)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if out != "reflect: unsupported scope (use user or agent)" {
		t.Errorf("out = %q", out)
	}
}

// An unavailable reflect bank is not an empty answer; the tool must
// keep the distinction recall already reports.
func TestReflectUnavailableIsNotNoAnswer(t *testing.T) {
	stub := &stubMemory{reflectResult: memories.ReflectResult{Unavailable: []string{"agent"}}}
	out, err := memoryToolsForTest(t, stub)["reflect"].impl.InvokableRun(context.Background(),
		`{"query":"q","scope":"agent"}`)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if !strings.Contains(out, "unavailable") || !strings.Contains(out, "agent") {
		t.Fatalf("out = %q, want the unavailable bank named", out)
	}
}

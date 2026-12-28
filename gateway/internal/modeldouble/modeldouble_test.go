package modeldouble_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/openai"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/modeldouble"
)

func cfg(protocol apitypes.ProviderProtocol) backend.ResolvedModel {
	return backend.ResolvedModel{BaseURL: "http://double", Model: "test-model", ProviderProtocol: protocol}
}

func openAI() backend.ResolvedModel    { return cfg(apitypes.ProviderProtocolOpenAIResponses) }
func anthropic() backend.ResolvedModel { return cfg(apitypes.ProviderProtocolAnthropic) }

func bound(t *testing.T, m *modeldouble.Model, c backend.ResolvedModel) model.BaseModel[*schema.AgenticMessage] {
	t.Helper()
	b, err := m.Factory()(context.Background(), c)
	if err != nil {
		t.Fatalf("Factory: %v", err)
	}
	return b
}

func recv(t *testing.T, sr *schema.StreamReader[*schema.AgenticMessage]) *schema.AgenticMessage {
	t.Helper()
	msg, err := sr.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	return msg
}

func TestStreamTextChunksThenCompleted(t *testing.T) {
	ctx := context.Background()
	d := modeldouble.New(modeldouble.Say("hel", "lo"))
	info := &schema.ToolInfo{Name: "lookup_code", Desc: "code"}
	input := []*schema.AgenticMessage{schema.UserAgenticMessage("hi")}
	sr, err := bound(t, d, openAI()).Stream(ctx, input, model.WithTools([]*schema.ToolInfo{info}))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer sr.Close()

	first, second := recv(t, sr), recv(t, sr)
	if got := first.ContentBlocks[0].AssistantGenText.Text; got != "hel" || first.ContentBlocks[0].StreamingMeta.Index != 0 {
		t.Fatalf("chunk 0 = %+v", first.ContentBlocks[0])
	}
	if got := second.ContentBlocks[0].AssistantGenText.Text; got != "lo" || second.ContentBlocks[0].StreamingMeta.Index != 0 {
		t.Fatalf("chunk 1 = %+v", second.ContentBlocks[0])
	}
	terminal := recv(t, sr)
	if len(terminal.ContentBlocks) != 0 {
		t.Fatalf("terminal chunk blocks = %+v, want none", terminal.ContentBlocks)
	}
	if terminal.ResponseMeta == nil || terminal.ResponseMeta.OpenAIExtension == nil ||
		terminal.ResponseMeta.OpenAIExtension.Status != openai.ResponseStatusCompleted {
		t.Fatalf("terminal meta = %+v, want completed", terminal.ResponseMeta)
	}
	if _, err := sr.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("after terminal Recv = %v, want io.EOF", err)
	}

	if d.CallCount() != 1 {
		t.Fatalf("CallCount = %d, want 1", d.CallCount())
	}
	call := d.Calls()[0]
	if call.Mode != modeldouble.ModeStream {
		t.Errorf("Mode = %q, want %q", call.Mode, modeldouble.ModeStream)
	}
	if len(call.Input) != 1 || call.Input[0] != input[0] {
		t.Errorf("Input = %+v, want the given slice", call.Input)
	}
	if len(call.Tools) != 1 || call.Tools[0].Name != info.Name {
		t.Errorf("Tools = %+v, want the bound tool", call.Tools)
	}
	if call.Model != openAI() {
		t.Errorf("Model = %+v, want the bound endpoint", call.Model)
	}
}

func TestGenerateConcatenates(t *testing.T) {
	d := modeldouble.New(modeldouble.Say("a", "b"))
	msg, err := bound(t, d, anthropic()).Generate(context.Background(), []*schema.AgenticMessage{schema.UserAgenticMessage("hi")})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(msg.ContentBlocks) != 1 || msg.ContentBlocks[0].AssistantGenText.Text != "ab" {
		t.Fatalf("blocks = %+v, want one text block \"ab\"", msg.ContentBlocks)
	}
	if msg.ResponseMeta == nil || msg.ResponseMeta.ClaudeExtension == nil ||
		msg.ResponseMeta.ClaudeExtension.StopReason != "end_turn" {
		t.Fatalf("meta = %+v, want Claude end_turn", msg.ResponseMeta)
	}
	if d.Calls()[0].Mode != modeldouble.ModeGenerate {
		t.Errorf("Mode = %q, want %q", d.Calls()[0].Mode, modeldouble.ModeGenerate)
	}
}

func TestDoneStopReasonByProtocol(t *testing.T) {
	o := modeldouble.New(modeldouble.ToolCall("c1", "fetch", "{}"))
	msg, err := bound(t, o, openAI()).Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if msg.ResponseMeta.OpenAIExtension.Status != openai.ResponseStatusCompleted {
		t.Errorf("OpenAI status = %q, want completed", msg.ResponseMeta.OpenAIExtension.Status)
	}
	if len(msg.ContentBlocks) != 1 || msg.ContentBlocks[0].FunctionToolCall == nil ||
		msg.ContentBlocks[0].FunctionToolCall.CallID != "c1" || msg.ContentBlocks[0].FunctionToolCall.Name != "fetch" ||
		msg.ContentBlocks[0].FunctionToolCall.Arguments != "{}" {
		t.Fatalf("blocks = %+v, want the tool call", msg.ContentBlocks)
	}

	a := modeldouble.New(modeldouble.ToolCall("c1", "fetch", "{}"))
	msg, err = bound(t, a, anthropic()).Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if msg.ResponseMeta.ClaudeExtension.StopReason != "tool_use" {
		t.Errorf("Anthropic stop reason = %q, want tool_use", msg.ResponseMeta.ClaudeExtension.StopReason)
	}
}

func TestReasoningCarriesSignature(t *testing.T) {
	d := modeldouble.New(modeldouble.Reasoning("think", "sig", "answer"))
	msg, err := bound(t, d, anthropic()).Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(msg.ContentBlocks) != 2 {
		t.Fatalf("blocks = %+v, want reasoning then text", msg.ContentBlocks)
	}
	if r := msg.ContentBlocks[0].Reasoning; r == nil || r.Text != "think" || r.Signature != "sig" {
		t.Fatalf("block 0 = %+v, want signed reasoning", msg.ContentBlocks[0])
	}
	if txt := msg.ContentBlocks[1].AssistantGenText; txt == nil || txt.Text != "answer" {
		t.Fatalf("block 1 = %+v, want text \"answer\"", msg.ContentBlocks[1])
	}
}

func TestIncompleteAndFailedStatus(t *testing.T) {
	o := modeldouble.New(modeldouble.Incomplete("max_tokens", "part"))
	msg, err := bound(t, o, openAI()).Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	ext := msg.ResponseMeta.OpenAIExtension
	if ext.Status != openai.ResponseStatusIncomplete || ext.IncompleteDetails == nil || ext.IncompleteDetails.Reason != "max_tokens" {
		t.Errorf("OpenAI incomplete = %+v", ext)
	}
	if len(msg.ContentBlocks) != 1 || msg.ContentBlocks[0].AssistantGenText.Text != "part" {
		t.Errorf("blocks = %+v, want text \"part\"", msg.ContentBlocks)
	}

	a := modeldouble.New(modeldouble.Incomplete("max_tokens", "part"))
	msg, err = bound(t, a, anthropic()).Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if msg.ResponseMeta.ClaudeExtension.StopReason != "max_tokens" {
		t.Errorf("Anthropic stop reason = %q, want max_tokens", msg.ResponseMeta.ClaudeExtension.StopReason)
	}

	f := modeldouble.New(modeldouble.Failed("server_error", "boom"))
	msg, err = bound(t, f, openAI()).Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	fe := msg.ResponseMeta.OpenAIExtension
	if fe.Status != openai.ResponseStatusFailed || fe.Error == nil || fe.Error.Code != "server_error" || fe.Error.Message != "boom" {
		t.Errorf("OpenAI failed = %+v", fe)
	}
}

func TestCutEndsStreamWithInProgressStatus(t *testing.T) {
	d := modeldouble.New(modeldouble.Turn(modeldouble.Text("partial"), modeldouble.Cut()))
	sr, err := bound(t, d, openAI()).Stream(context.Background(), nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer sr.Close()
	chunk := recv(t, sr)
	if chunk.ResponseMeta != nil || chunk.ContentBlocks[0].AssistantGenText.Text != "partial" {
		t.Fatalf("chunk = %+v, want text only", chunk)
	}
	// The dropped stream never sent a terminal event: its status is
	// still in_progress, not completed.
	cut := recv(t, sr)
	if cut.ResponseMeta == nil || cut.ResponseMeta.OpenAIExtension == nil ||
		cut.ResponseMeta.OpenAIExtension.Status != openai.ResponseStatusInProgress {
		t.Fatalf("cut chunk meta = %+v, want in_progress", cut.ResponseMeta)
	}
	if len(cut.ContentBlocks) != 0 {
		t.Fatalf("cut chunk blocks = %+v, want none", cut.ContentBlocks)
	}
	if _, err := sr.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("after cut Recv = %v, want io.EOF", err)
	}
}

func TestTurnStopsAtFirstTerminalStep(t *testing.T) {
	// A terminal step ends the reply like a provider's terminal event:
	// nothing scripted after it reaches the stream.
	d := modeldouble.New(modeldouble.Turn(modeldouble.Text("a"), modeldouble.Done(), modeldouble.Text("late"), modeldouble.Hold("never")))
	sr, err := bound(t, d, openAI()).Stream(context.Background(), nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer sr.Close()
	if got := recv(t, sr).ContentBlocks[0].AssistantGenText.Text; got != "a" {
		t.Fatalf("chunk 0 text = %q, want a", got)
	}
	terminal := recv(t, sr)
	if terminal.ResponseMeta == nil || terminal.ResponseMeta.OpenAIExtension.Status != openai.ResponseStatusCompleted {
		t.Fatalf("terminal meta = %+v, want completed", terminal.ResponseMeta)
	}
	if _, err := sr.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("after terminal Recv = %v, want io.EOF", err)
	}
}

func TestHoldBlocksUntilGateOrContext(t *testing.T) {
	d := modeldouble.New(modeldouble.Turn(modeldouble.Text("a"), modeldouble.Hold("go"), modeldouble.Done()))
	sr, err := bound(t, d, openAI()).Stream(context.Background(), nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer sr.Close()
	if got := recv(t, sr).ContentBlocks[0].AssistantGenText.Text; got != "a" {
		t.Fatalf("first chunk = %q, want a", got)
	}
	got := make(chan error, 1)
	go func() {
		_, err := sr.Recv()
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("second Recv returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if d.CallCount() != 1 {
		t.Fatalf("CallCount = %d, want 1 while held", d.CallCount())
	}
	d.OpenGate("go")
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("after OpenGate Recv: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second Recv did not return after OpenGate")
	}

	ctx, cancel := context.WithCancel(context.Background())
	d2 := modeldouble.New(modeldouble.Turn(modeldouble.Hold("never"), modeldouble.Done()))
	sr2, err := bound(t, d2, openAI()).Stream(ctx, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer sr2.Close()
	cancel()
	if _, err := sr2.Recv(); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Recv = %v, want context.Canceled", err)
	}
}

func TestFailAndExhausted(t *testing.T) {
	errBoom := errors.New("boom")
	d := modeldouble.New(modeldouble.Fail(errBoom), modeldouble.Fail(errBoom))
	if _, err := bound(t, d, openAI()).Stream(context.Background(), nil); !errors.Is(err, errBoom) {
		t.Fatalf("Stream err = %v, want boom", err)
	}
	if _, err := bound(t, d, openAI()).Generate(context.Background(), nil); !errors.Is(err, errBoom) {
		t.Fatalf("Generate err = %v, want boom", err)
	}
	if d.CallCount() != 2 {
		t.Fatalf("CallCount = %d, want 2", d.CallCount())
	}
	if _, err := bound(t, d, openAI()).Generate(context.Background(), nil); !errors.Is(err, modeldouble.ErrScriptExhausted) {
		t.Fatalf("exhausted err = %v, want ErrScriptExhausted", err)
	}
}

func TestLoadKeepsRecordingAndGates(t *testing.T) {
	d := modeldouble.New(modeldouble.Say("one"))
	if _, err := bound(t, d, openAI()).Generate(context.Background(), nil); err != nil {
		t.Fatalf("first Generate: %v", err)
	}
	d.OpenGate("g")
	d.Load(modeldouble.Turn(modeldouble.Hold("g"), modeldouble.Done()))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := bound(t, d, openAI()).Generate(ctx, nil); err != nil {
		t.Fatalf("Generate after Load: %v", err)
	}
	if d.CallCount() != 2 {
		t.Fatalf("CallCount = %d, want 2", d.CallCount())
	}
}

func TestRouteDispatchesByConfig(t *testing.T) {
	a, b := modeldouble.New(modeldouble.Say("a")), modeldouble.New(modeldouble.Say("b"))
	factory := modeldouble.Route(func(c backend.ResolvedModel) *modeldouble.Model {
		if c.ProviderProtocol == apitypes.ProviderProtocolAnthropic {
			return b
		}
		return a
	})
	m, err := factory(context.Background(), anthropic())
	if err != nil {
		t.Fatalf("Route factory: %v", err)
	}
	msg, err := m.Generate(context.Background(), nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := msg.ContentBlocks[0].AssistantGenText.Text; got != "b" {
		t.Fatalf("text = %q, want b", got)
	}
	if a.CallCount() != 0 || b.CallCount() != 1 {
		t.Fatalf("calls a=%d b=%d, want 0 and 1", a.CallCount(), b.CallCount())
	}
}

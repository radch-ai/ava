package testprovidertest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	agenticopenai "github.com/cloudwego/eino-ext/components/model/agenticopenai"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/utils/testprovider"
)

func TestMockServesSession(t *testing.T) {
	s := Session(t, testprovider.TextStream("resp_1", "final_answer", "Hello"))
	store := false
	model, err := agenticopenai.NewResponsesModel(context.Background(), &agenticopenai.ResponsesConfig{
		BaseURL: s.URL(), APIKey: "sk-test", Model: "test-model", Store: &store,
	})
	if err != nil {
		t.Fatalf("new model: %v", err)
	}

	stream, err := model.Stream(context.Background(), []*schema.AgenticMessage{
		schema.SystemAgenticMessage("sys"),
		schema.UserAgenticMessage("hi"),
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer stream.Close()
	var chunks []*schema.AgenticMessage
	for {
		chunk, err := stream.Recv()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("recv: %v", err)
			}
			break
		}
		chunks = append(chunks, chunk)
	}

	msg, err := schema.ConcatAgenticMessages(chunks)
	if err != nil {
		t.Fatalf("concat: %v", err)
	}
	if len(msg.ContentBlocks) != 1 || msg.ContentBlocks[0].AssistantGenText == nil {
		t.Fatalf("blocks = %d, want one assistant text block: %+v", len(msg.ContentBlocks), msg.ContentBlocks)
	}
	if got := msg.ContentBlocks[0].AssistantGenText.Text; got != "Hello" {
		t.Fatalf("text = %q, want Hello", got)
	}
	if msg.ResponseMeta == nil || msg.ResponseMeta.OpenAIExtension == nil {
		t.Fatalf("response meta = %+v, want the openai extension", msg.ResponseMeta)
	}
	if got := msg.ResponseMeta.OpenAIExtension.Status; got != "completed" {
		t.Fatalf("status = %q, want completed", got)
	}

	got := s.Requests()
	if len(got) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(got))
	}
	if !strings.HasSuffix(got[0].Path, "/responses") {
		t.Fatalf("path = %q, want it to end in /responses", got[0].Path)
	}
}

func TestSaveProviderPostsTheSaveRoute(t *testing.T) {
	var got struct {
		method, path string
		body         map[string]string
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"prov-1"}`))
	})

	id, status, body := saveProvider(api, "http://127.0.0.1:9/fixture", "anthropic", "P", "k")
	if id != "prov-1" || status != http.StatusCreated || body != `{"id":"prov-1"}` {
		t.Fatalf("saveProvider = (%q, %d, %q), want the created id", id, status, body)
	}
	if got.method != http.MethodPost || got.path != "/providers" {
		t.Fatalf("request = %s %s, want POST /providers", got.method, got.path)
	}
	want := map[string]string{
		"name": "P", "baseUrl": "http://127.0.0.1:9/fixture", "protocol": "anthropic", "apiKey": "k",
	}
	for field, value := range want {
		if got.body[field] != value {
			t.Errorf("body %s = %q, want %q", field, got.body[field], value)
		}
	}

	rejected := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"Connection check failed: endpoint rejected the request (401)"}`))
	})
	id, status, body = saveProvider(rejected, "http://127.0.0.1:9/fixture", "openai", "P", "wrong")
	if id != "" || status != http.StatusBadRequest || !strings.Contains(body, "Connection check failed") {
		t.Fatalf("rejected saveProvider = (%q, %d, %q), want empty id and the 400 body", id, status, body)
	}
}

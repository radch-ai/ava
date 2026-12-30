//go:build liveoverflow

package livetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/cloudwego/eino/schema"
	"github.com/openai/openai-go/v3"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/gateway/internal/agent"
)

// overflowCallTimeout bounds one bridge call: the payload uploads and
// the provider rejects it. A model that started generating is the
// accepted case the test fails on.
const overflowCallTimeout = 2 * time.Minute

// The bridge hands the provider's typed error up its wrap chain, and
// the matcher classifies it there — the non-streamed shape the compact
// lane sees.
func TestLiveContextOverflowBridge(t *testing.T) {
	for _, proto := range liveProtocols {
		t.Run(string(proto), func(t *testing.T) {
			p := live.providers[proto]
			resolved := resolveLive(t, p)
			// The Messages SDK refuses a non-streamed call above 21,333
			// max_tokens before sending it (a zero cap becomes the 32,000
			// run cap), so the row is fitted like the compact lane's
			// nonStreamingCfg: to the summarizer budget.
			if proto == apitypes.ProviderProtocolAnthropic && (resolved.MaxOutputTokens <= 0 || resolved.MaxOutputTokens > 8_192) {
				resolved.MaxOutputTokens = 8_192
			}
			over := overWindow(resolved)
			bridge, err := agent.NewModel(context.Background(), resolved)
			if err != nil {
				t.Fatalf("building the %s bridge failed: %v", proto, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), overflowCallTimeout)
			defer cancel()
			_, err = bridge.Generate(ctx, []*schema.AgenticMessage{schema.UserAgenticMessage(over.text)})
			switch {
			case err == nil:
				t.Fatalf("the provider accepted the over-window payload — %s; raise overflowFloorTokens", over)
			case !agent.IsContextOverflow(err):
				t.Fatalf("the overflow rejection is not classified — add its constant. typed fields: %s\nerror: %v",
					typedFields(err), err)
			}
		})
	}
}

// typedFields names what the SDK typed on the error, so the next stored
// constant is obvious: the OpenAI code, or the Anthropic status, type
// and raw body.
func typedFields(err error) string {
	var openAIErr *openai.Error
	if errors.As(err, &openAIErr) {
		return fmt.Sprintf("openai: status=%d code=%q type=%q message=%q",
			openAIErr.StatusCode, openAIErr.Code, openAIErr.Type, openAIErr.Message)
	}
	var anthropicErr *anthropic.Error
	if errors.As(err, &anthropicErr) {
		return fmt.Sprintf("anthropic: status=%d type=%q raw=%s",
			anthropicErr.StatusCode, anthropicErr.Type(), anthropicErr.RawJSON())
	}
	return "no SDK-typed error in the chain"
}

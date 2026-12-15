//go:build dev

package backend

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/utils/testprovider"
)

// seedDevProviders serves two keyless fixture sessions on one loopback
// listener and saves each as a provider row, so a dev runtime has
// connections to probe and list without real keys. Compiled only with
// -tags dev (just run-dev); the listener lives for the process.
func seedDevProviders(ctx context.Context, queries *db.Queries, logger zerolog.Logger) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	openai, err := testprovider.NewSession(testprovider.SessionConfig{
		Protocol: testprovider.ProtocolOpenAI,
		Models:   []testprovider.ModelSpec{{ID: "fixture-openai", Context: 8192}},
	})
	if err != nil {
		_ = ln.Close()
		return err
	}
	anthropic, err := testprovider.NewSession(testprovider.SessionConfig{
		Protocol: testprovider.ProtocolAnthropic,
		Models:   []testprovider.ModelSpec{{ID: "fixture-anthropic", Context: 8192, Output: 4096}},
	})
	if err != nil {
		_ = ln.Close()
		return err
	}

	mux := http.NewServeMux()
	openai.Mount(mux, "/openai")
	anthropic.Mount(mux, "/anthropic")
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	base := "http://" + ln.Addr().String()
	for _, p := range []struct{ name, protocol, url string }{
		{"Fixture (OpenAI)", testprovider.ProtocolOpenAI, base + "/openai"},
		{"Fixture (Anthropic)", testprovider.ProtocolAnthropic, base + "/anthropic"},
	} {
		if err := saveDevProvider(ctx, queries, p.name, p.protocol, p.url); err != nil {
			_ = srv.Close()
			return err
		}
	}
	logger.Info().
		Str("openai_base_url", base+"/openai").
		Str("anthropic_base_url", base+"/anthropic").
		Msg("dev provider fixture")
	return nil
}

// saveDevProvider writes one keyless fixture provider row, updating the
// existing row of the same name in place so a restart on a file database
// reuses it with the new listener's URL.
func saveDevProvider(ctx context.Context, queries *db.Queries, name, protocol, baseURL string) error {
	rows, err := queries.ListProviders(ctx)
	if err != nil {
		return fmt.Errorf("list providers: %w", err)
	}
	for _, row := range rows {
		if row.Name == name {
			if _, err := queries.UpdateProvider(ctx, db.UpdateProviderParams{
				Name: name, BaseUrl: baseURL, Protocol: protocol, Models: "[]", ID: row.ID,
			}); err != nil {
				return fmt.Errorf("update dev provider %q: %w", name, err)
			}
			return nil
		}
	}
	if err := queries.CreateProvider(ctx, db.CreateProviderParams{
		ID: uuid.NewString(), Name: name, BaseUrl: baseURL, Protocol: protocol, Models: "[]",
	}); err != nil {
		return fmt.Errorf("create dev provider %q: %w", name, err)
	}
	return nil
}

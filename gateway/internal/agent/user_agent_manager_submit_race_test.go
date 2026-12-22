package agent

// The admission race: a submit landing on a queue whose worker is on
// its way out must never strand an accepted item. The manager-owned
// state outlives the worker — its exit hook respawns one when work
// arrived during the exit — so every accepted prompt eventually
// executes, proved by the sink's user rows.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/utils/testprovider"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// raceMasterKey seals the race test's vault entries.
var raceMasterKey = []byte("race-master-key-0123456789abcdef")

// registerRaceProvider adds the fixture through the real provider API
// and returns the selection a prompt submits.
func registerRaceProvider(t *testing.T, api http.Handler, baseURL string) apitypes.ModelEntry {
	t.Helper()
	body, err := json.Marshal(apitypes.CreateProviderRequest{
		Name: "race-fixture", BaseURL: baseURL,
		Protocol: string(apitypes.ProviderProtocolOpenAI), APIKey: "sk-test",
	})
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/providers", strings.NewReader(string(body))))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created apitypes.CreateProviderResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	return apitypes.ModelEntry{ProviderID: created.ID, ID: "test-model"}
}

func TestSubmitRacingWorkerExitNeverStrandsAcceptedItems(t *testing.T) {
	// One plain answer per request: every run settles, so the only way
	// a prompt goes missing is a stranded admission.
	replies := make([]testprovider.Reply, 64)
	for i := range replies {
		replies[i] = testprovider.TextStream("resp-"+strconv.Itoa(i), "final_answer", "ok")
	}
	session := testprovidertest.Session(t, replies...)

	// The model path is the production one: the fixture registers
	// through the same API the UI calls, and resolution runs the real
	// backend's resolver.
	sqlDB, err := sqlstore.OpenSQLite(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	api, _, runs, err := backend.New(sqlDB, zerolog.Nop(), raceMasterKey,
		backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	require.NoError(t, err)
	entry := registerRaceProvider(t, api, session.URL())

	journal := newFakeJournal()

	// No idle timer exists anymore: the worker exits whenever the
	// queue has nothing runnable, so its exit races the senders the
	// whole way through on its own.
	// Constructed directly (whitebox): this package-internal test drives
	// m.state and the worker loop the suite builders cannot reach.
	m := NewUserAgentManager(zerolog.Nop(), &UserAgentManagerOptions{
		ResolveModel: runs.ResolveModel,
		Journal:      journal,
		// The thread seams are stubs: this test pins the admission
		// race, not the history the model replays.
		ActiveThreadID: func(context.Context, string) (string, error) { return "thread-stub", nil },
		GetAgentThread: func(context.Context, string, string) (backend.AgentThread, error) {
			return backend.AgentThread{}, nil
		},
	})
	s := m.state("agent-race")
	s.workerMu.Lock()
	s.worker = m.newWorker(s)
	s.workerMu.Unlock()

	const racers = 64
	accepted := make([]bool, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := m.Submit("agent-race", uuid.NewString(), fmt.Sprintf("hi-%d", i), &entry, "")
			accepted[i] = err == nil
		}(i)
	}
	wg.Wait()

	// Every reported success must show up as a started item — its user
	// row committed; an item stranded in a dead worker's wake never
	// would.
	require.Eventually(t, func() bool {
		journal.mu.Lock()
		defer journal.mu.Unlock()
		for i := range racers {
			if !accepted[i] {
				continue
			}
			found := false
			for _, item := range journal.items {
				if item.content == fmt.Sprintf("hi-%d", i) && item.state != "accepted" {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond,
		"a submit reported success but its prompt never ran")
}

package agent

// Cron job handler tests over the real store: lazy list, create
// guards, full-row update rules, delete, and the bundle's missing
// cronJobs key. Route mounting is pinned in backend's tests.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/api/providers"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
	"github.com/radch-ai/ava/utils/testprovider/testprovidertest"
)

// saveFixtureProvider starts a fixture session and saves it through the
// real POST /providers handler, returning the minted id. Jobs and
// heartbeats take it as their provider reference.
func saveFixtureProvider(t *testing.T, sqlDB *sql.DB) string {
	t.Helper()
	sess := testprovidertest.Session(t)
	master, err := vault.NewMasterAEAD(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /providers", api.Log(zerolog.Nop(), providers.CreateProvider(db.New(sqlDB), sqlDB, store, nil)))
	return testprovidertest.SaveProvider(t, mux, sess.URL(), "openai", "P1", "")
}

// cronStore opens a fresh store holding one regular agent and one
// fixture provider jobs can reference.
func cronStore(t *testing.T) (*db.Queries, string) {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	providerID := saveFixtureProvider(t, sqlDB)
	queries := db.New(sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
		SoulPersonality: "curious", SoulIdentity: "verifies claims",
		OperatingInstructions: "cite everything", ToolsContext: "",
	})
	return queries, providerID
}

func TestGetCronJobsEmptyList(t *testing.T) {
	queries, _ := cronStore(t)
	rec, err := serve(t, "GET /agent/{id}/cron-jobs", GetCronJobs(queries), http.MethodGet, "/agent/research/cron-jobs", "")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"cronJobs":[]}` {
		t.Errorf("body = %s, want {\"cronJobs\":[]}", got)
	}
}

func TestCreateCronJobMintsID(t *testing.T) {
	queries, providerID := cronStore(t)

	custom := "*/5 * * * *"
	body := `{"time":"09:00","frequency":"custom","cronExpression":"*/5 * * * *","model":null,"prompt":"hi"}`
	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs", body)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	var job apitypes.CronJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if job.ID == "" || job.Time != "09:00" || job.Frequency != apitypes.CronFrequencyCustom {
		t.Errorf("job = %+v", job)
	}
	if job.CronExpression == nil || *job.CronExpression != custom {
		t.Errorf("cronExpression = %v, want %q", job.CronExpression, custom)
	}
	if job.Model != nil {
		t.Errorf("model = %v, want nil (default routing)", job.Model)
	}

	rec, err = serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs",
		`{"time":"10:00","frequency":"daily","model":{"id":"m1","providerId":"`+providerID+`"},"prompt":"yo"}`)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", rec.Code, rec.Body)
	}
	var daily apitypes.CronJob
	if err := json.Unmarshal(rec.Body.Bytes(), &daily); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if daily.ID == "" || daily.ID == job.ID {
		t.Errorf("second id = %q, want fresh mint distinct from %q", daily.ID, job.ID)
	}
	if daily.CronExpression != nil {
		t.Errorf("daily cronExpression = %v, want none", daily.CronExpression)
	}
	if daily.Model == nil || daily.Model.ID != "m1" || daily.Model.ProviderID != providerID {
		t.Errorf("model = %v, want m1/%s (concrete pair)", daily.Model, providerID)
	}

	rec, err = serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs",
		`{"time":"10:00","frequency":"daily","cronExpression":"0 9 * * *","model":null,"prompt":"hi"}`)
	if err != nil || rec.Code != http.StatusBadRequest ||
		strings.TrimSpace(rec.Body.String()) != `{"message":"cronExpression applies only to frequency \"custom\""}` {
		t.Fatalf("daily with an expression = %d %s %v, want 400", rec.Code, rec.Body, err)
	}
}

// A model entry names both of its strings or neither: half a pair
// is refused on create and on rewrite, never stored as a cleared
// selection.
func TestCronJobRefusesHalfAModel(t *testing.T) {
	queries, _ := cronStore(t)
	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs",
		`{"time":"09:00","frequency":"daily","model":{"providerId":"p1"},"prompt":"hi"}`)
	if err != nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("create = %d %v, want 400", rec.Code, err)
	}
	rec, err = serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs",
		`{"time":"09:00","frequency":"daily","model":null,"prompt":"hi"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("seed = %d %v", rec.Code, err)
	}
	var seeded apitypes.CronJob
	if err := json.Unmarshal(rec.Body.Bytes(), &seeded); err != nil {
		t.Fatal(err)
	}
	rec, err = serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(queries), http.MethodPatch,
		"/agent/research/cron-jobs/"+seeded.ID, `{"time":"09:00","frequency":"daily","model":{"id":"m1"},"prompt":"hi"}`)
	if err != nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("rewrite = %d %v, want 400", rec.Code, err)
	}
}

func TestCreateCronJobGuards(t *testing.T) {
	queries, _ := cronStore(t)

	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs", "{bad json")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid request body") {
		t.Errorf("bad body = %d %s, want 400", rec.Code, rec.Body)
	}

	rec, err = serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/ghost/cron-jobs",
		`{"time":"09:00","frequency":"daily","prompt":"x"}`)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `Agent \"ghost\" not found`) {
		t.Errorf("unknown agent = %d %s, want 404", rec.Code, rec.Body)
	}
}

func TestUpdateCronJobFullRewrite(t *testing.T) {
	queries, providerID := cronStore(t)

	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs",
		`{"time":"09:00","frequency":"custom","cronExpression":"0 9 * * *","model":{"id":"m1","providerId":"`+providerID+`"},"prompt":"old"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("seed: %d %v", rec.Code, err)
	}
	var seeded apitypes.CronJob
	if err := json.Unmarshal(rec.Body.Bytes(), &seeded); err != nil {
		t.Fatalf("decode seed: %v", err)
	}

	// custom -> daily stores no expression; nil model -> NULL/NULL.
	rec, err = serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(queries), http.MethodPatch, "/agent/research/cron-jobs/"+seeded.ID,
		`{"time":"10:00","frequency":"daily","model":null,"prompt":"new"}`)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	var job apitypes.CronJob
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if job.CronExpression != nil {
		t.Errorf("daily cronExpression = %v, want none", job.CronExpression)
	}
	if job.Model != nil {
		t.Errorf("model = %v, want nil (default routing)", job.Model)
	}
	if job.Prompt != "new" || job.Time != "10:00" {
		t.Errorf("job = %+v", job)
	}

	rec, err = serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(queries), http.MethodPatch,
		"/agent/research/cron-jobs/"+seeded.ID, `{"time":"10:00","frequency":"daily","cronExpression":"0 9 * * *","model":null,"prompt":"new"}`)
	if err != nil || rec.Code != http.StatusBadRequest {
		t.Fatalf("daily with a stale expression = %d %v, want 400", rec.Code, err)
	}

	// daily -> custom stores the expression; concrete entry roundtrips.
	rec, err = serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(queries), http.MethodPatch, "/agent/research/cron-jobs/"+seeded.ID,
		`{"time":"11:00","frequency":"custom","cronExpression":"15 3 * * *","model":{"id":"m2","providerId":"`+providerID+`"},"prompt":"new"}`)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if job.CronExpression == nil || *job.CronExpression != "15 3 * * *" {
		t.Errorf("cronExpression = %v", job.CronExpression)
	}
	if job.Model == nil || job.Model.ID != "m2" || job.Model.ProviderID != providerID {
		t.Errorf("model = %v, want m2/%s (concrete pair)", job.Model, providerID)
	}
}

func TestUpdateCronJobUnknowns(t *testing.T) {
	queries, _ := cronStore(t)

	rec, err := serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(queries), http.MethodPatch, "/agent/ghost/cron-jobs/j1",
		`{"time":"09:00","frequency":"daily","prompt":"x"}`)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `Cron job \"j1\" not found`) {
		t.Errorf("unknown agent = %d %s, want 404", rec.Code, rec.Body)
	}

	rec, err = serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(queries), http.MethodPatch, "/agent/research/cron-jobs/missing",
		`{"time":"09:00","frequency":"daily","prompt":"x"}`)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `Cron job \"missing\" not found`) {
		t.Errorf("unknown job = %d %s, want 404", rec.Code, rec.Body)
	}
}

func TestDeleteCronJob(t *testing.T) {
	queries, _ := cronStore(t)

	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs",
		`{"time":"09:00","frequency":"daily","prompt":"x"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("seed: %d %v", rec.Code, err)
	}
	var seeded apitypes.CronJob
	if err := json.Unmarshal(rec.Body.Bytes(), &seeded); err != nil {
		t.Fatalf("decode seed: %v", err)
	}

	rec, err = serve(t, "DELETE /agent/{id}/cron-jobs/{jobId}", DeleteCronJob(queries), http.MethodDelete, "/agent/research/cron-jobs/"+seeded.ID, "")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Errorf("delete = %d %q, want 204 empty", rec.Code, rec.Body)
	}

	rec, err = serve(t, "DELETE /agent/{id}/cron-jobs/{jobId}", DeleteCronJob(queries), http.MethodDelete, "/agent/research/cron-jobs/"+seeded.ID, "")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `Cron job \"`+seeded.ID+`\" not found`) {
		t.Errorf("redelete = %d %s, want 404", rec.Code, rec.Body)
	}
}

// A job belongs to its agent: A's job deleted through B's path is a
// 404, and the job stays A's.
func TestDeleteCronJobIsAgentScoped(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	for _, id := range []string{"research", "scribe"} {
		testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: id, Name: id, Icon: "globe"})
	}
	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs",
		`{"time":"09:00","frequency":"daily","prompt":"x"}`)
	if err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("seed: %d %v", rec.Code, err)
	}
	var seeded apitypes.CronJob
	if err := json.Unmarshal(rec.Body.Bytes(), &seeded); err != nil {
		t.Fatalf("decode seed: %v", err)
	}

	rec, err = serve(t, "DELETE /agent/{id}/cron-jobs/{jobId}", DeleteCronJob(queries),
		http.MethodDelete, "/agent/scribe/cron-jobs/"+seeded.ID, "")
	if err != nil {
		t.Fatalf("cross-agent delete: %v", err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-agent delete = %d, want 404 (body %s)", rec.Code, rec.Body)
	}
	want := `{"message":"Cron job \"` + seeded.ID + `\" not found"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("cross-agent delete body = %s, want %s", got, want)
	}

	// The job still exists for its own agent.
	rec, err = serve(t, "GET /agent/{id}/cron-jobs", GetCronJobs(queries),
		http.MethodGet, "/agent/research/cron-jobs", "")
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("list: %d %v", rec.Code, err)
	}
	var out struct {
		CronJobs []apitypes.CronJob `json:"cronJobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	found := false
	for _, job := range out.CronJobs {
		if job.ID == seeded.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("research's cron jobs after the cross-agent delete = %+v, want %q still listed", out.CronJobs, seeded.ID)
	}
}

func TestDetailBundleHasNoCronJobs(t *testing.T) {
	queries, _ := cronStore(t)
	rec, err := serve(t, "GET /agent/{id}/config", GetAgentConfig(queries), http.MethodGet, "/agent/research/config", "")
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "cronJobs") {
		t.Errorf("bundle carries cronJobs: %s", rec.Body)
	}
}

// readBackFaultDB fails the N-th single-row read, so a handler's
// read-back can break while the write before it succeeds.
type readBackFaultDB struct {
	*sql.DB
	failAt int
	reads  int
}

func (d *readBackFaultDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	d.reads++
	if d.reads == d.failAt {
		// A Row cannot carry an error, so the read runs a query that
		// cannot succeed.
		return d.DB.QueryRowContext(ctx, `SELECT prompt FROM no_such_table`)
	}
	return d.DB.QueryRowContext(ctx, query, args...)
}

// expectWriteLanded confirms the fault hit the read-back — the second
// single-row read of either write handler — and that research's one
// stored job carries the prompt the write sent.
func expectWriteLanded(t *testing.T, sqlDB *sql.DB, fault *readBackFaultDB) {
	t.Helper()
	if fault.reads != 2 {
		t.Fatalf("single-row reads = %d, want 2: the lookup, then the read-back", fault.reads)
	}
	var n int
	var prompt string
	if err := sqlDB.QueryRow(
		`SELECT COUNT(*), MIN(prompt) FROM cron_jobs WHERE agent_id = 'research'`,
	).Scan(&n, &prompt); err != nil {
		t.Fatalf("read stored jobs: %v", err)
	}
	if n != 1 || prompt != "new" {
		t.Errorf("stored jobs = %d with prompt %q, want one with prompt new: the write must land before the read-back fails", n, prompt)
	}
}

// A store failure in the agent-row read is the contract 500, never
// net/http's implicit empty 200.
func TestGetCronJobsStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	breakAgentStore(t, sqlDB)

	rec, err := serve(t, "GET /agent/{id}/cron-jobs", GetCronJobs(db.New(sqlDB)),
		http.MethodGet, "/agent/research/cron-jobs", "")
	expectInternalError(t, rec, err)
}

func TestCreateCronJobStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	breakAgentStore(t, sqlDB)

	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(db.New(sqlDB)),
		http.MethodPost, "/agent/research/cron-jobs", `{"time":"09:00","frequency":"daily","prompt":"x"}`)
	expectInternalError(t, rec, err)
}

// A store failure in the job-row read is the contract 500 too; the 404
// is reserved for an absent row.
func TestUpdateCronJobLookupFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	// Break the job table under the handler: the lookup faults, it
	// does not miss.
	if _, err := sqlDB.Exec(`DROP TABLE cron_jobs`); err != nil {
		t.Fatalf("drop cron_jobs: %v", err)
	}

	rec, err := serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(db.New(sqlDB)),
		http.MethodPatch, "/agent/research/cron-jobs/j1", `{"time":"09:00","frequency":"daily","prompt":"x"}`)
	expectInternalError(t, rec, err)
}

// A failed read-back after a successful write is the contract 500,
// and the write stays landed.
func TestCreateCronJobReadBackFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	// The agent read passes; the read-back after the insert fails.
	fault := &readBackFaultDB{DB: sqlDB, failAt: 2}

	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(db.New(fault)),
		http.MethodPost, "/agent/research/cron-jobs", `{"time":"09:00","frequency":"daily","prompt":"new"}`)
	expectInternalError(t, rec, err)
	expectWriteLanded(t, sqlDB, fault)
}

func TestUpdateCronJobReadBackFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{
		ID: "research", Name: "Research", Icon: "globe",
	})
	if err := queries.CreateCronJob(t.Context(), db.CreateCronJobParams{
		ID: "j1", AgentID: "research", Time: "09:00", Frequency: "daily", Prompt: "old",
	}); err != nil {
		t.Fatalf("seed cron job: %v", err)
	}
	// The lookup passes; the read-back after the update fails.
	fault := &readBackFaultDB{DB: sqlDB, failAt: 2}

	rec, err := serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(db.New(fault)),
		http.MethodPatch, "/agent/research/cron-jobs/j1", `{"time":"09:00","frequency":"daily","prompt":"new"}`)
	expectInternalError(t, rec, err)
	expectWriteLanded(t, sqlDB, fault)
}

// A write body over the cap is a client error, like the subagent endpoints.
func TestCreateCronJobBodyTooLarge(t *testing.T) {
	queries, _ := cronStore(t)

	big := overCapBody(`{"time":"09:00","frequency":"daily","prompt":"`, "x", `"}`)
	rec, err := serve(t, "POST /agent/{id}/cron-jobs", CreateCronJob(queries), http.MethodPost, "/agent/research/cron-jobs", big)
	expectInvalidBody(t, rec, err)
}

func TestUpdateCronJobBodyTooLarge(t *testing.T) {
	queries, _ := cronStore(t)
	if err := queries.CreateCronJob(t.Context(), db.CreateCronJobParams{
		ID: "j1", AgentID: "research", Time: "09:00", Frequency: "daily", Prompt: "old",
	}); err != nil {
		t.Fatalf("seed cron job: %v", err)
	}

	big := overCapBody(`{"time":"09:00","frequency":"daily","prompt":"`, "x", `"}`)
	rec, err := serve(t, "PATCH /agent/{id}/cron-jobs/{jobId}", UpdateCronJob(queries), http.MethodPatch, "/agent/research/cron-jobs/j1", big)
	expectInvalidBody(t, rec, err)
}

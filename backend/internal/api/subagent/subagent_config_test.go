package subagent

// GetSubagentConfig / UpdateSubagentConfig handler tests over the real
// store: the seeded bundle, shallow patch semantics, and the absence
// of agent-only fields. Route mounting is pinned in backend's tests.

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/testdb"
)

// serve runs one handler behind its route pattern so PathValue
// resolves, and returns the recorder plus the handler's error - nil
// on handled client errors, non-nil on server faults, for api.Log.
func serve(t *testing.T, pattern string, h api.Handler, method, path, body string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	// Lift the pattern's wildcards into the request without going
	// through a real mux.
	pattern = strings.TrimPrefix(pattern, method+" ")
	for i, seg := range strings.Split(pattern, "/") {
		if name, ok := strings.CutPrefix(seg, "{"); ok {
			if name, ok = strings.CutSuffix(name, "}"); ok {
				req.SetPathValue(name, strings.Split(path, "/")[i])
			}
		}
	}
	rec := httptest.NewRecorder()
	return rec, h(rec, req)
}

// seedLibrarian opens a fresh store holding one subagent configuration.
func seedLibrarian(t *testing.T) *db.Queries {
	t.Helper()
	sqlDB := testdb.Open(t, true)
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
		SoulPersonality:         "patient", SoulIdentity: "keeps the shelves in order",
		OperatingInstructions: "cite sources", ToolsContext: "library card",
	})
	return db.New(sqlDB)
}

// storedConfig reads the configuration columns back from the store.
func storedConfig(t *testing.T, queries *db.Queries) db.Subagent {
	t.Helper()
	row, err := queries.GetSubagentConfig(t.Context(), "librarian")
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	return row
}

func TestGetSubagentConfig(t *testing.T) {
	queries := seedLibrarian(t)

	rec, err := serve(t, "GET /subagent/{id}/config", GetSubagentConfig(queries),
		http.MethodGet, "/subagent/librarian/config", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	// The stored selection is always stated: an inherited model is an
	// explicit null, never an omitted field.
	want := `{"id":"librarian","name":"Librarian","icon":"globe","callingAgentDescription":"Finds sources and returns cited findings","soul":{"personality":"patient","identity":"keeps the shelves in order"},"operatingInstructions":"cite sources","toolsContext":"library card","model":null}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}
}

func TestGetSubagentConfigUnknown(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "GET /subagent/{id}/config", GetSubagentConfig(queries),
		http.MethodGet, "/subagent/ghost/config", "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	want := `{"message":"Subagent \"ghost\" not found"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestUpdateSubagentConfigEachField(t *testing.T) {
	queries := seedLibrarian(t)

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config",
		`{"name":"Head Librarian","icon":"pencil","callingAgentDescription":"Runs the stacks","soul":{"personality":"stern","identity":"guards the stacks"},"operatingInstructions":"never lend","toolsContext":""}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	row := storedConfig(t, queries)
	if row.Name != "Head Librarian" || row.Icon != "pencil" ||
		row.CallingAgentDescription != "Runs the stacks" ||
		row.SoulPersonality != "stern" || row.SoulIdentity != "guards the stacks" ||
		row.OperatingInstructions != "never lend" || row.ToolsContext != "" {
		t.Errorf("stored row = %+v, want every field patched", row)
	}
	// The response is the same bundle GET serves.
	for _, want := range []string{
		`"id":"librarian"`, `"name":"Head Librarian"`, `"icon":"pencil"`,
		`"callingAgentDescription":"Runs the stacks"`,
		`"soul":{"personality":"stern","identity":"guards the stacks"}`,
		`"operatingInstructions":"never lend"`, `"toolsContext":""`,
		`"model":null`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("body missing %s:\n%s", want, rec.Body.String())
		}
	}
}

func TestUpdateSubagentConfigPartialPatch(t *testing.T) {
	queries := seedLibrarian(t)

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config",
		`{"operatingInstructions":"shush"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	row := storedConfig(t, queries)
	if row.Name != "Librarian" || row.Icon != "globe" ||
		row.CallingAgentDescription != "Finds sources and returns cited findings" ||
		row.SoulPersonality != "patient" || row.SoulIdentity != "keeps the shelves in order" ||
		row.OperatingInstructions != "shush" || row.ToolsContext != "library card" {
		t.Errorf("stored row = %+v, want only operating_instructions changed", row)
	}
}

func TestUpdateSubagentConfigEmptyPatchIsNoOp(t *testing.T) {
	queries := seedLibrarian(t)
	before := storedConfig(t, queries)

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if after := storedConfig(t, queries); after != before {
		t.Errorf("stored row = %+v, want unchanged %+v", after, before)
	}
}

func TestUpdateSubagentConfigUnknown(t *testing.T) {
	queries := db.New(testdb.Open(t, true))

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/ghost/config", `{"name":"Ghost"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	want := `{"message":"Subagent \"ghost\" not found"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestUpdateSubagentConfigMalformedBody(t *testing.T) {
	queries := seedLibrarian(t)
	for _, body := range []string{"", "not json"} {
		rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
			http.MethodPatch, "/subagent/librarian/config", body)
		if err != nil {
			t.Errorf("PATCH %q err = %v, want handled client error", body, err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %q status = %d, want 400", body, rec.Code)
		}
		want := `{"message":"Invalid request body"}`
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("PATCH %q body = %s, want %s", body, got, want)
		}
	}
}

func TestUpdateSubagentConfigBlankName(t *testing.T) {
	queries := seedLibrarian(t)

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", `{"name":"  "}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	want := `{"message":"Subagent name is required"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if row := storedConfig(t, queries); row.Name != "Librarian" {
		t.Errorf("stored name = %q, want the patch rejected", row.Name)
	}
}

// A rename is a plain column write: the unique index answers a name
// that already belongs to another subagent, as create does.
func TestUpdateSubagentConfigRenameToTakenName(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	for _, p := range []db.CreateSubagentParams{
		{ID: "librarian", Name: "Librarian", Icon: "globe", CallingAgentDescription: "Configuration seed", ToolsContext: "card"},
		{ID: "archivist", Name: "Archivist", Icon: "globe", CallingAgentDescription: "Configuration seed", ToolsContext: "card"},
	} {
		testdb.SeedSubagent(t, sqlDB, p)
	}
	queries := db.New(sqlDB)

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", `{"name":"Archivist"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	want := `{"message":"A subagent named \"Archivist\" already exists"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if row := storedConfig(t, queries); row.Name != "Librarian" {
		t.Errorf("stored name = %q, want the rename rejected", row.Name)
	}
}

// A body over the cap is a client error: the limited reader fails the
// decode before any store access.
func TestUpdateSubagentConfigBodyTooLarge(t *testing.T) {
	queries := seedLibrarian(t)

	big := `{"name":"` + strings.Repeat("x", 1<<20) + `"}`
	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", big)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Invalid request body"}` {
		t.Errorf("body = %s, want the contract error shape", got)
	}
}

// Store failures in the read and the update must surface as the
// contract 500, not net/http's implicit empty 200.
func TestSubagentConfigStoreFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	for _, table := range []string{"agent_subagent_memberships", "subagents"} {
		if _, err := sqlDB.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}

	rec, err := serve(t, "GET /subagent/{id}/config", GetSubagentConfig(queries),
		http.MethodGet, "/subagent/librarian/config", "")
	if err == nil {
		t.Fatal("GET store failure: want error returned for logging")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET status = %d, want 500", rec.Code)
	}

	rec, err = serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", `{"name":"Ghost"}`)
	if err == nil {
		t.Fatal("PATCH store failure: want error returned for logging")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("PATCH status = %d, want 500", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Internal server error"}` {
		t.Errorf("PATCH body = %s, want the contract error shape", got)
	}
}

// tailFailDB lets the PATCH's config load succeed and the update land,
// then fails the post-update re-read: the row was persisted but cannot
// be read back.
type tailFailDB struct {
	*sql.DB
	reads int
}

func (d *tailFailDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	d.reads++
	if d.reads == 2 {
		return d.DB.QueryRowContext(ctx, "SELECT no_such_column FROM subagents WHERE id = ?", args...)
	}
	return d.DB.QueryRowContext(ctx, query, args...)
}

// The post-update re-read must answer the contract 500 too: net/http's
// implicit empty 200 would report success over a persisted-but-unreadable row.
func TestUpdateSubagentConfigTailReadFailure(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	testdb.SeedSubagent(t, sqlDB, db.CreateSubagentParams{
		ID: "librarian", Name: "Librarian", Icon: "globe",
		CallingAgentDescription: "Finds sources and returns cited findings",
		SoulPersonality:         "patient", SoulIdentity: "keeps the shelves in order",
		OperatingInstructions: "cite sources", ToolsContext: "library card",
	})
	queries := db.New(&tailFailDB{DB: sqlDB})

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", `{"name":"Ghost"}`)
	if err == nil {
		t.Fatal("tail read failure: want error returned for logging")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Internal server error"}` {
		t.Errorf("body = %s, want the contract error shape", got)
	}
	// The update itself landed before the read failed.
	if row, readErr := db.New(sqlDB).GetSubagentConfig(t.Context(), "librarian"); readErr != nil || row.Name != "Ghost" {
		t.Fatalf("stored name = %q, err = %v: the row must persist through the failed response", row.Name, readErr)
	}
}

func TestUpdateSubagentConfigInvisibleName(t *testing.T) {
	queries := seedLibrarian(t)

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", `{"name":"Libra\u200Brian"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	want := `{"message":"Name cannot contain control or invisible characters"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if row := storedConfig(t, queries); row.Name != "Librarian" {
		t.Errorf("stored name = %q, want the patch rejected", row.Name)
	}
}

// seedConfigProvider inserts one provider row the model selection can
// name, through the store layer the handler uses.
func seedConfigProvider(t *testing.T, queries *db.Queries, id string) {
	t.Helper()
	if err := queries.CreateProvider(t.Context(), db.CreateProviderParams{
		ID: id, Name: "OpenAI", BaseUrl: "https://api.openai.com",
		Protocol: "openai-responses", Models: "[]",
	}); err != nil {
		t.Fatalf("seed provider %q: %v", id, err)
	}
}

// The model override is a stored pair: setting it survives a patch that
// omits model, and an explicit null clears it back to inheritance.
func TestUpdateSubagentConfigModelOverridePreservedAndCleared(t *testing.T) {
	queries := seedLibrarian(t)
	seedConfigProvider(t, queries, "p-openai")

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config",
		`{"model":{"id":"gpt-5","providerId":"p-openai"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if row := storedConfig(t, queries); row.Model.String != "gpt-5" || row.ProviderID.String != "p-openai" {
		t.Errorf("model pair = %q/%q, want gpt-5/p-openai", row.Model.String, row.ProviderID.String)
	}
	if !strings.Contains(rec.Body.String(), `"model":{"id":"gpt-5","providerId":"p-openai"}`) {
		t.Errorf("body missing stored model: %s", rec.Body.String())
	}

	// An unrelated patch leaves the stored selection alone.
	rec, err = serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config",
		`{"callingAgentDescription":"Still finds sources"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("callingAgentDescription patch status = %d, want 200", rec.Code)
	}
	row := storedConfig(t, queries)
	if row.CallingAgentDescription != "Still finds sources" {
		t.Errorf("callingAgentDescription = %q, want the patched text", row.CallingAgentDescription)
	}
	if row.Model.String != "gpt-5" || row.ProviderID.String != "p-openai" {
		t.Errorf("omitted model cleared the pair: %+v/%+v", row.Model, row.ProviderID)
	}

	// An explicit null clears both columns; the response states it.
	rec, err = serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config", `{"model":null}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("clear status = %d, want 200", rec.Code)
	}
	row = storedConfig(t, queries)
	if row.Model.Valid || row.ProviderID.Valid {
		t.Errorf("cleared pair = %+v/%+v, want NULLs", row.Model, row.ProviderID)
	}
	if !strings.Contains(rec.Body.String(), `"model":null`) {
		t.Errorf("body missing cleared model: %s", rec.Body.String())
	}
}

// A blank calling-agent description is a client error and must not
// persist a simultaneous change to another field.
func TestUpdateSubagentConfigCallingAgentDescriptionRequired(t *testing.T) {
	queries := seedLibrarian(t)

	rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
		http.MethodPatch, "/subagent/librarian/config",
		`{"callingAgentDescription":"   ","operatingInstructions":"shush"}`)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Calling agent description is required"}` {
		t.Errorf("body = %s, want the description error", got)
	}
	row := storedConfig(t, queries)
	if row.CallingAgentDescription != "Finds sources and returns cited findings" || row.OperatingInstructions != "cite sources" {
		t.Errorf("stored row = %+v, want no partial save", row)
	}
}

// A multi-line or control-bearing description is rejected on update and
// leaves the stored row unchanged.
func TestUpdateSubagentConfigCallingAgentDescriptionSingleLine(t *testing.T) {
	for _, body := range []string{
		`{"callingAgentDescription":"one\ntwo","operatingInstructions":"shush"}`,
		`{"callingAgentDescription":"one\ttwo"}`,
		`{"callingAgentDescription":"one\u2028two"}`,
		`{"callingAgentDescription":"one\u200btwo"}`,
	} {
		queries := seedLibrarian(t)
		rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
			http.MethodPatch, "/subagent/librarian/config", body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s status = %d, want 400", body, rec.Code)
		}
		if got := strings.TrimSpace(rec.Body.String()); got != `{"message":"Calling agent description cannot contain control or invisible characters"}` {
			t.Errorf("PATCH %s body = %s, want the single-line error", body, got)
		}
		row := storedConfig(t, queries)
		if row.CallingAgentDescription != "Finds sources and returns cited findings" || row.OperatingInstructions != "cite sources" {
			t.Errorf("PATCH %s stored row = %+v, want unchanged", body, row)
		}
	}
}

// Malformed objective selections and unknown providers are client
// errors, not stored values.
func TestUpdateSubagentConfigInvalidModelSelection(t *testing.T) {
	queries := seedLibrarian(t)
	seedConfigProvider(t, queries, "p-openai")

	for _, body := range []string{
		`{"model":{"id":"","providerId":"p-openai"}}`,
		`{"model":{"id":"gpt-5"}}`,
		`{"model":"gpt-5"}`,
		`{"model":{"id":"gpt-5","providerId":"gone"}}`,
	} {
		rec, err := serve(t, "PATCH /subagent/{id}/config", UpdateSubagentConfig(queries),
			http.MethodPatch, "/subagent/librarian/config", body)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s status = %d, want 400", body, rec.Code)
		}
	}
	if row := storedConfig(t, queries); row.Model.Valid || row.ProviderID.Valid {
		t.Errorf("invalid selections persisted: %+v/%+v", row.Model, row.ProviderID)
	}
}

package schema_test

// DB-enforced OAuth rules: the credential-owner columns on a server
// row, the attempt lifecycle, and the triggers that drop sealed
// material with the row that owns it. Flow behavior lives in the API
// and mcpauth tests.

import (
	"testing"

	"github.com/radch-ai/ava/backend/internal/testdb"
)

func TestMcpServerAuthModeAndGenerationAreTied(t *testing.T) {
	db := testdb.Open(t, true)
	svcID := testdb.SeedMcpServer(t, db, "svc", "https://svc.example/mcp")

	set := func(mode, generation string) error {
		_, err := db.Exec(`UPDATE mcp_servers SET auth_mode = ?, oauth_generation = ? WHERE id = ?`, mode, generation, svcID)
		return err
	}
	if err := set("oauth", "gen-1"); err != nil {
		t.Fatalf("oauth row with a generation: %v", err)
	}
	if err := set("manual", ""); err != nil {
		t.Fatalf("manual row without a generation: %v", err)
	}
	if err := set("oauth", ""); err == nil {
		t.Fatal("oauth row without a generation accepted, want CHECK rejection")
	}
	if err := set("manual", "gen-1"); err == nil {
		t.Fatal("manual row carrying a generation accepted, want CHECK rejection")
	}
	if err := set("token", "gen-1"); err == nil {
		t.Fatal("unknown auth_mode accepted, want CHECK rejection")
	}
}

func TestMcpOAuthAttemptShapeIsConstrained(t *testing.T) {
	db := testdb.Open(t, true)
	insert := `INSERT INTO mcp_oauth_attempts
		(id, state_digest, target_kind, target_ref, server_id, state, created_at, expires_at)
		VALUES (?, ?, ?, ?, NULL, ?, 1, 2)`
	args := func(id, digest, kind, state string) []any {
		return []any{id, digest, kind, "io.github.x/y", state}
	}
	if _, err := db.Exec(insert, args("a1", "d1", "catalog", "ready")...); err != nil {
		t.Fatalf("catalog attempt: %v", err)
	}
	if _, err := db.Exec(insert, args("a2", "d1", "catalog", "setup")...); err == nil {
		t.Fatal("duplicate state_digest accepted, want UNIQUE rejection")
	}
	if _, err := db.Exec(insert, args("a3", "d3", "catalog", "done")...); err == nil {
		t.Fatal("unknown lifecycle state accepted, want CHECK rejection")
	}
	if _, err := db.Exec(insert, args("a4", "d4", "tool", "setup")...); err == nil {
		t.Fatal("unknown target_kind accepted, want CHECK rejection")
	}
	// A draft attempt names no server row, like a catalog attempt.
	if _, err := db.Exec(insert, args("a8", "d8", "draft", "setup")...); err != nil {
		t.Fatalf("draft attempt: %v", err)
	}

	// server_id is tied to target_kind: a server attempt names its row,
	// a catalog attempt names none.
	svcID := testdb.SeedMcpServer(t, db, "svc", "https://svc.example/mcp")
	withServer := `INSERT INTO mcp_oauth_attempts
		(id, state_digest, target_kind, target_ref, server_id, state, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, 1, 2)`
	if _, err := db.Exec(withServer, "a5", "d5", "server", "helper", svcID, "ready"); err != nil {
		t.Fatalf("server attempt naming its row: %v", err)
	}
	if _, err := db.Exec(withServer, "a6", "d6", "server", "helper", nil, "ready"); err == nil {
		t.Fatal("server attempt without a row accepted, want CHECK rejection")
	}
	if _, err := db.Exec(withServer, "a7", "d7", "catalog", "io.github.x/y", svcID, "ready"); err == nil {
		t.Fatal("catalog attempt naming a row accepted, want CHECK rejection")
	}
}

func TestDeletingServerDropsItsOAuthMaterial(t *testing.T) {
	db := testdb.Open(t, true)
	svcID := testdb.SeedMcpServer(t, db, "svc", "https://svc.example/mcp")
	for _, name := range []string{"mcp-oauth/" + svcID, "mcp-oauth-attempt/a1", "mcp-server/" + svcID, "web-session:s1"} {
		if _, err := db.Exec(`INSERT INTO vault_entries (vault, name, kind, envelope, meta, updated_at)
			VALUES ('runtime', ?, 'k', 'AAAA', '', 0)`, name); err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO mcp_oauth_attempts
		(id, state_digest, target_kind, target_ref, server_id, state, created_at, expires_at)
		VALUES ('a1', 'd1', 'server', 'svc', ?, 'ready', 1, 2)`, svcID); err != nil {
		t.Fatalf("insert server attempt: %v", err)
	}

	if _, err := db.Exec(`DELETE FROM mcp_servers WHERE id = ?`, svcID); err != nil {
		t.Fatalf("delete server: %v", err)
	}

	var attempts int
	if err := db.QueryRow(`SELECT COUNT(*) FROM mcp_oauth_attempts`).Scan(&attempts); err != nil {
		t.Fatalf("count attempts: %v", err)
	}
	if attempts != 0 {
		t.Fatalf("pending reauthorization outlived its server: %d rows", attempts)
	}
	for _, name := range []string{"mcp-oauth/" + svcID, "mcp-oauth-attempt/a1"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM vault_entries WHERE name = ?`, name).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		if n != 0 {
			t.Fatalf("sealed material %s outlived the rows that owned it", name)
		}
	}
	// The triggers remove OAuth material only: the static blob and the
	// web session keep their own owners.
	for _, name := range []string{"mcp-server/" + svcID, "web-session:s1"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM vault_entries WHERE name = ?`, name).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		if n != 1 {
			t.Fatalf("%s removed by an OAuth trigger: %d rows", name, n)
		}
	}
}

func TestDeletingAttemptDropsItsPayload(t *testing.T) {
	db := testdb.Open(t, true)
	if _, err := db.Exec(`INSERT INTO vault_entries (vault, name, kind, envelope, meta, updated_at)
		VALUES ('runtime', 'mcp-oauth-attempt/a1', 'k', 'AAAA', '', 0)`); err != nil {
		t.Fatalf("insert payload: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO mcp_oauth_attempts
		(id, state_digest, target_kind, target_ref, server_id, state, created_at, expires_at)
		VALUES ('a1', 'd1', 'catalog', 'io.github.x/y', NULL, 'setup', 1, 2)`); err != nil {
		t.Fatalf("insert attempt: %v", err)
	}

	// The expiry sweep's own statement: the trigger rides every delete.
	if _, err := db.Exec(`DELETE FROM mcp_oauth_attempts WHERE expires_at <= 2`); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM vault_entries WHERE name = 'mcp-oauth-attempt/a1'`).Scan(&n); err != nil {
		t.Fatalf("count payload: %v", err)
	}
	if n != 0 {
		t.Fatalf("sealed attempt payload outlived its row: %d rows", n)
	}
}

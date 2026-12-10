package schema_test

// Populated-upgrade regression: a database holding real rows at the fixed
// checkpoint 0014 must survive every pending up migration applied by the
// production startup path, and a migration that fails partway must roll
// back without touching those rows.
//
// The checkpoint is intentionally fixed: adding an up migration extends the
// successful-upgrade test without editing it. A new relationship whose rows
// need protection gets its own populated fixture in the change that
// introduces it.

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/radch-ai/ava/backend/sqlstore"
)

const (
	guardServerID = "guard-server"
	guardToolID   = "guard-tool"
	guardAgentID  = "guard-agent"
)

// openAtCheckpoint builds a file-backed database at version 14 with the
// same pragmas the store uses, so the seed sees foreign keys and the
// deferred agent/thread pair behaves as in production.
func openAtCheckpoint(t *testing.T, path string, version uint) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"+
		"&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open checkpoint db: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	m := migrateInstance(t, db)
	// A fresh file cannot already sit at the checkpoint; any error here,
	// including ErrNoChange, means the fixture is wrong.
	if err := m.Migrate(version); err != nil {
		t.Fatalf("migrate to checkpoint %d: %v", version, err)
	}
	return db
}

// seedGuardRows writes the parent (an MCP server), a dependent tool, and an
// agent preference. Values are deliberately non-default so a rebuild that
// resets them is caught, not just a dropped row.
func seedGuardRows(t *testing.T, db *sql.DB) {
	t.Helper()
	seedAgentRow(t, db, guardAgentID)

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin seed: %v", err)
	}
	seed := []string{
		`INSERT INTO mcp_servers
			(id, name, tool_prefix, instructions, transport, command, args, env_keys, header_keys,
			 enabled, catalog_state, auth_mode, oauth_generation)
		 VALUES ('guard-server', 'Guard Server', 'Guard_Server', 'guard instructions',
			'stdio', 'guard-binary', '["--flag"]', '["GUARD_TOKEN"]', '["X-Guard"]', 0, 'paused',
			'oauth', 'guard-generation')`,
		`INSERT INTO tools
			(id, name, description, enabled, kind, server_id,
			 definition_json, definition_digest, reviewed_digest)
		 VALUES ('guard-tool', 'guard_tool', 'guarded tool', 1, 'mcp',
			'guard-server', '{"name":"guard_tool"}', 'digest-abc', 'digest-abc')`,
		`INSERT INTO agent_mcp_preferences (agent_id, server_id, enabled)
		 VALUES ('guard-agent', 'guard-server', 1)`,
	}
	for _, q := range seed {
		if _, err := tx.Exec(q); err != nil {
			_ = tx.Rollback()
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed: %v", err)
	}
}

// assertGuardRows reads each row back by full column value; a cascade or a
// table rebuild that loses rows or resets defaults fails here. It checks
// every column it seeds.
func assertGuardRows(t *testing.T, db *sql.DB) {
	t.Helper()

	var (
		name, toolPrefix, instructions                string
		transport, command, args, envKeys, headerKeys string
		authMode, oauthGeneration                     string
		catalogState                                  string
		enabled                                       int
	)
	err := db.QueryRow(
		`SELECT name, tool_prefix, instructions, transport, command, args, env_keys, header_keys,
		        enabled, catalog_state, auth_mode, oauth_generation
		   FROM mcp_servers WHERE id = ?`, guardServerID,
	).Scan(&name, &toolPrefix, &instructions, &transport, &command, &args, &envKeys, &headerKeys,
		&enabled, &catalogState, &authMode, &oauthGeneration)
	if err != nil {
		t.Fatalf("server row: %v", err)
	}
	if name != "Guard Server" || toolPrefix != "Guard_Server" || instructions != "guard instructions" ||
		transport != "stdio" || command != "guard-binary" ||
		args != `["--flag"]` || envKeys != `["GUARD_TOKEN"]` || headerKeys != `["X-Guard"]` ||
		enabled != 0 || catalogState != "paused" ||
		authMode != "oauth" || oauthGeneration != "guard-generation" {
		t.Fatalf("server row changed: name=%q prefix=%q instructions=%q transport=%q command=%q args=%q env=%q headers=%q enabled=%d state=%q auth=%q generation=%q",
			name, toolPrefix, instructions, transport, command, args, envKeys, headerKeys, enabled, catalogState,
			authMode, oauthGeneration)
	}

	var (
		toolName, toolDescription, kind, serverID, definition, digest, reviewed string
		toolEnabled                                                             int
	)
	err = db.QueryRow(
		`SELECT name, description, enabled, kind, server_id, definition_json,
		        definition_digest, reviewed_digest
		   FROM tools WHERE id = ?`, guardToolID,
	).Scan(&toolName, &toolDescription, &toolEnabled, &kind, &serverID,
		&definition, &digest, &reviewed)
	if err != nil {
		t.Fatalf("tool row: %v", err)
	}
	if toolName != "guard_tool" || toolDescription != "guarded tool" ||
		toolEnabled != 1 || kind != "mcp" || serverID != guardServerID ||
		definition != `{"name":"guard_tool"}` ||
		digest != "digest-abc" || reviewed != "digest-abc" {
		t.Fatalf("tool row changed: %+v",
			[]any{toolName, toolDescription, toolEnabled, kind, serverID, definition, digest, reviewed})
	}

	var prefEnabled int
	err = db.QueryRow(
		`SELECT enabled FROM agent_mcp_preferences WHERE agent_id = ? AND server_id = ?`,
		guardAgentID, guardServerID,
	).Scan(&prefEnabled)
	if err != nil {
		t.Fatalf("agent preference: %v", err)
	}
	if prefEnabled != 1 {
		t.Fatalf("agent preference enabled = %d, want 1", prefEnabled)
	}
}

func TestUpgradeFromCheckpointPreservesPopulatedRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ava.db")

	db := openAtCheckpoint(t, path, 14)
	seedGuardRows(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("close seed handle: %v", err)
	}

	// The production startup path: open, migrate every pending file.
	upgraded, err := sqlstore.OpenSQLite(path)
	if err != nil {
		t.Fatalf("upgrade through startup: %v", err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })

	assertGuardRows(t, upgraded)

	var foreignKeys int
	if err := upgraded.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d after upgrade, want 1", foreignKeys)
	}

	rows, err := upgraded.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		t.Fatal("foreign_key_check reported a violation after upgrade")
	}

	// Every up file ran: the recorded version is the highest one on disk,
	// and the version row is clean. golang-migrate keeps a single
	// (version, dirty) row, not one row per migration.
	var version, dirty int
	if err := upgraded.QueryRow(`SELECT version, dirty FROM schema_migrations`).
		Scan(&version, &dirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if want := latestUpVersion(t); version != want {
		t.Fatalf("schema version = %d, want %d (latest up file)", version, want)
	}
	if dirty != 0 {
		t.Fatalf("schema_migrations dirty = %d after a successful upgrade", dirty)
	}
}

func TestUpgradeFailureRollsBackPartialChanges(t *testing.T) {
	// The rollback proof needs 0015 to create mcp_oauth_attempts before
	// the failing index; a reorder would silently reduce it to an
	// absence check.
	body, err := os.ReadFile(filepath.Join("migrations", "0015_mcp_oauth.up.sql"))
	if err != nil {
		t.Fatalf("read 0015: %v", err)
	}
	created := strings.Index(string(body), "CREATE TABLE IF NOT EXISTS mcp_oauth_attempts")
	failing := strings.Index(string(body), "CREATE INDEX IF NOT EXISTS idx_mcp_oauth_attempts_expiry")
	if created < 0 || failing < created {
		t.Fatal("0015 no longer creates its table before the expires_at index; rework TestUpgradeFailureRollsBackPartialChanges")
	}

	path := filepath.Join(t.TempDir(), "ava.db")

	db := openAtCheckpoint(t, path, 14)
	seedGuardRows(t, db)
	// A table cannot share a name with an index: 0015 creates its table,
	// then fails on the index that carries this name.
	if _, err := db.Exec(`CREATE TABLE idx_mcp_oauth_attempts_expiry (stub)`); err != nil {
		t.Fatalf("stub index name: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed handle: %v", err)
	}

	_, err = sqlstore.OpenSQLite(path)
	if err == nil {
		t.Fatal("startup succeeded; want the 0015 index to fail")
	}
	if !strings.Contains(err.Error(), "there is already a table named idx_mcp_oauth_attempts_expiry") {
		t.Fatalf("startup error = %v, want the index-name collision", err)
	}

	// Inspect without migrating.
	after, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = after.Close() }()

	var objects int
	if err := after.QueryRow(`SELECT COUNT(*) FROM sqlite_schema
		WHERE tbl_name = 'mcp_oauth_attempts'`).Scan(&objects); err != nil {
		t.Fatalf("sqlite_schema: %v", err)
	}
	if objects != 0 {
		t.Fatalf("%d mcp_oauth_attempts object(s) survived the failed migration; want rollback", objects)
	}
	assertGuardRows(t, after)

	var version, dirty int
	if err := after.QueryRow(`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if version != 15 || dirty != 1 {
		t.Fatalf("schema_migrations = (%d, %d), want (15, 1)", version, dirty)
	}

	rows, err := after.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		t.Fatal("foreign_key_check reported a violation after rollback")
	}
}

// latestUpVersion parses the highest version prefix in migrations/, so the
// test follows the chain instead of hardcoding a number.
func latestUpVersion(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	max := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		prefix, _, ok := strings.Cut(e.Name(), "_")
		if !ok {
			t.Fatalf("migration file %q has no version prefix", e.Name())
		}
		n, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("migration file %q: %v", e.Name(), err)
		}
		if n > max {
			max = n
		}
	}
	if max == 0 {
		t.Fatal("no up migrations found")
	}
	return max
}

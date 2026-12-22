// Package subagentconfig reads one subagent configuration row into its
// wire shape — the one mapping the config endpoints and the runtime
// (a child run's setup) share.
package subagentconfig

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
)

// Load reads one configuration into the detail body: identity
// populated, name/icon pointers nil, the prompt texts carried. found
// is false for an unknown id; any other read failure is an error.
func Load(ctx context.Context, queries *db.Queries, id string) (apitypes.SubagentConfigWithIdentity, bool, error) {
	row, err := queries.GetSubagentConfig(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return apitypes.SubagentConfigWithIdentity{}, false, nil
	}
	if err != nil {
		return apitypes.SubagentConfigWithIdentity{}, false, fmt.Errorf("get subagent %q: %w", id, err)
	}

	fields := apitypes.SubagentEditableFields{
		CallingAgentDescription: &row.CallingAgentDescription,
		Soul:                    &apitypes.SoulConfig{Personality: row.SoulPersonality, Identity: row.SoulIdentity},
		OperatingInstructions:   &row.OperatingInstructions,
		ToolsContext:            &row.ToolsContext,
	}
	if row.Model.Valid && row.ProviderID.Valid {
		fields.Model = &apitypes.ModelEntry{ID: row.Model.String, ProviderID: row.ProviderID.String}
	}

	return apitypes.SubagentConfigWithIdentity{
		SubagentIdentity: apitypes.SubagentIdentity{
			ID:   row.ID,
			Name: row.Name,
			Icon: row.Icon,
		},
		SubagentConfig: apitypes.SubagentConfig{
			SubagentEditableFields: fields,
		},
	}, true, nil
}

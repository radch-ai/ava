package memories

// Bank identity and upstream provisioning. Hindsight banks are the
// unit of memory isolation: one shared user bank per installation and
// one private bank per agent. Their ids are <namespace>-user and
// <namespace>-<agentID>, using ava's agent ID verbatim, derived from an
// installation namespace persisted once; invalid agent IDs fail at
// Hindsight.
//
// The retain missions define the classification policy: Hindsight
// extracts under them, and ava deliberately keeps no classifier of its
// own.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	hindsight "github.com/vectorize-io/hindsight/hindsight-clients/go"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
)

const (
	// SharedUserRetainMission steers the shared user bank. Uncertain
	// classification and agent-specific work stay out of it.
	SharedUserRetainMission = "Retain clearly supported personal facts and other user-related information useful across agents. Exclude agent-specific work details and anything uncertain in meaning, attribution, or shared relevance."

	// PrivateAgentRetainMission steers an agent's private bank.
	PrivateAgentRetainMission = "Retain useful knowledge specific to this agent's work, including context, decisions, outcomes, procedures, and unresolved matters. Exclude clearly supported personal facts and other user-wide information intended for shared memory. Keep relevant uncertain information here, explicitly qualified as such."
)

// ErrMemoryOff reports that the saved mode disables every memory call.
var ErrMemoryOff = errors.New("memory is off")

// ConnFunc reads the saved destination; it is memory.Manager.Connection
// in production and a stub in tests.
type ConnFunc func(ctx context.Context) (baseURL, apiKey string, mode apitypes.MemoryMode, err error)

// Banks owns bank identity and the upstream "bank exists with this
// mission" guarantee. It is safe to call on every turn.
type Banks struct {
	q *db.Queries
}

func NewBanks(sqlDB *sql.DB) *Banks {
	return &Banks{q: db.New(sqlDB)}
}

// AgentBankID returns the agent's Hindsight bank id, using ava's agent
// ID verbatim: <namespace>-<agentID>.
func (b *Banks) AgentBankID(ctx context.Context, agentID string) (string, error) {
	namespace, err := b.namespace(ctx)
	if err != nil {
		return "", err
	}
	return namespace + "-" + agentID, nil
}

// UserBankID returns the installation's shared user bank id:
// <namespace>-user.
func (b *Banks) UserBankID(ctx context.Context) (string, error) {
	namespace, err := b.namespace(ctx)
	if err != nil {
		return "", err
	}
	return namespace + "-user", nil
}

// EnsureRemote creates or updates the bank with its mission at the
// destination of the caller's resolved client. It is called before
// every Hindsight memory operation, so the bank and any payload for
// this pass travel to the same server.
func (b *Banks) EnsureRemote(ctx context.Context, client *hindsight.APIClient, bankID, mission string) error {
	req := hindsight.CreateBankRequest{
		RetainMission: *hindsight.NewNullableString(&mission),
	}
	if _, _, err := client.BanksAPI.CreateOrUpdateBank(ctx, bankID).CreateBankRequest(req).Execute(); err != nil {
		return fmt.Errorf("ensure Hindsight bank %q: %w", bankID, err)
	}
	return nil
}

func (b *Banks) namespace(ctx context.Context) (string, error) {
	namespace, err := b.q.GetMemoryNamespace(ctx)
	if err == nil {
		return namespace, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read memory namespace: %w", err)
	}
	namespace = newNamespace()
	if err := b.q.InsertMemoryNamespace(ctx, namespace); err != nil {
		return "", fmt.Errorf("mint memory namespace: %w", err)
	}
	namespace, err = b.q.GetMemoryNamespace(ctx)
	if err != nil {
		return "", fmt.Errorf("read minted namespace: %w", err)
	}
	return namespace, nil
}

// newNamespace mints an opaque 16-hex-character owner namespace.
func newNamespace() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "ns" + hex.EncodeToString(raw[:])
	}
	return hex.EncodeToString(raw[:])
}

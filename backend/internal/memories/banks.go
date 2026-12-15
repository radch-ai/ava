package memories

// Bank identity and upstream provisioning. Hindsight banks are the
// unit of memory isolation: one shared user bank per installation and
// one private bank per agent. Their ids derive from an installation
// namespace persisted once, so two installations pointed at the same
// Hindsight server never collide, and a recreated agent with a reused
// name cannot inherit stale memory.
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
	"strings"
	"sync"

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

	mu      sync.Mutex
	ensured map[string]bool // destination|bank|mission
}

func NewBanks(sqlDB *sql.DB) *Banks {
	return &Banks{q: db.New(sqlDB), ensured: map[string]bool{}}
}

// EnsureAgentBank returns the agent's stable bank id, minting it on the
// first call. Concurrent calls converge on one row. The id carries a
// random suffix minted with the row, so an agent deleted and recreated
// under the same name gets a fresh bank instead of inheriting the old
// one's remote memory.
func (b *Banks) EnsureAgentBank(ctx context.Context, agentID string) (string, error) {
	namespace, err := b.namespace(ctx)
	if err != nil {
		return "", err
	}
	if err := b.q.InsertAgentBank(ctx, db.InsertAgentBankParams{
		AgentID: agentID,
		BankID:  NewAgentBankID(namespace, agentID),
	}); err != nil {
		return "", fmt.Errorf("persist agent bank: %w", err)
	}
	stored, err := b.q.GetAgentBank(ctx, agentID)
	if err != nil {
		return "", fmt.Errorf("read agent bank: %w", err)
	}
	return stored, nil
}

// EnsureUserBank returns the installation's shared user bank id.
func (b *Banks) EnsureUserBank(ctx context.Context) (string, error) {
	namespace, err := b.namespace(ctx)
	if err != nil {
		return "", err
	}
	return UserBankID(namespace), nil
}

// EnsureRemote creates or updates the bank with its mission at the
// destination of the caller's resolved client, so the bank and any
// payload for this pass travel to the same server. A repeat for the
// same destination and mission is a no-op for the process's lifetime;
// a destination change produces a new key and re-ensures.
func (b *Banks) EnsureRemote(ctx context.Context, client *hindsight.APIClient, baseURL, bankID, mission string) error {
	key := baseURL + "|" + bankID + "|" + mission
	if b.isEnsured(key) {
		return nil
	}
	req := hindsight.CreateBankRequest{
		Name:          *hindsight.NewNullableString(&bankID),
		RetainMission: *hindsight.NewNullableString(&mission),
	}
	if _, _, err := client.BanksAPI.CreateOrUpdateBank(ctx, bankID).CreateBankRequest(req).Execute(); err != nil {
		return fmt.Errorf("ensure Hindsight bank %q: %w", bankID, err)
	}
	b.mu.Lock()
	b.ensured[key] = true
	b.mu.Unlock()
	return nil
}

func (b *Banks) isEnsured(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ensured[key]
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

// NewAgentBankID mints an agent's Hindsight bank id: the installation
// namespace, a slug of the agent id, and a random suffix. The suffix is
// what keeps a recreated agent's bank distinct; the persisted row is
// the identity after the first call. Hindsight accepts at most 192
// bytes, forbids "/" and control characters, and reserves a leading
// "_".
func NewAgentBankID(namespace, agentID string) string {
	suffix := newSuffix()
	slug := sanitizeBankToken(agentID)
	// Reserve the namespace and the random suffix so the suffix — the
	// recreate guarantee — always survives the 192-byte limit.
	budget := 192 - len(namespace) - len(suffix) - 2
	if budget < 0 {
		budget = 0
	}
	if len(slug) > budget {
		slug = slug[:budget]
	}
	return namespace + "-" + slug + "-" + suffix
}

// UserBankID is the installation's shared user bank id.
func UserBankID(namespace string) string { return namespace + "-user" }

func newSuffix() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "b0000"
	}
	return hex.EncodeToString(raw[:])
}

func sanitizeBankToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "agent"
	}
	return out
}

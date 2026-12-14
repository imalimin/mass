package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type encryptedRecordMemory struct {
	identity.Repository
	records map[string]identity.EncryptedRecord
	audits  []string
}

func newEncryptedRecordMemory() *encryptedRecordMemory {
	return &encryptedRecordMemory{records: map[string]identity.EncryptedRecord{}}
}

func recKey(space, ownerID, name string) string {
	return space + "|" + ownerID + "|" + name
}

func (m *encryptedRecordMemory) SaveEncryptedRecord(_ context.Context, _, space string, rec identity.EncryptedRecord, auditTargetID string) error {
	cp := rec
	cp.Ciphertext = append([]byte(nil), rec.Ciphertext...)
	cp.Metadata = append(json.RawMessage(nil), rec.Metadata...)
	m.records[recKey(space, rec.OwnerID, rec.Name)] = cp
	m.audits = append(m.audits, "saved:"+space+":"+auditTargetID)
	return nil
}

func (m *encryptedRecordMemory) EncryptedRecordMeta(_ context.Context, _, space, ownerID, name string) (identity.EncryptedRecordMeta, error) {
	rec, ok := m.records[recKey(space, ownerID, name)]
	if !ok {
		return identity.EncryptedRecordMeta{}, identity.ErrNotFound
	}
	return rec.EncryptedRecordMeta, nil
}

func (m *encryptedRecordMemory) EncryptedRecordMetas(_ context.Context, _, space, ownerID, namePrefix string) ([]identity.EncryptedRecordMeta, error) {
	out := []identity.EncryptedRecordMeta{}
	for _, rec := range m.records {
		if rec.SpaceID == space && rec.OwnerID == ownerID && strings.HasPrefix(rec.Name, namePrefix) {
			out = append(out, rec.EncryptedRecordMeta)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *encryptedRecordMemory) ResolveEncryptedRecord(_ context.Context, _, space, ownerID, name string) (identity.EncryptedRecord, error) {
	rec, ok := m.records[recKey(space, ownerID, name)]
	if !ok {
		return identity.EncryptedRecord{}, identity.ErrNotFound
	}
	return rec, nil
}

func (m *encryptedRecordMemory) ResolveSharedEncryptedRecord(_ context.Context, _, _, sourceSpace, ownerID, name string) (identity.EncryptedRecord, error) {
	rec, ok := m.records[recKey(sourceSpace, ownerID, name)]
	if !ok {
		return identity.EncryptedRecord{}, identity.ErrNotFound
	}
	return rec, nil
}

func (m *encryptedRecordMemory) DeleteEncryptedRecord(_ context.Context, _, space, ownerID, name, auditTargetID string) error {
	if _, ok := m.records[recKey(space, ownerID, name)]; ok {
		delete(m.records, recKey(space, ownerID, name))
		m.audits = append(m.audits, "deleted:"+space+":"+auditTargetID)
	}
	return nil
}

func (m *encryptedRecordMemory) DeleteEncryptedRecordsByOwner(_ context.Context, _, space, ownerID, auditTargetID string) error {
	deleted := false
	for k, rec := range m.records {
		if rec.SpaceID == space && rec.OwnerID == ownerID {
			delete(m.records, k)
			deleted = true
		}
	}
	if deleted {
		m.audits = append(m.audits, "deleted:"+space+":"+auditTargetID)
	}
	return nil
}

func newTestIdentityService(t *testing.T, repo *encryptedRecordMemory) *identity.Service {
	t.Helper()
	key := bytes.Repeat([]byte{0x42}, 32)
	cipher, err := secrets.New(key)
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	svc, err := identity.New(repo, cipher, time.Hour, key)
	if err != nil {
		t.Fatalf("new identity service: %v", err)
	}
	return svc
}

func TestEncryptedRecordsGenericAndContextBoundAEAD(t *testing.T) {
	ctx := context.Background()
	repo := newEncryptedRecordMemory()
	svc := newTestIdentityService(t, repo)

	spaceA := storage.NewShortID()
	spaceB := storage.NewShortID()
	agentA := storage.NewShortID()

	// Save multiple heterogeneous encrypted records under the same table.
	if _, err := svc.SaveEncryptedRecord(ctx, "user-1", spaceA, "agent:"+agentA, "mcp:github", []byte(`{"token":"ghp_123456"}`), json.RawMessage(`{"provider":"github"}`), agentA); err != nil {
		t.Fatalf("save mcp record: %v", err)
	}
	if _, err := svc.SaveEncryptedRecord(ctx, "user-1", spaceA, "space:"+spaceA, "webhook:alerts", []byte(`{"secret":"whsec_abc"}`), json.RawMessage(`{"channel":"ops"}`), spaceA); err != nil {
		t.Fatalf("save space record: %v", err)
	}

	plain, meta, err := svc.OpenEncryptedRecord(ctx, "user-1", spaceA, "agent:"+agentA, "mcp:github")
	if err != nil {
		t.Fatalf("open mcp record: %v", err)
	}
	if string(plain) != `{"token":"ghp_123456"}` || string(meta.Metadata) != `{"provider":"github"}` {
		t.Fatalf("unexpected open result: plain=%q meta=%s", string(plain), string(meta.Metadata))
	}

	// Context-bound AEAD: swapping ciphertext to a different name or space must fail Open.
	stolen := repo.records[recKey(spaceA, "agent:"+agentA, "mcp:github")]
	tampered := stolen
	tampered.Name = "mcp:other"
	repo.records[recKey(spaceA, "agent:"+agentA, "mcp:other")] = tampered
	if _, _, err := svc.OpenEncryptedRecord(ctx, "user-1", spaceA, "agent:"+agentA, "mcp:other"); err == nil {
		t.Fatal("expected AEAD decryption failure when ciphertext is moved to another name")
	}

	crossSpace := stolen
	crossSpace.SpaceID = spaceB
	repo.records[recKey(spaceB, "agent:"+agentA, "mcp:github")] = crossSpace
	if _, _, err := svc.OpenEncryptedRecord(ctx, "user-1", spaceB, "agent:"+agentA, "mcp:github"); err == nil {
		t.Fatal("expected AEAD decryption failure when ciphertext is moved to another space")
	}

	// Owner-scoped cascade delete removes only matching owner records.
	if err := svc.DeleteEncryptedRecordsByOwner(ctx, "user-1", spaceA, "agent:"+agentA, agentA); err != nil {
		t.Fatalf("delete by owner: %v", err)
	}
	if _, err := svc.GetEncryptedRecordMeta(ctx, "user-1", spaceA, "agent:"+agentA, "mcp:github"); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("expected agent record deleted, got %v", err)
	}
	if _, err := svc.GetEncryptedRecordMeta(ctx, "user-1", spaceA, "space:"+spaceA, "webhook:alerts"); err != nil {
		t.Fatalf("expected space record preserved, got %v", err)
	}
}

func TestAgentWebToolCredentialFacadeAndSharedRun(t *testing.T) {
	ctx := context.Background()
	repo := newEncryptedRecordMemory()
	svc := newTestIdentityService(t, repo)

	sourceSpace := storage.NewShortID()
	callerSpace := storage.NewShortID()
	agentID := storage.NewShortID()

	// Reject malformed keys.
	for _, bad := range []string{"", " ", "sk-has space", "sk-line\nbreak"} {
		if _, err := svc.SaveAgentToolCredential(ctx, "u1", sourceSpace, agentID, run.WebTool, bad); !errors.Is(err, identity.ErrInvalid) {
			t.Fatalf("expected ErrInvalid for %q, got %v", bad, err)
		}
	}

	status, err := svc.SaveAgentToolCredential(ctx, "u1", sourceSpace, agentID, run.WebTool, "sk-deepseek-secret-9a2f")
	if err != nil {
		t.Fatalf("save web credential: %v", err)
	}
	if !status.Configured || status.KeyHint != "sk-...9a2f" || status.UpdatedAt == nil {
		t.Fatalf("unexpected credential status: %+v", status)
	}

	listed, err := svc.ListAgentToolCredentials(ctx, "u1", sourceSpace, agentID)
	if err != nil {
		t.Fatalf("list credentials: %v", err)
	}
	if !listed[run.WebTool].Configured || listed[run.WebTool].KeyHint != "sk-...9a2f" {
		t.Fatalf("unexpected listed credentials: %+v", listed)
	}

	// Local run resolution.
	localRun := run.Snapshot{SpaceID: sourceSpace, ActorID: "u1", Definition: run.Definition{AgentID: agentID}}
	creds := identity.RunWebCredentials{Identity: svc, RootRun: localRun, RootAgentID: agentID}
	key, err := creds.ResolveWebAPIKey(ctx, localRun)
	if err != nil || string(key) != "sk-deepseek-secret-9a2f" {
		t.Fatalf("resolve local web key: key=%q err=%v", string(key), err)
	}
	clear(key)

	// Shared public-agent resolution across spaces.
	sharedRun := run.Snapshot{SpaceID: callerSpace, AgentSourceSpaceID: sourceSpace, ActorID: "u2", Definition: run.Definition{AgentID: agentID}}
	sharedCreds := identity.RunWebCredentials{Identity: svc, RootRun: sharedRun, RootAgentID: agentID}
	sharedKey, err := sharedCreds.ResolveWebAPIKey(ctx, sharedRun)
	if err != nil || string(sharedKey) != "sk-deepseek-secret-9a2f" {
		t.Fatalf("resolve shared web key: key=%q err=%v", string(sharedKey), err)
	}
	clear(sharedKey)

	// Deleting revokes runtime resolution immediately.
	if err := svc.DeleteAgentToolCredential(ctx, "u1", sourceSpace, agentID, run.WebTool); err != nil {
		t.Fatalf("delete credential: %v", err)
	}
	if _, err := creds.ResolveWebAPIKey(ctx, localRun); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

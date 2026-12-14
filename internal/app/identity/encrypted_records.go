package identity

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const (
	ToolCredentialNamePrefix  = "tool:"
	WebToolCredentialProvider = "deepseek"
	MaxEncryptedPayloadBytes  = 8 << 20
	MaxToolAPIKeyBytes        = 8192
)

// EncryptedRecordMeta exposes non-sensitive metadata for an encrypted_records row.
// Plaintext, ciphertext, and key_id are deliberately excluded.
type EncryptedRecordMeta struct {
	SpaceID   string          `json:"-"`
	OwnerID   string          `json:"owner_id"`
	Name      string          `json:"name"`
	Metadata  json.RawMessage `json:"metadata"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// EncryptedRecord is the internal persistence carrier for encrypted_records.
type EncryptedRecord struct {
	EncryptedRecordMeta
	KeyID      string
	Ciphertext []byte
}

// EncryptedRecordRepository is implemented by persistence adapters that support
// the generic encrypted_records table.
type EncryptedRecordRepository interface {
	SaveEncryptedRecord(ctx context.Context, actor, space string, rec EncryptedRecord, auditTargetID string) error
	EncryptedRecordMeta(ctx context.Context, actor, space, ownerID, name string) (EncryptedRecordMeta, error)
	EncryptedRecordMetas(ctx context.Context, actor, space, ownerID, namePrefix string) ([]EncryptedRecordMeta, error)
	ResolveEncryptedRecord(ctx context.Context, actor, space, ownerID, name string) (EncryptedRecord, error)
	ResolveSharedEncryptedRecord(ctx context.Context, actor, space, sourceSpace, ownerID, name string) (EncryptedRecord, error)
	DeleteEncryptedRecord(ctx context.Context, actor, space, ownerID, name, auditTargetID string) error
	DeleteEncryptedRecordsByOwner(ctx context.Context, actor, space, ownerID, auditTargetID string) error
}

// ToolCredentialStatus is the masked status of a tool's credential returned to clients.
type ToolCredentialStatus struct {
	Configured bool       `json:"configured"`
	KeyHint    string     `json:"key_hint,omitempty"`
	UpdatedAt  *time.Time `json:"updated_at,omitempty"`
}

type webToolPayload struct {
	Version  int    `json:"v"`
	Provider string `json:"provider"`
	APIKey   string `json:"api_key"`
}

type webToolMetadata struct {
	Provider string `json:"provider"`
	KeyHint  string `json:"key_hint"`
}

func AgentOwnerID(agentID string) string {
	return "agent:" + agentID
}

func ToolRecordName(toolName string) string {
	return ToolCredentialNamePrefix + toolName
}

func encryptedRecordBinding(ownerID, name string) string {
	return "encrypted_record:" + ownerID + ":" + name
}

func validASCIIKey(value string, maxLen int) bool {
	if value == "" || len(value) > maxLen {
		return false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b <= 0x20 || b >= 0x7f {
			return false
		}
	}
	return true
}

func validToolAPIKey(raw string) bool {
	if raw == "" || len(raw) > MaxToolAPIKeyBytes || !utf8.ValidString(raw) {
		return false
	}
	if strings.TrimSpace(raw) != raw {
		return false
	}
	return !strings.ContainsAny(raw, " \t\r\n\x00")
}

// MaskAPIKey returns a non-sensitive display hint for an API key.
func MaskAPIKey(key string) string {
	runes := []rune(key)
	if len(runes) < 12 {
		return "***"
	}
	return string(runes[:3]) + "..." + string(runes[len(runes)-4:])
}

func (s *Service) encryptedRepo() (EncryptedRecordRepository, error) {
	if s == nil || s.Repo == nil {
		return nil, ErrNotFound
	}
	repo, ok := s.Repo.(EncryptedRecordRepository)
	if !ok {
		return nil, ErrNotFound
	}
	return repo, nil
}

// SaveEncryptedRecord seals plaintext with context-bound AEAD and upserts it into encrypted_records.
func (s *Service) SaveEncryptedRecord(ctx context.Context, actor, space, ownerID, name string, plaintext []byte, metadata json.RawMessage, auditTargetID string) (EncryptedRecordMeta, error) {
	if !validASCIIKey(ownerID, 64) || !validASCIIKey(name, 128) || len(plaintext) == 0 || len(plaintext) > MaxEncryptedPayloadBytes {
		return EncryptedRecordMeta{}, ErrInvalid
	}
	if auditTargetID == "" {
		auditTargetID = space
	}
	if !validASCIIKey(auditTargetID, 36) {
		return EncryptedRecordMeta{}, ErrInvalid
	}
	if len(metadata) == 0 {
		metadata = json.RawMessage(`{}`)
	}
	if !json.Valid(metadata) {
		return EncryptedRecordMeta{}, ErrInvalid
	}
	repo, err := s.encryptedRepo()
	if err != nil {
		return EncryptedRecordMeta{}, err
	}
	if s.Cipher == nil {
		return EncryptedRecordMeta{}, ErrInvalid
	}
	keyID, ciphertext, err := s.Cipher.Seal(space, encryptedRecordBinding(ownerID, name), plaintext)
	if err != nil {
		return EncryptedRecordMeta{}, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	rec := EncryptedRecord{
		EncryptedRecordMeta: EncryptedRecordMeta{
			SpaceID:   space,
			OwnerID:   ownerID,
			Name:      name,
			Metadata:  metadata,
			UpdatedAt: now,
		},
		KeyID:      keyID,
		Ciphertext: ciphertext,
	}
	if err := repo.SaveEncryptedRecord(ctx, actor, space, rec, auditTargetID); err != nil {
		return EncryptedRecordMeta{}, err
	}
	return rec.EncryptedRecordMeta, nil
}

// GetEncryptedRecordMeta fetches non-sensitive metadata without decrypting ciphertext.
func (s *Service) GetEncryptedRecordMeta(ctx context.Context, actor, space, ownerID, name string) (EncryptedRecordMeta, error) {
	if !validASCIIKey(ownerID, 64) || !validASCIIKey(name, 128) {
		return EncryptedRecordMeta{}, ErrInvalid
	}
	repo, err := s.encryptedRepo()
	if err != nil {
		return EncryptedRecordMeta{}, err
	}
	return repo.EncryptedRecordMeta(ctx, actor, space, ownerID, name)
}

// ListEncryptedRecordMeta lists non-sensitive metadata rows matching ownerID and namePrefix.
func (s *Service) ListEncryptedRecordMeta(ctx context.Context, actor, space, ownerID, namePrefix string) ([]EncryptedRecordMeta, error) {
	if !validASCIIKey(ownerID, 64) || len(namePrefix) > 128 {
		return nil, ErrInvalid
	}
	repo, err := s.encryptedRepo()
	if err != nil {
		return nil, err
	}
	return repo.EncryptedRecordMetas(ctx, actor, space, ownerID, namePrefix)
}

// OpenEncryptedRecord reads and decrypts a record with context-bound AEAD.
// Callers must clear the returned slice after use.
func (s *Service) OpenEncryptedRecord(ctx context.Context, actor, space, ownerID, name string) ([]byte, EncryptedRecordMeta, error) {
	if !validASCIIKey(ownerID, 64) || !validASCIIKey(name, 128) {
		return nil, EncryptedRecordMeta{}, ErrInvalid
	}
	repo, err := s.encryptedRepo()
	if err != nil {
		return nil, EncryptedRecordMeta{}, err
	}
	if s.Cipher == nil {
		return nil, EncryptedRecordMeta{}, ErrInvalid
	}
	rec, err := repo.ResolveEncryptedRecord(ctx, actor, space, ownerID, name)
	if err != nil {
		return nil, EncryptedRecordMeta{}, err
	}
	plain, err := s.Cipher.Open(space, encryptedRecordBinding(ownerID, name), rec.KeyID, rec.Ciphertext)
	if err != nil {
		return nil, EncryptedRecordMeta{}, err
	}
	return plain, rec.EncryptedRecordMeta, nil
}

// OpenSharedEncryptedRecord decrypts a record owned by sourceSpace for an actor authorized in space.
// Callers must verify public-agent sharing authorization before calling and clear the returned slice after use.
func (s *Service) OpenSharedEncryptedRecord(ctx context.Context, actor, space, sourceSpace, ownerID, name string) ([]byte, EncryptedRecordMeta, error) {
	if !validASCIIKey(ownerID, 64) || !validASCIIKey(name, 128) || sourceSpace == "" {
		return nil, EncryptedRecordMeta{}, ErrInvalid
	}
	repo, err := s.encryptedRepo()
	if err != nil {
		return nil, EncryptedRecordMeta{}, err
	}
	if s.Cipher == nil {
		return nil, EncryptedRecordMeta{}, ErrInvalid
	}
	rec, err := repo.ResolveSharedEncryptedRecord(ctx, actor, space, sourceSpace, ownerID, name)
	if err != nil {
		return nil, EncryptedRecordMeta{}, err
	}
	plain, err := s.Cipher.Open(sourceSpace, encryptedRecordBinding(ownerID, name), rec.KeyID, rec.Ciphertext)
	if err != nil {
		return nil, EncryptedRecordMeta{}, err
	}
	return plain, rec.EncryptedRecordMeta, nil
}

// DeleteEncryptedRecord deletes a single encrypted record.
func (s *Service) DeleteEncryptedRecord(ctx context.Context, actor, space, ownerID, name, auditTargetID string) error {
	if !validASCIIKey(ownerID, 64) || !validASCIIKey(name, 128) {
		return ErrInvalid
	}
	if auditTargetID == "" {
		auditTargetID = space
	}
	if !validASCIIKey(auditTargetID, 36) {
		return ErrInvalid
	}
	repo, err := s.encryptedRepo()
	if err != nil {
		return err
	}
	return repo.DeleteEncryptedRecord(ctx, actor, space, ownerID, name, auditTargetID)
}

// DeleteEncryptedRecordsByOwner deletes every encrypted record belonging to ownerID in space.
func (s *Service) DeleteEncryptedRecordsByOwner(ctx context.Context, actor, space, ownerID, auditTargetID string) error {
	if !validASCIIKey(ownerID, 64) {
		return ErrInvalid
	}
	if auditTargetID == "" {
		auditTargetID = space
	}
	if !validASCIIKey(auditTargetID, 36) {
		return ErrInvalid
	}
	repo, err := s.encryptedRepo()
	if err != nil {
		return err
	}
	return repo.DeleteEncryptedRecordsByOwner(ctx, actor, space, ownerID, auditTargetID)
}

// --- Typed Facade for Agent Tool Credentials ---

func validAgentID(agentID string) bool {
	return storage.ValidShortID(agentID) || storage.ValidID(agentID)
}

func (s *Service) SaveAgentToolCredential(ctx context.Context, actor, space, agentID, toolName, apiKey string) (ToolCredentialStatus, error) {
	if !validAgentID(agentID) || toolName != run.WebTool || !validToolAPIKey(apiKey) {
		return ToolCredentialStatus{}, ErrInvalid
	}
	payload, err := json.Marshal(webToolPayload{
		Version:  1,
		Provider: WebToolCredentialProvider,
		APIKey:   apiKey,
	})
	if err != nil {
		return ToolCredentialStatus{}, err
	}
	defer clear(payload)
	hint := MaskAPIKey(apiKey)
	metaRaw, err := json.Marshal(webToolMetadata{
		Provider: WebToolCredentialProvider,
		KeyHint:  hint,
	})
	if err != nil {
		return ToolCredentialStatus{}, err
	}
	saved, err := s.SaveEncryptedRecord(ctx, actor, space, AgentOwnerID(agentID), ToolRecordName(toolName), payload, metaRaw, agentID)
	if err != nil {
		return ToolCredentialStatus{}, err
	}
	updatedAt := saved.UpdatedAt
	return ToolCredentialStatus{
		Configured: true,
		KeyHint:    hint,
		UpdatedAt:  &updatedAt,
	}, nil
}

func (s *Service) DeleteAgentToolCredential(ctx context.Context, actor, space, agentID, toolName string) error {
	if !validAgentID(agentID) || toolName != run.WebTool {
		return ErrInvalid
	}
	return s.DeleteEncryptedRecord(ctx, actor, space, AgentOwnerID(agentID), ToolRecordName(toolName), agentID)
}

func (s *Service) DeleteAgentEncryptedRecords(ctx context.Context, actor, space, agentID string) error {
	if !validAgentID(agentID) {
		return ErrInvalid
	}
	return s.DeleteEncryptedRecordsByOwner(ctx, actor, space, AgentOwnerID(agentID), agentID)
}

func (s *Service) HasAgentToolCredential(ctx context.Context, actor, space, agentID, toolName string) (bool, error) {
	if !validAgentID(agentID) || toolName != run.WebTool {
		return false, ErrInvalid
	}
	_, err := s.GetEncryptedRecordMeta(ctx, actor, space, AgentOwnerID(agentID), ToolRecordName(toolName))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) ListAgentToolCredentials(ctx context.Context, actor, space, agentID string) (map[string]ToolCredentialStatus, error) {
	if !validAgentID(agentID) {
		return nil, ErrInvalid
	}
	items, err := s.ListEncryptedRecordMeta(ctx, actor, space, AgentOwnerID(agentID), ToolCredentialNamePrefix)
	if err != nil {
		return nil, err
	}
	out := map[string]ToolCredentialStatus{}
	for _, item := range items {
		toolName, ok := strings.CutPrefix(item.Name, ToolCredentialNamePrefix)
		if !ok || toolName == "" {
			continue
		}
		var meta webToolMetadata
		_ = json.Unmarshal(item.Metadata, &meta)
		ts := item.UpdatedAt
		out[toolName] = ToolCredentialStatus{
			Configured: true,
			KeyHint:    meta.KeyHint,
			UpdatedAt:  &ts,
		}
	}
	return out, nil
}

func decodeWebAPIKey(plain []byte) ([]byte, error) {
	var payload webToolPayload
	if err := json.Unmarshal(plain, &payload); err != nil || strings.TrimSpace(payload.APIKey) == "" {
		return nil, ErrNotFound
	}
	key := []byte(payload.APIKey)
	payload.APIKey = ""
	return key, nil
}

// ResolveAgentWebAPIKey decrypts the DeepSeek API Key for a local-space Agent.
// Callers must clear the returned slice after use.
func (s *Service) ResolveAgentWebAPIKey(ctx context.Context, actor, space, agentID string) ([]byte, error) {
	if !validAgentID(agentID) {
		return nil, ErrInvalid
	}
	plain, _, err := s.OpenEncryptedRecord(ctx, actor, space, AgentOwnerID(agentID), ToolRecordName(run.WebTool))
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return decodeWebAPIKey(plain)
}

// CheckSharedAgentWebAPIKey verifies that a public Agent's DeepSeek API Key exists and can be decrypted.
func (s *Service) CheckSharedAgentWebAPIKey(ctx context.Context, actor, space, sourceSpace, agentID string) error {
	key, err := s.ResolveSharedAgentWebAPIKey(ctx, actor, space, sourceSpace, agentID)
	if err != nil {
		return err
	}
	clear(key)
	return nil
}

// ResolveSharedAgentWebAPIKey decrypts the DeepSeek API Key for a cross-space public Agent.
// Callers must clear the returned slice after use.
func (s *Service) ResolveSharedAgentWebAPIKey(ctx context.Context, actor, space, sourceSpace, agentID string) ([]byte, error) {
	if !validAgentID(agentID) || sourceSpace == "" {
		return nil, ErrInvalid
	}
	plain, _, err := s.OpenSharedEncryptedRecord(ctx, actor, space, sourceSpace, AgentOwnerID(agentID), ToolRecordName(run.WebTool))
	if err != nil {
		return nil, err
	}
	defer clear(plain)
	return decodeWebAPIKey(plain)
}

// RunWebCredentials resolves the DeepSeek API Key for a root run and its sub-agents,
// honoring cross-space public Agent ownership.
type RunWebCredentials struct {
	Identity    *Service
	RootRun     run.Snapshot
	RootAgentID string
}

func (c RunWebCredentials) ResolveWebAPIKey(ctx context.Context, s run.Snapshot) ([]byte, error) {
	if c.Identity == nil {
		return nil, ErrNotFound
	}
	agentID := c.RootAgentID
	if agentID == "" {
		agentID = c.RootRun.Definition.AgentID
	}
	if agentID == "" {
		agentID = s.Definition.AgentID
	}
	if c.RootRun.AgentSourceSpaceID != "" {
		if s.ActorID != c.RootRun.ActorID || s.SpaceID != c.RootRun.SpaceID {
			return nil, ErrForbidden
		}
		return c.Identity.ResolveSharedAgentWebAPIKey(ctx, s.ActorID, s.SpaceID, c.RootRun.AgentSourceSpaceID, agentID)
	}
	return c.Identity.ResolveAgentWebAPIKey(ctx, s.ActorID, s.SpaceID, agentID)
}

package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/domain/run"
)

func TestEncodeDecodeDecryptWatcherConfigHeaders(t *testing.T) {
	cipher, err := secrets.New(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	otherCipher, err := secrets.New(bytes.Repeat([]byte{0x99}, 32))
	if err != nil {
		t.Fatalf("secrets.New(other): %v", err)
	}

	spaceID := "sp00000000000001"
	watcherID := "w000000000000001"
	th := 8521312.71
	cfg := run.HTTPJSONWatcherConfig{
		Method: "GET",
		URL:    "https://fosun.afinn.cn/api/v1/portfolio/assets?sub_account_id=990000000187&currency=HKD",
		Headers: map[string]string{
			"Authorization": "Bearer super-secret-read-token-123",
			"X-Api-Key":     "key-xyz-999",
		},
		ExtractPath: "data.summary.ledgerBalance",
		Operator:    run.WatcherOpLT,
		Threshold:   &th,
	}

	// 1. Non-empty headers without cipher must fail (never fall back to plaintext).
	if _, err := encodeWatcherConfig(nil, spaceID, watcherID, cfg); !errors.Is(err, run.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable when cipher is nil, got %v", err)
	}

	// 2. Encode seals headers and stores only redacted placeholders in config_json.headers.
	raw, err := encodeWatcherConfig(cipher, spaceID, watcherID, cfg)
	if err != nil {
		t.Fatalf("encodeWatcherConfig: %v", err)
	}
	rawStr := string(raw)
	if strings.Contains(rawStr, "super-secret-read-token-123") || strings.Contains(rawStr, "key-xyz-999") {
		t.Fatalf("encoded config_json leaked plaintext header values: %s", rawStr)
	}

	// 3. Decode restores redacted HTTPJSONWatcherConfig + encrypted envelope.
	decodedCfg, keyID, ciphertext := decodeWatcherConfig(rawStr)
	if decodedCfg.Headers["Authorization"] != "***" || decodedCfg.Headers["X-Api-Key"] != "***" {
		t.Fatalf("expected redacted headers after decode, got %+v", decodedCfg.Headers)
	}
	if keyID == "" || len(ciphertext) == 0 {
		t.Fatalf("expected non-empty encrypted headers envelope, got keyID=%q len=%d", keyID, len(ciphertext))
	}
	// Public JSON marshaling of HTTPJSONWatcherConfig must never include encrypted_headers.
	pubJSON, _ := json.Marshal(decodedCfg)
	if strings.Contains(string(pubJSON), "encrypted_headers") || strings.Contains(string(pubJSON), "ciphertext") {
		t.Fatalf("public HTTPJSONWatcherConfig leaked encrypted envelope: %s", string(pubJSON))
	}

	// 4. Decrypt recovers exact plaintext headers with matching AAD (space + watcherID).
	plainHeaders, err := decryptWatcherHeaders(cipher, spaceID, watcherID, keyID, ciphertext)
	if err != nil {
		t.Fatalf("decryptWatcherHeaders: %v", err)
	}
	if plainHeaders["Authorization"] != "Bearer super-secret-read-token-123" || plainHeaders["X-Api-Key"] != "key-xyz-999" {
		t.Fatalf("unexpected decrypted headers: %+v", plainHeaders)
	}

	// 5. Wrong cipher, mismatched watcherID, or nil cipher fails with ErrWatcherAuthFailed.
	if _, err := decryptWatcherHeaders(otherCipher, spaceID, watcherID, keyID, ciphertext); !errors.Is(err, run.ErrWatcherAuthFailed) {
		t.Fatalf("expected ErrWatcherAuthFailed with wrong cipher, got %v", err)
	}
	if _, err := decryptWatcherHeaders(cipher, spaceID, "w000000000000999", keyID, ciphertext); !errors.Is(err, run.ErrWatcherAuthFailed) {
		t.Fatalf("expected ErrWatcherAuthFailed with mismatched watcherID AAD, got %v", err)
	}
	if _, err := decryptWatcherHeaders(nil, spaceID, watcherID, keyID, ciphertext); !errors.Is(err, run.ErrWatcherAuthFailed) {
		t.Fatalf("expected ErrWatcherAuthFailed with nil cipher, got %v", err)
	}

	// 6. Empty headers require no cipher and emit no encrypted_headers envelope.
	noHdrCfg := cfg
	noHdrCfg.Headers = nil
	rawNoHdr, err := encodeWatcherConfig(nil, spaceID, watcherID, noHdrCfg)
	if err != nil {
		t.Fatalf("encodeWatcherConfig without headers: %v", err)
	}
	if strings.Contains(string(rawNoHdr), "encrypted_headers") {
		t.Fatalf("unexpected encrypted_headers when headers are empty: %s", string(rawNoHdr))
	}
	_, k2, ct2 := decodeWatcherConfig(string(rawNoHdr))
	if k2 != "" || len(ct2) != 0 {
		t.Fatalf("expected empty envelope for headerless watcher, got key=%q len=%d", k2, len(ct2))
	}
}

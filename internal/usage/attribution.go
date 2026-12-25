package usage

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

const (
	AttributionHeader = "X-HomeClaw-Usage-Attribution"
	attributionPrefix = "v1"
	attributionAAD    = "homeclaw-weknora-usage-attribution-v1"
	maxTicketBytes    = 16 << 10
)

// WithAttribution attaches an already verified ticket to a request or worker
// context. Callers must not use this to accept an unsigned browser identity.
func WithAttribution(ctx context.Context, attribution *Attribution) context.Context {
	if attribution == nil {
		return ctx
	}
	copy := *attribution
	return context.WithValue(ctx, types.UsageAttributionContextKey, &copy)
}

func AttributionFromContext(ctx context.Context) *Attribution {
	attribution, _ := ctx.Value(types.UsageAttributionContextKey).(*Attribution)
	if attribution == nil {
		return nil
	}
	copy := *attribution
	return &copy
}

func attributionKey(secret string) []byte {
	digest := sha256.Sum256([]byte(secret))
	return digest[:]
}

// SealAttribution is shared with contract tests and local integration tools.
// HomeClaw implements the same AES-256-GCM envelope: v1.<nonce>.<ciphertext|
// tag>, all base64url without padding. Only the sealed ticket crosses HTTP.
func SealAttribution(attribution *Attribution, secret string) (string, error) {
	if attribution == nil {
		return "", errors.New("attribution is required")
	}
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("attribution secret is required")
	}
	if err := validateAttributionFields(attribution); err != nil {
		return "", err
	}
	plaintext, err := json.Marshal(attribution)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(attributionKey(secret))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ciphertext := gcm.Seal(nil, nonce, plaintext, []byte(attributionAAD))
	return attributionPrefix + "." + base64.RawURLEncoding.EncodeToString(nonce) + "." +
		base64.RawURLEncoding.EncodeToString(ciphertext), nil
}

func VerifyAttribution(ticket, secret string, tenantID uint64, now time.Time) (*Attribution, error) {
	if len(ticket) == 0 || len(ticket) > maxTicketBytes || strings.TrimSpace(secret) == "" {
		return nil, errors.New("invalid attribution envelope")
	}
	parts := strings.Split(ticket, ".")
	if len(parts) != 3 || parts[0] != attributionPrefix {
		return nil, errors.New("unsupported attribution envelope")
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid attribution nonce")
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("invalid attribution ciphertext")
	}
	block, err := aes.NewCipher(attributionKey(secret))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, errors.New("invalid attribution nonce size")
	}
	plaintext, err := gcm.Open(nil, nonce, ciphertext, []byte(attributionAAD))
	if err != nil {
		return nil, errors.New("attribution authentication failed")
	}
	var attribution Attribution
	if err := json.Unmarshal(plaintext, &attribution); err != nil {
		return nil, errors.New("invalid attribution payload")
	}
	if err := validateAttribution(&attribution, tenantID, now.UTC()); err != nil {
		return nil, err
	}
	return &attribution, nil
}

func validateAttribution(a *Attribution, tenantID uint64, now time.Time) error {
	if tenantID == 0 || a == nil || a.TenantID != tenantID {
		return errors.New("attribution tenant does not match the authenticated tenant")
	}
	if a.IssuedAt.IsZero() || a.ExpiresAt.IsZero() || now.Before(a.IssuedAt.Add(-5*time.Minute)) ||
		now.After(a.ExpiresAt) || a.ExpiresAt.Sub(a.IssuedAt) > 31*24*time.Hour {
		return errors.New("attribution is expired or not yet valid")
	}
	return validateAttributionFields(a)
}

func validateAttributionFields(a *Attribution) error {
	if a == nil || a.TenantID == 0 || a.TicketID == "" || a.OrganizationID == "" || a.OperationID == "" || a.OperationType == "" {
		return errors.New("attribution identity is incomplete")
	}
	fields := []struct {
		name  string
		value string
		max   int
	}{
		{"ticket_id", a.TicketID, 255},
		{"organization_id", a.OrganizationID, 255},
		{"account_id", a.AccountID, 255},
		{"operation_id", a.OperationID, 255},
		{"operation_type", a.OperationType, 96},
		{"run_id", a.RunID, 255},
		{"agent_id", a.AgentID, 255},
		{"knowledge_base_id", a.KnowledgeBaseID, 255},
		{"document_id", a.DocumentID, 255},
	}
	for _, field := range fields {
		if len(field.value) > field.max || strings.ContainsAny(field.value, "\r\n\x00") {
			return fmt.Errorf("invalid attribution field %s", field.name)
		}
	}
	return nil
}

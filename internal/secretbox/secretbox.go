package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// Box encrypts tenant secrets using AES-256-GCM. The installation key must be
// backed up separately from the database; losing it makes stored secrets
// unrecoverable.
type Box struct {
	aead cipher.AEAD
}

func New(encodedKey string) (*Box, error) {
	raw, err := base64.RawStdEncoding.DecodeString(encodedKey)
	if err != nil {
		return nil, fmt.Errorf("decode SECRET_ENCRYPTION_KEY: %w", err)
	}
	if len(raw) != 32 {
		return nil, errors.New("SECRET_ENCRYPTION_KEY must be 32 bytes encoded as unpadded base64")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

func Development() (*Box, error) {
	sum := sha256.Sum256([]byte("agent-platform-development-secret-key"))
	return New(base64.RawStdEncoding.EncodeToString(sum[:]))
}

func (b *Box) Encrypt(plaintext []byte, context string) ([]byte, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return append(nonce, b.aead.Seal(nil, nonce, plaintext, []byte(context))...), nil
}

func (b *Box) Decrypt(ciphertext []byte, context string) ([]byte, error) {
	if len(ciphertext) < b.aead.NonceSize() {
		return nil, errors.New("invalid encrypted secret")
	}
	nonce, value := ciphertext[:b.aead.NonceSize()], ciphertext[b.aead.NonceSize():]
	plaintext, err := b.aead.Open(nil, nonce, value, []byte(context))
	if err != nil {
		return nil, errors.New("secret authentication failed")
	}
	return plaintext, nil
}

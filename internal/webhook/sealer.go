package webhook

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
)

const (
	// KeyBytes is the size of the key the secrets are sealed under: the one
	// of AES-256.
	KeyBytes = 32

	// sealedVersion is the first byte of a sealed secret and names how the
	// rest was made, so that a secret sealed one way is still told apart
	// when there is another.
	sealedVersion = 1
	// sealedBytes is the size of a sealed secret: the version, the 12 bytes
	// of the nonce, the secret and the 16 bytes that authenticate it.
	sealedBytes = 1 + 12 + secretBytes + 16
	// sealedFor names what is sealed. It is authenticated with every
	// secret, so that one sealed for a source opens as nothing else that
	// is ever sealed under the same key.
	sealedFor = "webhook_sources"
)

var (
	// ErrKeyLength means that the key given to seal with is not 32 bytes.
	ErrKeyLength = errors.New("the key that seals the secrets is 32 bytes")
	// ErrKeyText means that a key is not written as an installation gives
	// it.
	ErrKeyText = errors.New("the key that seals the secrets is 32 bytes written in standard base64, which is 44 characters")
	// ErrSealed means that a sealed secret does not open: it was sealed
	// under another key or for another owner, or it is not what was
	// sealed.
	ErrSealed = errors.New("the sealed secret does not open")
)

// ParseKey reads the key that seals the secrets as an installation gives
// it: 32 bytes in standard base64, with its padding. The error says the
// form and never what was given, because a key that is almost right is a
// secret too.
func ParseKey(written string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(written)
	if err != nil || len(key) != KeyBytes {
		return nil, ErrKeyText
	}
	return key, nil
}

// A Sealer seals the secrets of the senders for the database and opens what
// it sealed (PLAN.md section 6). The key is held by the processes and never
// by the database, so that whoever reads a table or a copy of it does not
// read a secret.
//
// A secret is sealed with AES-256-GCM and a nonce of 96 random bits. The
// chance that two nonces under one key are the same stays negligible up to
// 2^32 secrets, which is far from what an installation seals.
type Sealer struct {
	aead cipher.AEAD
}

// NewSealer returns a sealer under a key, which is 32 bytes.
func NewSealer(key []byte) (*Sealer, error) {
	// AES takes keys of three sizes. Only the longest is one here.
	if len(key) != KeyBytes {
		return nil, ErrKeyLength
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("prepare the key that seals the secrets: %w", err)
	}
	// The nonce is drawn by the standard library, which puts it in front of
	// what it seals and reads it from there to open.
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, fmt.Errorf("prepare the key that seals the secrets: %w", err)
	}
	return &Sealer{aead: aead}, nil
}

// seal returns a secret as it is stored in the row of its owner.
func (s *Sealer) seal(secret Secret, owner [16]byte) []byte {
	sealed := make([]byte, 1, sealedBytes)
	sealed[0] = sealedVersion
	return s.aead.Seal(sealed, nil, secret.key[:], bound(owner)) //nolint:gosec // No nonce is given because this AEAD draws its own, at random, for each secret.
}

// open returns the secret that was sealed for an owner, or ErrSealed.
func (s *Sealer) open(sealed []byte, owner [16]byte) (Secret, error) {
	if len(sealed) != sealedBytes || sealed[0] != sealedVersion {
		return Secret{}, ErrSealed
	}
	// What opens is as long as a secret: the length was checked above.
	opened, err := s.aead.Open(nil, nil, sealed[1:], bound(owner))
	if err != nil {
		return Secret{}, ErrSealed
	}
	return Secret{key: [secretBytes]byte(opened)}, nil
}

// bound returns what a sealed secret is authenticated with and does not
// hold: the version it was sealed with, what it is the secret of and the
// identifier of the row it belongs to. A sealed secret that is moved to
// another row, or read as another version, does not open.
func bound(owner [16]byte) []byte {
	data := make([]byte, 0, 1+len(sealedFor)+len(owner))
	data = append(data, sealedVersion)
	data = append(data, sealedFor...)
	return append(data, owner[:]...)
}

// Package webhook holds what a message of Standard Webhooks is on the wire:
// its three headers, its signature and the secret that signs it (ADR 0013).
// The signature is written here against the specification, on the standard
// library, and the tests check it against the official library (ADR 0021).
package webhook

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

const (
	// secretPrefix opens the text of a secret, as the specification asks,
	// so that a person and a secret scanner recognise one.
	secretPrefix = "whsec_"
	// secretBytes is the size of a secret: 256 bits, inside the 24 to 64
	// bytes that the specification allows.
	secretBytes = 32
	// redacted is what a secret prints as.
	redacted = secretPrefix + "[redacted]"
)

// ErrRandomSource means that the source of randomness gave no secret.
var ErrRandomSource = errors.New("the random source failed")

// A Secret is the key that the messages of one sender are signed with. Its
// bytes are not exported and it prints as a placeholder, so that a secret
// handed to a log or to an error by mistake does not end up there: its text
// leaves the package through Text alone, which is called where a secret is
// shown.
type Secret struct {
	key [secretBytes]byte
}

// NewSecret returns a secret read from random.
func NewSecret(random io.Reader) (Secret, error) {
	var secret Secret
	if _, err := io.ReadFull(random, secret.key[:]); err != nil {
		return Secret{}, fmt.Errorf("%w: %w", ErrRandomSource, err)
	}
	return secret, nil
}

// Text returns the secret as its holder is given it: the prefix and the
// bytes in base64, which is the form the libraries of the specification
// take.
func (s Secret) Text() string {
	return secretPrefix + base64.StdEncoding.EncodeToString(s.key[:])
}

// String returns a placeholder and never the secret.
func (s Secret) String() string { return redacted }

// GoString returns the same placeholder: the verb that prints a value as Go
// source would otherwise print the bytes.
func (s Secret) GoString() string { return redacted }

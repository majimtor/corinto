package webhook

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"
)

// drawn returns n bytes of the random source of the system: the keys, the
// secrets and the owners of these tests are made when they run and are
// stated nowhere.
func drawn(t *testing.T, n int) []byte {
	t.Helper()
	random := make([]byte, n)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	return random
}

// sealerUnder returns a sealer under a key, and stops the test without one.
func sealerUnder(t *testing.T, key []byte) *Sealer {
	t.Helper()
	sealer, err := NewSealer(key)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return sealer
}

// drawnSecret returns a secret and the owner it is sealed for.
func drawnSecret(t *testing.T) (Secret, [16]byte) {
	t.Helper()
	secret, err := NewSecret(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return secret, [16]byte(drawn(t, 16))
}

func TestASealedSecretOpensToTheSecretItWas(t *testing.T) {
	sealer := sealerUnder(t, drawn(t, KeyBytes))
	for range 100 {
		secret, owner := drawnSecret(t)
		sealed := sealer.seal(secret, owner)
		// What the schema asks of the column: 61 bytes that begin with
		// the version.
		if len(sealed) != 61 || sealed[0] != 1 {
			t.Fatalf("a sealed secret is %d bytes and begins with %d, want 61 and 1", len(sealed), sealed[0])
		}
		opened, err := sealer.open(sealed, owner)
		if err != nil {
			t.Fatalf("a secret that was just sealed does not open: %v", err)
		}
		if opened != secret {
			t.Fatal("a sealed secret opened to another secret")
		}
	}
}

func TestASecretIsSealedDifferentlyEveryTime(t *testing.T) {
	sealer := sealerUnder(t, drawn(t, KeyBytes))
	secret, owner := drawnSecret(t)
	seen, nonces := map[string]bool{}, map[string]bool{}
	for range 64 {
		sealed := sealer.seal(secret, owner)
		seen[string(sealed)], nonces[string(sealed[1:13])] = true, true
		// A whole secret, or the half of one, in what is stored would be
		// a secret that was not sealed.
		if bytes.Contains(sealed, secret.key[:16]) || bytes.Contains(sealed, secret.key[16:]) {
			t.Fatal("a sealed secret holds bytes of its secret as they are")
		}
	}
	if len(seen) != 64 || len(nonces) != 64 {
		t.Errorf("one secret sealed 64 times gave %d different values with %d different nonces, want 64 of each", len(seen), len(nonces))
	}
}

func TestASealedSecretOpensOnlyForItsOwner(t *testing.T) {
	sealer := sealerUnder(t, drawn(t, KeyBytes))
	secret, owner := drawnSecret(t)
	sealed := sealer.seal(secret, owner)
	// Every owner that differs from its own in one bit.
	for bit := range 8 * len(owner) {
		another := owner
		another[bit/8] ^= 1 << (bit % 8)
		if _, err := sealer.open(sealed, another); !errors.Is(err, ErrSealed) {
			t.Errorf("for an owner that differs in bit %d: got %v, want ErrSealed", bit, err)
		}
	}
}

func TestASealedSecretOpensOnlyUnderItsKey(t *testing.T) {
	key := drawn(t, KeyBytes)
	secret, owner := drawnSecret(t)
	sealed := sealerUnder(t, key).seal(secret, owner)
	// Every key that differs from its own in one bit.
	for bit := range 8 * len(key) {
		another := bytes.Clone(key)
		another[bit/8] ^= 1 << (bit % 8)
		if _, err := sealerUnder(t, another).open(sealed, owner); !errors.Is(err, ErrSealed) {
			t.Errorf("under a key that differs in bit %d: got %v, want ErrSealed", bit, err)
		}
	}
}

func TestASealedSecretThatWasChangedDoesNotOpen(t *testing.T) {
	sealer := sealerUnder(t, drawn(t, KeyBytes))
	secret, owner := drawnSecret(t)
	sealed := sealer.seal(secret, owner)
	// Every bit of it, one at a time: the version, the nonce, the secret
	// and what authenticates them.
	for bit := range 8 * len(sealed) {
		changed := bytes.Clone(sealed)
		changed[bit/8] ^= 1 << (bit % 8)
		if _, err := sealer.open(changed, owner); !errors.Is(err, ErrSealed) {
			t.Errorf("with bit %d changed: got %v, want ErrSealed", bit, err)
		}
	}
	for name, changed := range map[string][]byte{
		"nothing":                   nil,
		"the version alone":         sealed[:1],
		"without its last byte":     sealed[:len(sealed)-1],
		"without its version":       sealed[1:],
		"with a byte after it":      append(bytes.Clone(sealed), 0),
		"with a version before it":  append([]byte{sealedVersion}, sealed...),
		"with the version of later": append([]byte{sealedVersion + 1}, sealed[1:]...),
	} {
		if _, err := sealer.open(changed, owner); !errors.Is(err, ErrSealed) {
			t.Errorf("%s: got %v, want ErrSealed", name, err)
		}
	}
}

// boundTo is what a sealed secret is authenticated with, written here apart
// from the code: the version, what is sealed and the identifier of its row.
func boundTo(owner [16]byte) []byte {
	return append([]byte("\x01webhook_sources"), owner[:]...)
}

// plainGCM returns the AES-GCM of the standard library under a key, which
// takes its nonce from whoever calls it.
func plainGCM(t *testing.T, key []byte) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return gcm
}

// What the sealer writes is read here with the plain AES-GCM of the
// standard library, the nonce and the bound data given by hand: the layout
// is the one the migration states, and nothing but the sealer is needed to
// open a secret with the key.
func TestWhatIsSealedIsAES256GCMWithTheNonceInFrontAndTheOwnerBound(t *testing.T) {
	key := drawn(t, KeyBytes)
	secret, owner := drawnSecret(t)
	sealed := sealerUnder(t, key).seal(secret, owner)

	gcm := plainGCM(t, key)
	opened, err := gcm.Open(nil, sealed[1:13], sealed[13:], boundTo(owner))
	if err != nil {
		t.Fatalf("AES-256-GCM does not open what was sealed: %v", err)
	}
	if !bytes.Equal(opened, secret.key[:]) {
		t.Error("AES-256-GCM opens what was sealed to another secret")
	}
	// And the other way: what plain AES-GCM seals with that layout opens.
	nonce := drawn(t, 12)
	elsewhere := append([]byte{1}, nonce...)
	elsewhere = gcm.Seal(elsewhere, nonce, secret.key[:], boundTo(owner))
	if opened, err := sealerUnder(t, key).open(elsewhere, owner); err != nil || opened != secret {
		t.Errorf("what AES-256-GCM sealed with the layout of a sealed secret: %v", err)
	}
}

// Something sealed under the key and for the owner that is not as long as
// a secret is not one: nothing is cut or filled to the size of a secret.
func TestOnlyWhatIsAsLongAsASecretOpens(t *testing.T) {
	key := drawn(t, KeyBytes)
	_, owner := drawnSecret(t)
	gcm, sealer := plainGCM(t, key), sealerUnder(t, key)
	for _, length := range []int{0, 16, 31, 33, 64} {
		nonce := drawn(t, 12)
		sealed := gcm.Seal(append([]byte{1}, nonce...), nonce, drawn(t, length), boundTo(owner))
		if _, err := sealer.open(sealed, owner); !errors.Is(err, ErrSealed) {
			t.Errorf("%d bytes sealed as a secret is: got %v, want ErrSealed", length, err)
		}
	}
}

// A sealed secret computed apart from this code, with two other
// implementations of AES-GCM that agree. The key is the bytes 0 to 31 and
// the secret the bytes 255 down to 224, both built here: nothing that is
// stated is a key or a secret in use. A change in how a secret is sealed
// that kept this code in agreement with itself would stop opening it, as it
// would stop opening every secret an installation holds.
func TestASecretSealedElsewhereOpensHere(t *testing.T) {
	key := make([]byte, KeyBytes)
	var secret Secret
	for i := range key {
		key[i] = byte(i)
		secret.key[i] = byte(255 - i)
	}
	owner, err := hex.DecodeString("0193a1b200007000800000000000002a")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := hex.DecodeString("01" + "6465666768696a6b6c6d6e6f" +
		"b7e5239a8213af66c994aa1c29979b0dad2cebe660861a9a403749ac184144a8" +
		"61cc69c68403ca516160bbe9024db2bc")
	if err != nil {
		t.Fatal(err)
	}
	opened, err := sealerUnder(t, key).open(sealed, [16]byte(owner))
	if err != nil {
		t.Fatalf("the secret sealed elsewhere does not open: %v", err)
	}
	if opened != secret {
		t.Error("the secret sealed elsewhere opened to another secret")
	}
}

func TestTheKeyThatSealsIsThirtyTwoBytes(t *testing.T) {
	// 16 and 24 bytes are keys of AES too, and are not keys here.
	for _, length := range []int{0, 1, 16, 24, 31, 33, 64} {
		if sealer, err := NewSealer(make([]byte, length)); !errors.Is(err, ErrKeyLength) || sealer != nil {
			t.Errorf("a key of %d bytes: got %v, want ErrKeyLength", length, err)
		}
	}
	if _, err := NewSealer(drawn(t, 32)); err != nil {
		t.Errorf("a key of 32 bytes: %v", err)
	}
}

// An installation writes its key as 32 bytes in standard base64, with its
// padding. Anything else is not a key, and one error says so for all of
// it: an error that told what is wrong with a key would tell of the key.
func TestAKeyIsReadAsThirtyTwoBytesInStandardBase64(t *testing.T) {
	key := drawn(t, KeyBytes)
	written := base64.StdEncoding.EncodeToString(key)
	read, err := ParseKey(written)
	if err != nil || !bytes.Equal(read, key) {
		t.Fatalf("a key of 32 bytes in base64 is not read as its bytes: err = %v", err)
	}
	// Under the key that was read, what the key itself sealed opens.
	secret, owner := drawnSecret(t)
	if opened, err := sealerUnder(t, read).open(sealerUnder(t, key).seal(secret, owner), owner); err != nil || opened != secret {
		t.Errorf("the key that was read does not open what the key sealed: %v", err)
	}

	// Bytes that the base64 of URLs writes with characters of its own.
	high := bytes.Repeat([]byte{0xff}, KeyBytes)
	if _, err := ParseKey(base64.StdEncoding.EncodeToString(high)); err != nil {
		t.Fatalf("32 bytes of ones in standard base64: err = %v", err)
	}
	for name, given := range map[string]string{
		"nothing":                        "",
		"text that is not base64":        "the key of the installation",
		"16 bytes":                       base64.StdEncoding.EncodeToString(drawn(t, 16)),
		"31 bytes":                       base64.StdEncoding.EncodeToString(drawn(t, 31)),
		"33 bytes":                       base64.StdEncoding.EncodeToString(drawn(t, 33)),
		"twice 32 bytes":                 base64.StdEncoding.EncodeToString(drawn(t, 64)),
		"32 bytes in hexadecimal":        hex.EncodeToString(key),
		"32 bytes without the padding":   base64.RawStdEncoding.EncodeToString(key),
		"32 bytes in the base64 of URLs": base64.URLEncoding.EncodeToString(high),
		"a key and a character more":     written + "A",
		"a key after a space":            " " + written,
	} {
		if read, err := ParseKey(given); !errors.Is(err, ErrKeyText) || read != nil {
			t.Errorf("%s: got %v, want ErrKeyText and no key", name, err)
		}
	}
}

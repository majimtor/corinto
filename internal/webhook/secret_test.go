package webhook_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/majimtor/corinto/internal/webhook"
)

// counting is a source of randomness that counts from zero. A secret read
// from a new one is the bytes 0 to 31: a key that the tests can state and
// that nobody would take for a secret.
type counting struct{ next byte }

func (c *counting) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = c.next
		c.next++
	}
	return len(p), nil
}

// failing is a source of randomness that cannot be read.
type failing struct{}

var errNoEntropy = errors.New("no entropy")

func (failing) Read([]byte) (int, error) { return 0, errNoEntropy }

// newSecret returns a secret read from random, and stops the test without
// one.
func newSecret(t testing.TB, random io.Reader) webhook.Secret {
	t.Helper()
	secret, err := webhook.NewSecret(random)
	if err != nil {
		t.Fatalf("NewSecret: %v", err)
	}
	return secret
}

// bytesOf returns the bytes of a secret, read back from its text as a
// library of the specification reads them.
func bytesOf(t testing.TB, secret webhook.Secret) []byte {
	t.Helper()
	encoded, found := strings.CutPrefix(secret.Text(), "whsec_")
	if !found {
		t.Fatalf("the text of a secret does not begin with the prefix of the specification")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("the text of a secret is not base64 after its prefix: %v", err)
	}
	return raw
}

func TestASecretIsThirtyTwoBytesOfItsSourceUnderThePrefix(t *testing.T) {
	// One byte at a time: a secret made with whatever the first read gave
	// would be one byte and thirty-one zeros.
	raw := bytesOf(t, newSecret(t, iotest.OneByteReader(&counting{})))
	if len(raw) != 32 {
		t.Fatalf("a secret has %d bytes, want 32", len(raw))
	}
	for i, b := range raw {
		if b != byte(i) {
			t.Fatalf("byte %d of the secret is %d: it is not the one the source gave", i, b)
		}
	}
}

func TestTwoSecretsOfARealSourceDiffer(t *testing.T) {
	if first, second := newSecret(t, rand.Reader), newSecret(t, rand.Reader); first.Text() == second.Text() {
		t.Fatal("two secrets read from the random source of the system are the same")
	}
}

func TestNoSecretIsMadeWithoutRandomness(t *testing.T) {
	if _, err := webhook.NewSecret(failing{}); !errors.Is(err, webhook.ErrRandomSource) || !errors.Is(err, errNoEntropy) {
		t.Errorf("a source that fails gave %v, want ErrRandomSource around its own error", err)
	}
	if _, err := webhook.NewSecret(bytes.NewReader(make([]byte, 31))); !errors.Is(err, webhook.ErrRandomSource) {
		t.Errorf("a source that ends one byte short gave %v, want ErrRandomSource", err)
	}
}

func TestASecretPrintsAsAPlaceholder(t *testing.T) {
	secret := newSecret(t, rand.Reader)
	raw := bytesOf(t, secret)
	// The forms its bytes could take in a line of text: in base64, in
	// hexadecimal, as a list of numbers and as Go writes a list of bytes.
	numbers := make([]string, len(raw))
	for i, b := range raw {
		numbers[i] = strconv.Itoa(int(b))
	}
	source := fmt.Sprintf("%#v", raw)
	forms := []string{
		base64.StdEncoding.EncodeToString(raw),
		hex.EncodeToString(raw),
		strings.Join(numbers, " "),
		source[strings.IndexByte(source, '{')+1 : len(source)-1],
	}

	var text, structured bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info("a source was created", "secret", secret)
	slog.New(slog.NewJSONHandler(&structured, nil)).Info("a source was created", "secret", secret)
	printed := map[string]string{
		"a pointer":            fmt.Sprint(&secret),
		"a field":              fmt.Sprintf("%+v", struct{ Secret webhook.Secret }{secret}),
		"an error":             fmt.Errorf("create the source with %v: %w", secret, errNoEntropy).Error(),
		"a line of a text log": text.String(),
		"a line of a JSON log": structured.String(),
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		printed[verb] = fmt.Sprintf(verb, secret)
	}
	for how, out := range printed {
		for _, form := range forms {
			if strings.Contains(out, form) {
				t.Errorf("printed as %s, a secret shows its bytes: %s", how, out)
			}
		}
	}
	if out := fmt.Sprint(secret); out != "whsec_[redacted]" {
		t.Errorf("a secret prints as %q, want the placeholder", out)
	}
}

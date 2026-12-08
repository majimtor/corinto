package webhook_test

import (
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"github.com/majimtor/corinto/internal/webhook"
)

// The official library of the specification is the arbiter of these tests
// and no part of what ships (ADR 0021): what is signed here it has to
// verify, what it signs has to be verified here, and nothing it refuses may
// be accepted here.

// arbiter returns the official library holding a secret, which it is given
// as text, the way a sender is.
func arbiter(t testing.TB, secret webhook.Secret) *standardwebhooks.Webhook {
	t.Helper()
	official, err := standardwebhooks.NewWebhook(secret.Text())
	if err != nil {
		t.Fatalf("the official library does not take the text of a secret: %v", err)
	}
	return official
}

// generated returns a generator of messages that gives the same ones on
// every run, so that a failure can be seen again.
func generated() (*rand.ChaCha8, *rand.Rand) {
	stream := rand.NewChaCha8([32]byte{'s', 'i', 'g', 'n', 'a', 't', 'u', 'r', 'e'})
	return stream, rand.New(stream) //nolint:gosec // Messages anyone can make again, on purpose: nothing here is a secret in use.
}

// identifierCharacters returns every character an identifier may hold:
// the visible ones of ASCII but the full stop.
func identifierCharacters() string {
	var characters strings.Builder
	for c := byte('!'); c <= '~'; c++ {
		if c != '.' {
			characters.WriteByte(c)
		}
	}
	return characters.String()
}

// identifierFrom returns an identifier of 1 to 64 characters, any that an
// identifier may hold.
func identifierFrom(random *rand.Rand) string {
	characters := identifierCharacters()
	id := make([]byte, 1+random.IntN(64))
	for i := range id {
		id[i] = characters[random.IntN(len(characters))]
	}
	return string(id)
}

// bodyFrom returns a body of up to 512 bytes, any bytes at all: a
// signature is over bytes, whatever they spell.
func bodyFrom(stream *rand.ChaCha8, random *rand.Rand) []byte {
	body := make([]byte, random.IntN(513))
	// The stream never fails to give what it is asked for.
	_, _ = stream.Read(body)
	return body
}

func TestTheOfficialLibraryAndThisCodeSignAndVerifyTheSame(t *testing.T) {
	stream, random := generated()
	for range 500 {
		secret := newSecret(t, stream)
		official := arbiter(t, secret)
		id, body := identifierFrom(random), bodyFrom(stream, random)
		// Any second of the next thirty thousand years or so.
		sent := time.Unix(random.Int64N(1<<40), 0)

		here := webhook.Sign(secret, id, sent, body)
		there, err := official.Sign(id, sent, body)
		if err != nil {
			t.Fatalf("the official library does not sign the message %q: %v", id, err)
		}
		if here != there {
			t.Fatalf("the message %q sent at %d is signed %s here and %s by the official library", id, sent.Unix(), here, there)
		}
		headers := headersOf(id, timestampOf(sent), here)
		if err := official.VerifyIgnoringTimestamp(body, headers); err != nil {
			t.Fatalf("the official library refuses the message %q signed here: %v", id, err)
		}
		if err := verify(headersOf(id, timestampOf(sent), there), body, sent, secret); err != nil {
			t.Fatalf("the message %q signed by the official library is refused here: %v", id, err)
		}
		// One byte of the body changed, and both refuse it.
		altered := append([]byte{}, body...)
		altered = append(altered, 0)
		if official.VerifyIgnoringTimestamp(altered, headers) == nil {
			t.Fatalf("the official library accepts the message %q with a byte more", id)
		}
		if err := verify(headers, altered, sent, secret); !errors.Is(err, webhook.ErrSignature) {
			t.Fatalf("the message %q with a byte more gave %v here, want ErrSignature", id, err)
		}
	}
}

func TestTheOfficialLibraryVerifiesAgainstItsOwnClockWhatIsSignedHere(t *testing.T) {
	// Its whole verification, the timestamp included, which it checks
	// against the clock of the system: the messages are sent within four
	// minutes of now, either way.
	stream, random := generated()
	for range 50 {
		secret := newSecret(t, stream)
		id, body := identifierFrom(random), bodyFrom(stream, random)
		sent := time.Now().Add(time.Duration(random.IntN(481)-240) * time.Second)
		headers := headersOf(id, timestampOf(sent), webhook.Sign(secret, id, sent, body))
		if err := arbiter(t, secret).Verify(body, headers); err != nil {
			t.Fatalf("the official library refuses the message %q signed here: %v", id, err)
		}
		if err := verify(headers, body, time.Now(), secret); err != nil {
			t.Fatalf("the message %q signed here is refused here: %v", id, err)
		}
	}
}

// FuzzVerify gives the two verifiers the same message and compares what
// they say. The message carries its real signature, when its timestamp is a
// number, between two texts that the fuzzer chooses, so that what is
// searched is around a signature that is valid and not only among the ones
// that are not.
//
// Two things must hold. Nothing that the official library refuses is
// accepted here. And what it accepts is accepted here too, unless it is
// refused for the form of its headers, where this code asks for more: one
// value of each header, an identifier without a full stop, a timestamp of
// digits alone.
func FuzzVerify(f *testing.F) {
	secret := newSecret(f, &counting{})
	official := arbiter(f, secret)

	f.Add("msg_2c7f9d", "1796724000", []byte(`{"type":"conversion.reported.v1"}`), "", "")
	f.Add("msg_2c7f9d", "1796724000", []byte{}, "v2a,"+strings.Repeat("A", 86)+"== ", " v1,"+strings.Repeat("A", 44))
	f.Add("msg_2c7f9d", "1796724000", []byte("a"), "v1,", "=")
	f.Add("msg_2c7f9d", "1796724000", []byte("a"), " ", "\n")
	f.Add("msg.2c7f9d", "1796724000", []byte("a"), "", "")
	f.Add("msg 2c7f9d", "1796724000", []byte("a"), "", "")
	f.Add("msg_2c7f9d", "+1796724000", []byte("a"), "", "")
	f.Add("msg_2c7f9d", "0001796724000", []byte("a"), "", "")
	f.Add("msg_2c7f9d", "-1", []byte("a"), "", "")
	f.Add("msg_2c7f9d", "99999999999999999999", []byte("a"), "", "v1,"+strings.Repeat("A", 43)+"=")
	f.Add("msg_2c7f9d", "soon", []byte("a"), "v1,AAAA", "")
	f.Add("", "", []byte(nil), "", "")

	f.Fuzz(func(t *testing.T, id, timestamp string, body []byte, before, after string) {
		signatures := before + after
		seconds, err := strconv.ParseInt(timestamp, 10, 64)
		if err == nil {
			signatures = before + webhook.Sign(secret, id, time.Unix(seconds, 0), body) + after
		}
		headers := http.Header{}
		headers.Set(webhook.HeaderID, id)
		headers.Set(webhook.HeaderTimestamp, timestamp)
		headers.Set(webhook.HeaderSignature, signatures)

		// The clock is at the timestamp of the message, so that the form
		// of the headers and the signature decide alone.
		here := verify(headers, body, time.Unix(seconds, 0), secret)
		there := official.VerifyIgnoringTimestamp(body, headers)
		switch {
		case here == nil && there != nil:
			t.Fatalf("accepted here and refused by the official library: %v", there)
		case here != nil && there == nil && !errors.Is(here, webhook.ErrHeaders):
			t.Fatalf("accepted by the official library and refused here for something other than the form of its headers: %v", here)
		}
	})
}

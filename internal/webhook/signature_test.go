package webhook_test

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/majimtor/corinto/internal/webhook"
)

// The message the tests sign: an identifier, the moment it is sent and a
// body. The moment has a fraction of a second, which a timestamp does not
// carry.
const messageID = "msg_2c7f9d"

var (
	messageSent = time.Unix(1796724000, 900_000_000)
	messageBody = []byte(`{"type":"conversion.reported.v1"}`)
)

// headersOf returns the three headers of a message with the signatures
// given, one space between them.
func headersOf(id, timestamp string, signatures ...string) http.Header {
	headers := http.Header{}
	headers.Set(webhook.HeaderID, id)
	headers.Set(webhook.HeaderTimestamp, timestamp)
	headers.Set(webhook.HeaderSignature, strings.Join(signatures, " "))
	return headers
}

// timestampOf returns a moment as the header of a message carries it.
func timestampOf(moment time.Time) string {
	return strconv.FormatInt(moment.Unix(), 10)
}

// verify reads the headers and verifies the message, as a receiver does.
func verify(headers http.Header, body []byte, now time.Time, secrets ...webhook.Secret) error {
	envelope, err := webhook.ParseHeaders(headers)
	if err != nil {
		return err
	}
	return envelope.Verify(body, secrets, now)
}

func TestAKnownMessageHasTheSignatureComputedElsewhere(t *testing.T) {
	// The bytes 0 to 31 as the secret. The signature below was computed on
	// 2026-12-08 with none of this code, twice: with
	//
	//	printf '%s' "$id.$timestamp.$body" |
	//	  openssl dgst -sha256 -mac HMAC -macopt hexkey:000102...1e1f -binary | base64
	//
	// and with the hmac module of Python.
	secret := newSecret(t, &counting{})
	const (
		id        = "msg_known_answer"
		timestamp = "1796724000"
		body      = `{"type":"conversion.reported.v1","timestamp":"2026-12-08T10:00:00Z","data":{"link_id":"0193a1b2-0000-7000-8000-000000000001","kind":"signup","occurred_at":"2026-12-08T09:58:41Z","count":1}}`
		computed  = "v1,L97JcLb45VXZ8W4K+0K948ceN1d5w2OuK0zisvEnl4c="
	)
	sent := time.Unix(1796724000, 0)
	if got := webhook.Sign(secret, id, sent, []byte(body)); got != computed {
		t.Errorf("the signature of the known message is %s, want %s", got, computed)
	}
	if err := verify(headersOf(id, timestamp, computed), []byte(body), sent, secret); err != nil {
		t.Errorf("the known message with the signature computed elsewhere is refused: %v", err)
	}
}

func TestAMessageIsRefusedForTheFormOfItsHeaders(t *testing.T) {
	secret := newSecret(t, rand.Reader)
	signature := webhook.Sign(secret, messageID, messageSent, messageBody)
	set := func(name, value string) func(http.Header) {
		return func(headers http.Header) { headers.Set(name, value) }
	}
	second := func(name, value string) func(http.Header) {
		return func(headers http.Header) { headers.Add(name, value) }
	}
	without := func(name string) func(http.Header) {
		return func(headers http.Header) { headers.Del(name) }
	}
	cases := []struct {
		name   string
		change func(http.Header)
	}{
		{"no identifier", without(webhook.HeaderID)},
		{"an empty identifier", set(webhook.HeaderID, "")},
		{"the identifier twice", second(webhook.HeaderID, messageID)},
		{"an identifier with a full stop", set(webhook.HeaderID, "msg.2c7f9d")},
		{"an identifier with a space", set(webhook.HeaderID, "msg 2c7f9d")},
		{"an identifier with a tab", set(webhook.HeaderID, "msg\t2c7f9d")},
		{"an identifier with the delete character", set(webhook.HeaderID, "msg\x7f2c7f9d")},
		{"an identifier outside ASCII", set(webhook.HeaderID, "msg\x802c7f9d")},
		{"an identifier of 257 characters", set(webhook.HeaderID, strings.Repeat("a", 257))},
		{"no timestamp", without(webhook.HeaderTimestamp)},
		{"an empty timestamp", set(webhook.HeaderTimestamp, "")},
		{"the timestamp twice", second(webhook.HeaderTimestamp, timestampOf(messageSent))},
		{"a timestamp with a plus sign", set(webhook.HeaderTimestamp, "+1796724000")},
		{"a timestamp below zero", set(webhook.HeaderTimestamp, "-1796724000")},
		{"a timestamp with a fraction", set(webhook.HeaderTimestamp, "1796724000.9")},
		{"a timestamp with a space", set(webhook.HeaderTimestamp, " 1796724000")},
		{"a timestamp in words", set(webhook.HeaderTimestamp, "now")},
		{"a timestamp too large for the clock", set(webhook.HeaderTimestamp, "99999999999999999999")},
		{"no signature", without(webhook.HeaderSignature)},
		{"an empty signature", set(webhook.HeaderSignature, "")},
		{"the signature twice", second(webhook.HeaderSignature, signature)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			headers := headersOf(messageID, timestampOf(messageSent), signature)
			c.change(headers)
			if err := verify(headers, messageBody, messageSent, secret); !errors.Is(err, webhook.ErrHeaders) {
				t.Errorf("got %v, want ErrHeaders", err)
			}
		})
	}
}

func TestAnIdentifierIsAnyVisibleTextWithoutAFullStop(t *testing.T) {
	secret := newSecret(t, rand.Reader)
	for _, id := range []string{"a", identifierCharacters(), strings.Repeat("a", 256)} {
		signature := webhook.Sign(secret, id, messageSent, messageBody)
		envelope, err := webhook.ParseHeaders(headersOf(id, timestampOf(messageSent), signature))
		if err != nil {
			t.Errorf("the identifier %q is refused: %v", id, err)
			continue
		}
		if envelope.ID != id {
			t.Errorf("the envelope carries the identifier %q, want %q", envelope.ID, id)
		}
		if err := envelope.Verify(messageBody, []webhook.Secret{secret}, messageSent); err != nil {
			t.Errorf("the message with the identifier %q is refused: %v", id, err)
		}
	}
}

func TestATimestampIsSignedAsTheNumberItIs(t *testing.T) {
	// A sender signs the number, and one that writes it with zeros in front
	// sends the same moment: the official library reads it so too.
	secret := newSecret(t, rand.Reader)
	signature := webhook.Sign(secret, messageID, messageSent, messageBody)
	headers := headersOf(messageID, "000"+timestampOf(messageSent), signature)
	if err := verify(headers, messageBody, messageSent, secret); err != nil {
		t.Errorf("a timestamp with zeros in front is refused: %v", err)
	}
}

func TestOneValidSignatureInTheListIsEnough(t *testing.T) {
	secret, other := newSecret(t, rand.Reader), newSecret(t, rand.Reader)
	valid := webhook.Sign(secret, messageID, messageSent, messageBody)
	ofAnother := webhook.Sign(other, messageID, messageSent, messageBody)
	// A signature of a key pair, as the example of the specification
	// carries one after the symmetric one: 64 bytes in base64.
	ofAKeyPair := "v2a," + strings.Repeat("A", 86) + "=="
	cases := []struct {
		name       string
		signatures []string
	}{
		{"alone", []string{valid}},
		{"before a signature of a key pair", []string{valid, ofAKeyPair}},
		{"after a signature of a key pair", []string{ofAKeyPair, valid}},
		{"after a signature of the deprecated scheme", []string{"v1a," + strings.Repeat("A", 86) + "==", valid}},
		{"after the signature of another secret", []string{ofAnother, valid}},
		{"before the signature of another secret", []string{valid, ofAnother}},
		{"after two spaces", []string{"", valid}},
		{"before a space", []string{valid, ""}},
		{"after an identifier without a signature", []string{"v1", valid}},
		{"after an empty signature", []string{"v1,", valid}},
		{"after text that is not base64", []string{"v1,not,base64", ",,,", valid}},
		{"after a signature of 33 bytes", []string{"v1," + strings.Repeat("A", 44), valid}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			headers := headersOf(messageID, timestampOf(messageSent), c.signatures...)
			if err := verify(headers, messageBody, messageSent, secret); err != nil {
				t.Errorf("got %v, want the message accepted", err)
			}
		})
	}
}

func TestAMessageSignedWithEitherOfTwoSecretsIsAccepted(t *testing.T) {
	// While a secret is being replaced the old one and the new one are both
	// valid.
	old, replacement, stranger := newSecret(t, rand.Reader), newSecret(t, rand.Reader), newSecret(t, rand.Reader)
	for name, signer := range map[string]webhook.Secret{"the old secret": old, "the new secret": replacement} {
		headers := headersOf(messageID, timestampOf(messageSent), webhook.Sign(signer, messageID, messageSent, messageBody))
		if err := verify(headers, messageBody, messageSent, old, replacement); err != nil {
			t.Errorf("a message signed with %s is refused while both are valid: %v", name, err)
		}
	}
	headers := headersOf(messageID, timestampOf(messageSent), webhook.Sign(replacement, messageID, messageSent, messageBody))
	if err := verify(headers, messageBody, messageSent, old); !errors.Is(err, webhook.ErrSignature) {
		t.Errorf("a message signed with a secret that is not valid yet gave %v, want ErrSignature", err)
	}
	headers = headersOf(messageID, timestampOf(messageSent), webhook.Sign(stranger, messageID, messageSent, messageBody))
	if err := verify(headers, messageBody, messageSent, old, replacement); !errors.Is(err, webhook.ErrSignature) {
		t.Errorf("a message signed with a third secret gave %v, want ErrSignature", err)
	}
}

func TestAMessageIsRefusedWhenNoSignatureIsOfWhatArrived(t *testing.T) {
	secret, other := newSecret(t, rand.Reader), newSecret(t, rand.Reader)
	valid := webhook.Sign(secret, messageID, messageSent, messageBody)
	encoded := strings.TrimPrefix(valid, "v1,")
	// The last character before the padding holds four bits of the
	// signature and two that are not used. With one of those two set the
	// text is another and the bytes are the same.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	loose := encoded[:42] + string(alphabet[strings.IndexByte(alphabet, encoded[42])+1]) + "="
	// The 32 bytes of the signature and one more are 33, which in base64
	// are as long as the signature itself and have no padding.
	bytesOfValid, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("a signature is not base64: %v", err)
	}
	longer := base64.StdEncoding.EncodeToString(append(bytesOfValid, 0))
	later := messageSent.Add(time.Second)

	cases := []struct {
		name      string
		id        string
		timestamp string
		body      []byte
		signature string
		secrets   []webhook.Secret
	}{
		{"a body with one byte changed", messageID, timestampOf(messageSent), []byte(`{"type":"conversion.reported.v2"}`), valid, []webhook.Secret{secret}},
		{"a body with one byte more", messageID, timestampOf(messageSent), append([]byte{' '}, messageBody...), valid, []webhook.Secret{secret}},
		{"no body", messageID, timestampOf(messageSent), nil, valid, []webhook.Secret{secret}},
		{"another identifier", "msg_2c7f9e", timestampOf(messageSent), messageBody, valid, []webhook.Secret{secret}},
		{"another timestamp", messageID, timestampOf(later), messageBody, valid, []webhook.Secret{secret}},
		{"the signature of another secret", messageID, timestampOf(messageSent), messageBody, webhook.Sign(other, messageID, messageSent, messageBody), []webhook.Secret{secret}},
		{"no secret to verify with", messageID, timestampOf(messageSent), messageBody, valid, nil},
		{"only a signature of a key pair", messageID, timestampOf(messageSent), messageBody, "v2a," + strings.Repeat("A", 86) + "==", []webhook.Secret{secret}},
		{"the signature under the identifier of a key pair", messageID, timestampOf(messageSent), messageBody, "v2a," + encoded, []webhook.Secret{secret}},
		{"the signature under an identifier in capitals", messageID, timestampOf(messageSent), messageBody, "V1," + encoded, []webhook.Secret{secret}},
		{"the signature without its identifier", messageID, timestampOf(messageSent), messageBody, encoded, []webhook.Secret{secret}},
		{"the signature without its padding", messageID, timestampOf(messageSent), messageBody, "v1," + strings.TrimSuffix(encoded, "="), []webhook.Secret{secret}},
		{"the signature with more padding", messageID, timestampOf(messageSent), messageBody, valid + "=", []webhook.Secret{secret}},
		{"the signature with a line break inside", messageID, timestampOf(messageSent), messageBody, "v1," + encoded[:20] + "\n" + encoded[20:], []webhook.Secret{secret}},
		{"the signature with a line break after it", messageID, timestampOf(messageSent), messageBody, valid + "\n", []webhook.Secret{secret}},
		{"the same bytes in another text", messageID, timestampOf(messageSent), messageBody, "v1," + loose, []webhook.Secret{secret}},
		{"the signature with a byte after it", messageID, timestampOf(messageSent), messageBody, "v1," + longer, []webhook.Secret{secret}},
		{"the signature cut short", messageID, timestampOf(messageSent), messageBody, valid[:20], []webhook.Secret{secret}},
		{"the signature after a tab", messageID, timestampOf(messageSent), messageBody, "v2a,AAAA\t" + valid, []webhook.Secret{secret}},
		{"the signature after a comma", messageID, timestampOf(messageSent), messageBody, "v2a,AAAA," + valid, []webhook.Secret{secret}},
		{"a signature of 33 bytes", messageID, timestampOf(messageSent), messageBody, "v1," + strings.Repeat("A", 44), []webhook.Secret{secret}},
		{"only spaces", messageID, timestampOf(messageSent), messageBody, "  ", []webhook.Secret{secret}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			headers := headersOf(c.id, c.timestamp, c.signature)
			if err := verify(headers, c.body, messageSent, c.secrets...); !errors.Is(err, webhook.ErrSignature) {
				t.Errorf("got %v, want ErrSignature", err)
			}
		})
	}
}

func TestASignatureThatDiffersInOneBitIsRefused(t *testing.T) {
	// Every bit of the 256, one at a time: a comparison that looked at a
	// part of the signature would let some of them through.
	secret := newSecret(t, rand.Reader)
	valid, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(webhook.Sign(secret, messageID, messageSent, messageBody), "v1,"))
	if err != nil || len(valid) != 32 {
		t.Fatalf("a signature is not 32 bytes in base64: %d bytes, %v", len(valid), err)
	}
	for bit := range 8 * len(valid) {
		altered := append([]byte{}, valid...)
		altered[bit/8] ^= 1 << (bit % 8)
		headers := headersOf(messageID, timestampOf(messageSent), "v1,"+base64.StdEncoding.EncodeToString(altered))
		if err := verify(headers, messageBody, messageSent, secret); !errors.Is(err, webhook.ErrSignature) {
			t.Errorf("with bit %d of the signature changed: got %v, want ErrSignature", bit, err)
		}
	}
}

func TestTheTimestampIsCheckedEitherWayAndAfterTheSignature(t *testing.T) {
	// The rule of the plan, written here a second time on purpose: more
	// than five minutes off is refused, and five minutes are not more than
	// five minutes.
	if webhook.Tolerance != 5*time.Minute {
		t.Fatalf("the tolerance is %v, want five minutes", webhook.Tolerance)
	}
	secret, other := newSecret(t, rand.Reader), newSecret(t, rand.Reader)
	// The clock of the receiver, with a fraction of a second: a timestamp
	// has none, and the difference is counted in whole seconds.
	now := messageSent
	cases := []struct {
		name string
		sent time.Duration
		want error
	}{
		{"sent now", 0, nil},
		{"sent five minutes ago", -5 * time.Minute, nil},
		{"sent five minutes and a second ago", -5*time.Minute - time.Second, webhook.ErrTimestamp},
		{"sent an hour ago", -time.Hour, webhook.ErrTimestamp},
		{"sent five minutes from now", 5 * time.Minute, nil},
		{"sent five minutes and a second from now", 5*time.Minute + time.Second, webhook.ErrTimestamp},
		{"sent a day from now", 24 * time.Hour, webhook.ErrTimestamp},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sent := now.Add(c.sent)
			headers := headersOf(messageID, timestampOf(sent), webhook.Sign(secret, messageID, sent, messageBody))
			if err := verify(headers, messageBody, now, secret); !errors.Is(err, c.want) {
				t.Errorf("got %v, want %v", err, c.want)
			}
			// Signed by someone else, the same message is refused for its
			// signature whatever its timestamp: nothing is said about the
			// clock to who does not hold the secret.
			headers = headersOf(messageID, timestampOf(sent), webhook.Sign(other, messageID, sent, messageBody))
			if err := verify(headers, messageBody, now, secret); !errors.Is(err, webhook.ErrSignature) {
				t.Errorf("signed with another secret: got %v, want ErrSignature", err)
			}
		})
	}
}

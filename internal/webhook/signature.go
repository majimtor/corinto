package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The three headers of a message.
const (
	HeaderID        = "webhook-id"
	HeaderTimestamp = "webhook-timestamp"
	HeaderSignature = "webhook-signature"
)

const (
	// Tolerance is how far the timestamp of a message may be from the clock
	// of whoever verifies it, either way (PLAN.md section 6). The
	// specification leaves the value open; this is the one of its
	// libraries. It is counted in whole seconds, which is all a timestamp
	// has.
	Tolerance = 5 * time.Minute
	// MaxIdentifierLength is the longest identifier a message may carry.
	// The identifiers in use are a few dozen characters; the bound is on
	// what a stranger can make the receiver keep.
	MaxIdentifierLength = 256

	// symmetric is the identifier of the signatures made with a shared
	// secret, the only ones verified here. The others that the
	// specification defines are made with a key pair.
	symmetric = "v1"
	// signatureLength is that of the 32 bytes of a signature in base64.
	signatureLength = 44
)

// Why a message is refused. They are told apart because the answers are
// (PLAN.md section 6).
var (
	// ErrHeaders means that a header is missing, empty or repeated, or
	// that the identifier or the timestamp does not have its form. It says
	// nothing about who sent the message.
	ErrHeaders = errors.New("the headers of the message are missing or malformed")
	// ErrSignature means that no signature of the message was made with one
	// of the secrets over what arrived.
	ErrSignature = errors.New("no signature of the message is valid")
	// ErrTimestamp means that the message was signed with one of the
	// secrets and its timestamp is further from the clock than the
	// tolerance: a message that is late or repeated, or a clock that is
	// off.
	ErrTimestamp = errors.New("the timestamp of the message is out of tolerance")
)

// An Envelope is what the headers of a message say: its identifier, which
// stays the same however many times the message is sent, the moment this
// copy was sent and the signatures over both and the body.
type Envelope struct {
	// ID is the identifier of the message.
	ID string

	seconds    int64
	signatures [][sha256.Size]byte
}

// ParseHeaders reads the three headers of a message, and fails with
// ErrHeaders when one does not have its form.
//
// The identifier is 1 to 256 visible ASCII characters and holds no full
// stop. What is signed is the identifier, the timestamp and the body with a
// full stop between them, so an identifier with one could be cut in another
// place and the same signature would cover a different message; the
// specification tells senders not to use one. The timestamp is digits and
// nothing else. A signature that is not of a shared secret, or that is not
// 32 bytes in base64, is skipped: a list may carry signatures made for
// other receivers, and a message with none left is refused when it is
// verified, not here.
func ParseHeaders(headers http.Header) (Envelope, error) {
	id, timestamp, signatures := headers.Values(HeaderID), headers.Values(HeaderTimestamp), headers.Values(HeaderSignature)
	if len(id) != 1 || len(timestamp) != 1 || len(signatures) != 1 || signatures[0] == "" {
		return Envelope{}, ErrHeaders
	}
	if !wellFormedIdentifier(id[0]) {
		return Envelope{}, ErrHeaders
	}
	seconds, ok := parseSeconds(timestamp[0])
	if !ok {
		return Envelope{}, ErrHeaders
	}
	envelope := Envelope{ID: id[0], seconds: seconds}
	// The specification separates the signatures with one space.
	for entry := range strings.SplitSeq(signatures[0], " ") {
		identifier, encoded, found := strings.Cut(entry, ",")
		// The length is checked apart because the decoder skips line
		// breaks: without it two texts would decode to one signature.
		if !found || identifier != symmetric || len(encoded) != signatureLength {
			continue
		}
		// Text of that length decodes to 33 bytes when it has no padding,
		// so the room is for 33, and only 32 are a signature.
		var decoded [signatureLength / 4 * 3]byte
		if n, err := strictBase64.Decode(decoded[:], []byte(encoded)); err != nil || n != sha256.Size {
			continue
		}
		envelope.signatures = append(envelope.signatures, [sha256.Size]byte(decoded[:sha256.Size]))
	}
	return envelope, nil
}

// strictBase64 refuses an encoding whose unused bits are not zero, so that
// one signature has one text.
var strictBase64 = base64.StdEncoding.Strict()

// wellFormedIdentifier says whether an identifier has the form of
// ParseHeaders.
func wellFormedIdentifier(id string) bool {
	if id == "" || len(id) > MaxIdentifierLength {
		return false
	}
	for i := range len(id) {
		if c := id[i]; c <= ' ' || c > '~' || c == '.' {
			return false
		}
	}
	return true
}

// parseSeconds reads a timestamp: seconds since the epoch, in digits. A
// sign, a space or a number too large for the clock is not one.
func parseSeconds(timestamp string) (int64, bool) {
	if timestamp == "" || strings.Trim(timestamp, "0123456789") != "" {
		return 0, false
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	return seconds, err == nil
}

// Verify checks that the message was signed with one of the secrets over
// the body as it arrived, and then that its timestamp is within the
// tolerance of now. It fails with ErrSignature or with ErrTimestamp.
//
// The signature comes first, so that ErrTimestamp is only ever said of a
// message that the holder of a secret signed. More than one secret is valid
// while one is being replaced: a signature made with any of them passes.
func (e Envelope) Verify(body []byte, secrets []Secret, now time.Time) error {
	if !e.signedWithOneOf(secrets, body) {
		return ErrSignature
	}
	tolerance := int64(Tolerance / time.Second)
	if apart := now.Unix() - e.seconds; apart > tolerance || apart < -tolerance {
		return ErrTimestamp
	}
	return nil
}

// signedWithOneOf says whether one of the signatures of the envelope is the
// one that one of the secrets gives over the message.
func (e Envelope) signedWithOneOf(secrets []Secret, body []byte) bool {
	for _, secret := range secrets {
		expected := authenticationCode(secret, e.ID, e.seconds, body)
		for _, signature := range e.signatures {
			// In constant time: a comparison that stops at the first
			// byte that differs tells, by how long it takes, how much of
			// a guess is right.
			if hmac.Equal(signature[:], expected[:]) {
				return true
			}
		}
	}
	return false
}

// Sign returns the signature of a message as it travels in its header: the
// identifier of the scheme, a comma and the signature in base64. The
// identifier of the message has to have the form of ParseHeaders for the
// message to be accepted here.
func Sign(secret Secret, id string, sent time.Time, body []byte) string {
	code := authenticationCode(secret, id, sent.Unix(), body)
	return symmetric + "," + base64.StdEncoding.EncodeToString(code[:])
}

// authenticationCode is the HMAC-SHA256 of the identifier, the timestamp
// and the body, with a full stop between them, under the secret. The
// timestamp is signed as the number it is, whatever zeros its text had in
// front.
func authenticationCode(secret Secret, id string, seconds int64, body []byte) [sha256.Size]byte {
	mac := hmac.New(sha256.New, secret.key[:])
	// A hash never fails to take what it is written.
	mac.Write([]byte(id))
	mac.Write([]byte{'.'})
	mac.Write(strconv.AppendInt(nil, seconds, 10))
	mac.Write([]byte{'.'})
	mac.Write(body)
	var code [sha256.Size]byte
	mac.Sum(code[:0])
	return code
}

# 0021. Webhook signature written by hand, checked against the official library

- Status: accepted
- Date: 2026-12-08
- Deciders: the maintainer

## Context

ADR 0013 chose to write the signature of Standard Webhooks by hand,
because the official Go library had a single tag, 0.0.1, and said that a
stable release of it would replace the hand-written one. That condition
was met before the signature was written.

Facts checked on 2026-12-08. The Go module proxy lists the library,
`github.com/standard-webhooks/standard-webhooks/libraries`, at `v1.3.0`
(2026-11-17), `v1.4.0` and `v1.4.1` (2026-12-02) and `v1.4.2`
(2026-12-04). It requires no other module, and its licence is MIT. Its
code at `v1.4.2` was read:

- It checks the timestamp before the signature, against the clock of the
  system and a tolerance of five minutes that its caller cannot set. A
  second function leaves the timestamp unchecked.
- It compares each signature of the header, as text, in constant time.
- It reads the first value of each header, asks nothing of the identifier
  and takes a secret of any length above zero.

The specification still states version 1.0.0, and its text changed on
2026-11-18. Asymmetric signatures are now `v2a`, which signs the SHA-256
of the content with the identifier of the endpoint in front of it, and
`v1a` is deprecated. The symmetric scheme, `v1`, is as it was. The example
header of the specification now carries a `v1` signature and a `v2a` one
side by side.

What the reception of conversions needs around the signature (PLAN.md
section 6, `docs/delivery-semantics.md`):

- Three refusals that are told apart, with the signature checked before
  the timestamp, so that a reception refused for its timestamp is known to
  come from the holder of the secret.
- A clock that a test can move, for the test of a captured message.
- A form for the identifier. What is signed is the identifier, the
  timestamp and the body with a full stop between them, so an identifier
  that holds a full stop can be cut in another place under the same
  signature. The specification tells senders not to use one.

## Decision

The signature is written by hand on the standard library, in
`internal/webhook`, as ADR 0013 decided. The official library is a
dependency of the tests alone, where it is the arbiter: what this code
signs it has to verify, what it signs has to be verified here, both over
generated messages, and a fuzz test fails when this code accepts a message
that it refuses. `make lint` fails when a file that is not a test imports
it.

A signature under an identifier other than `v1` is skipped, so a header
that carries both kinds is verified by its `v1`.

This record supersedes the condition of ADR 0013 on the official Go
library. Everything else in ADR 0013 stands.

## Alternatives considered

- The official library in the binary, with its own verification. No code
  of the project next to a secret. The test of a captured message could
  not move the clock, a reception with an old timestamp would be refused
  for it whoever sent it, and the identifier would have no form.
- The official library in the binary, for the signature alone. Its second
  function would be called, with the headers checked before it and the
  timestamp after. It would be left with the HMAC and its comparison,
  about ten lines, for a dependency of what ships that published three
  versions between 2026-12-02 and 2026-12-04.
- Test vectors copied from the tests of the library, without the library.
  No dependency at all. They are a few fixed cases, and theirs carry a
  secret written out, which the rules on secrets keep out of the
  repository even as an example.

## Consequences

- Positive: ADR 0013 accepted that a hand-written implementation has to be
  kept correct by its tests. The reference now decides in them, on every
  run and over messages that the author of this code did not choose, and
  an update of the library that changes what it accepts fails a test.
- Negative: one module more in `go.mod`, which the dependency bot keeps up
  to date; tests that depend on a library three weeks into its first
  stable versions; about 140 lines of code of the project's own around a
  secret.
- Strongest argument against: this record sets aside the condition its
  predecessor wrote for itself, the first time it was met, which reads
  like a preference for code of one's own. The answer is what was read in
  the library, listed above, and that the library still says whether this
  code is right.

## Reopen when

The official library takes the clock from its caller and checks the
signature before the timestamp; or asymmetric signatures enter (ADR 0013),
which would not be written by hand.

## Links

ADR 0013, ADR 0016. PLAN.md section 6. `docs/delivery-semantics.md`.
Standard Webhooks specification and its Go library at `v1.4.2`
(github.com/standard-webhooks/standard-webhooks); the Go module proxy
(proxy.golang.org); consulted 2026-12-08.

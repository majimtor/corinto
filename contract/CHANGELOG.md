# Contract changelog

Changes to the contracts in this directory, newest first. A change that
`oasdiff breaking` reports is marked as breaking: its entry begins with
`**Breaking.**`. `make contract` compares the contract with the one of the
last release, and fails on a breaking change when no entry added since
that release carries the mark. An entry waits under `Unreleased` until a
release, and then moves under its version: `make contract` fails while the
entries of the last release are still under `Unreleased`.

## Unreleased

- `deleteLink` says what becomes of the figures of a link: nobody reads
  them once it is deleted, and they are erased within a day. No operation
  changes what it takes or answers.
- `listWebhookReceipts` (`GET /v1/webhook-sources/{id}/receipts`): the
  receipts of a source, the latest first, a page at a time. A receipt has
  when a message came, its `webhook-id`, its size, what became of it and
  why, and what an accepted one reported. It asks for `webhooks:read`.
- `getWebhookSourceReceptions`
  (`GET /v1/webhook-sources/{id}/receptions`): what became of the
  messages sent to a source on each of its last days, 7 unless asked and
  30 at the most, the ones refused before their body was read among them.
  It asks for `webhooks:read`.
- `deleteWebhookSource` says what it has done since the receipts exist:
  the receipts and the counts of a source go with it, and the conversions
  it reported stay.
- `getLinkMetricsConversions` (`GET /v1/links/{id}/metrics/conversions`):
  the conversions reported for a link over a period of whole days, in all
  and by kind, with `limit` kinds named and the rest added up in `other`.
  It asks for `metrics:read`.
- A point of `getLinkMetricsSeries` that is a day has
  `reported_conversions`. A point that is an hour does not.
- A link keeps 20 kinds of conversion for a day, and counts the
  conversions of the others under `(other)`. The schema of
  `conversion.reported.v1` says so where it describes `kind`; what it
  takes does not change.
- `receiveConversion` (`POST /v1/receptions/{source_id}`): a webhook
  source reports a conversion in a message of Standard Webhooks that it
  signs. No key opens it, and its headers `webhook-id`,
  `webhook-timestamp` and `webhook-signature` are parameters of the
  operation. `202` for a message that is accepted and `200` for one
  under an identifier that was accepted before, both without a body. Its
  body may have 64 kB, and the operation states its own limits.
- The event a source reports, `conversion.reported.v1`, has its schema in
  a file of its own, `schemas/webhooks/conversion.reported.v1.json`, in
  JSON Schema 2020-12. The document refers to it, and
  `getConversionReportedSchema`
  (`GET /v1/schemas/webhooks/conversion.reported.v1.json`) serves it
  where the reference resolves to.
- Four values of `code`, for a message that is refused:
  `webhook_headers_invalid` (`400`), `signature_invalid` and
  `timestamp_out_of_tolerance` (`401`) and `payload_invalid` (`422`). Two
  values of the `code` of an entry of `errors`, for when a conversion
  occurred: `in_the_future` and `too_old`.
- A webhook source has `reception_path`: the path its messages are posted
  to.
- `make contract` takes the released contract as a directory, with the
  schemas its document refers to. It no longer reports a value added to
  an enumeration of a response, which this contract has always asked its
  clients to tolerate (`contract/breaking.levels`).
- The webhook source, and its six operations: `createWebhookSource`
  (`POST /v1/webhook-sources`), `listWebhookSources`
  (`GET /v1/webhook-sources`), `getWebhookSource` and
  `deleteWebhookSource` (`GET` and `DELETE /v1/webhook-sources/{id}`),
  `disableWebhookSource` and `enableWebhookSource`
  (`POST /v1/webhook-sources/{id}/disable` and `/enable`). The ones that
  read ask for `webhooks:read` and the others for `webhooks:write`, two
  scopes the contract already had.
- The secret of a source is in the response of `createWebhookSource` and
  in no other: `secret`, with `Cache-Control: no-store` stated on that
  response.
- `quota_exceeded` is also the answer of `createWebhookSource` in a
  workspace that holds as many sources as its quota allows. No new value
  of `code`.

## 0.2.0 (2026-12-03)

- The API is every path under `/v1/`, and the contract says so. A path
  outside it used to be answered `404` as Problem Details; the host now
  serves the panel there, as pages for a browser. No operation changes.
- The values of a breakdown by `device` and by `browser` are in the
  contract: the schemas `Device` and `Browser` list them, and the
  description of a value names them. They are the values the API already
  returned.

## 0.1.0 (2026-11-20)

- `info.version` is the version of the release the document belongs to,
  and the release tool writes it. It is `0.0.0` in a document that no
  release holds yet.
- `getIngestionStatus` (`GET /v1/ingestion`), which asks for
  `metrics:read`: for each of the last days of the workspace, what was
  served, accepted, lost, processed, pending and dead-lettered, with how
  far the events are processed and when the retention job last finished.
- The metrics of a link, in three operations that ask for `metrics:read`:
  `getLinkMetricsSummary`, `getLinkMetricsSeries` and
  `getLinkMetricsBreakdown` (`GET /v1/links/{id}/metrics/summary`,
  `/series` and `/breakdown`). Each takes a period, `from` and `to`, and
  answers with how far the figures reach (`processed_through`), whether
  they are of generated traffic (`synthetic`) and the versions of the
  rules of the period (`rule_versions`).
- Three more values of `code` in an entry of `errors`, for a period:
  `not_aligned`, `not_after_from` and `period_too_long`.
- The first two operations, neither of which needs a key: `getHealth`
  (`GET /v1/health`) and `getContract` (`GET /v1/openapi.yaml`).
- `code` in an error is an enumeration, with its first five values:
  `invalid_request`, `not_found`, `method_not_allowed`, `payload_too_large`
  and `internal_error`. `type` is always `about:blank`.
- Every response carries `X-Request-Id`.
- `getKey` (`GET /v1/key`), the first operation that needs a key: it says
  which key the request was made with.
- Four more values of `code`: `unauthenticated` (`401`, with
  `WWW-Authenticate`), `forbidden` (`403`), `rate_limited` (`429`, with
  `Retry-After`) and `unavailable` (`503`).
- The limits of a key and of an address without a valid key, in the
  description of the document.
- The link, and its first three operations: `createLink`
  (`POST /v1/links`), `getLink` (`GET /v1/links/{id}`) and `listLinks`
  (`GET /v1/links`, paged with `limit` and an opaque `cursor`).
- An entry of `errors` says where the rejected value was sent (`in`), which
  one it is (`field`) and why (`code`, an enumeration with its first
  nineteen values).
- Three more values of `code` in an error: `unsupported_media_type`
  (`415`), and `alias_taken` and `quota_exceeded` (`409`).
- The other four operations of a link: `updateLink` (`PATCH
  /v1/links/{id}`, a JSON Merge Patch sent as
  `application/merge-patch+json`), `disableLink` and `enableLink` (`POST
  /v1/links/{id}/disable` and `/enable`) and `deleteLink` (`DELETE
  /v1/links/{id}`).
- `link_blocked` (`409`), for a change to a link the operator blocked.
- The redirect contract, in `redirect.md`: it was a table of `PLAN.md`
  section 3 until now. New with it: the `Host` of a request plays no part,
  and what the root and `/.well-known/security.txt` answer.
- The rate limit of the redirect: what counts as one client, that every
  request counts, and the unit of `Retry-After`.
- The skeleton of the management API: OpenAPI 3.1, the API key scheme and
  the shape of errors. No operations yet.

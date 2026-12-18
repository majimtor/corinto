# Delivery semantics

What happens to an access event between the response that owes it and the
aggregate that counts it, what happens to a conversion between the request
that reports it and the aggregate that counts it, and what happens when a
part of either path fails.
This document is the only source of these statements (ADR 0005). It is
written before the code of the slice that implements it: each statement
names the test that checks it or says that it is a declared limit, and
until that slice closes a name may point at a test that is not written yet.
S1 is closed: every test named here for access events exists. The section
on conversions belongs to S3, which is open: its tests are not written
yet.

The redirect always answers; when something fails, analytics give way.

## Terms

- **Served**: a response that owes an event. A redirect and the 404 of an
  inactive link owe one; no other response does (`contract/redirect.md`).
- **Accepted**: an event inserted in the inbox table. Acceptance is the
  first moment the event is durable.
- **Lost**: served and never accepted.
- **Processed**: an accepted event that has been added to the aggregates.
- **Pending**: accepted and waiting, for its first attempt or a later one.
- **Dead-lettered**: accepted, failed on every attempt, and set aside with
  its reason.

## Statements

1. **The response never waits for the event.** The handler hands the event
   to a buffer in memory and answers; it performs no input or output for
   the event.
   Test: `TestTheResponseDoesNotWaitForTheEvent` in `internal/redirect`,
   which answers while the writer behind the buffer is blocked.

2. **The first hop is at most once.** Events wait in a bounded buffer of
   50,000 and are inserted into the inbox in batches, every second or every
   500 events, whichever comes first. A batch that the database does not
   accept stays in the buffer and is tried again at the next flush. A
   batch that the database refuses for what it holds, not because it is
   away, is inserted event by event, and an event refused on its own is
   dropped: it is lost, and counted as such. The insert ignores conflicts
   on the event identifier, so a batch written twice leaves one row per
   event.
   Tests: `TestTheBufferFlushesByCountAndByInterval` in `internal/ingest`;
   `TestABatchInsertedTwiceLeavesOneRowPerEvent` in `internal/ingest`,
   against PostgreSQL.

3. **A full buffer drops the new event, and the loss is counted.** The
   event that does not fit is dropped; the ones already waiting are kept.
   Loss is not estimated. It is the difference between two counts that do
   not share a path: the responses served, counted by the handler, and the
   events accepted, counted by the insert.
   Tests: `TestAFullBufferDropsTheNewEventAndCountsIt` in
   `internal/ingest`; `TestConcurrentWritersLoseNoEventThatFits` in
   `internal/ingest`, under the race detector.

4. **From acceptance on, delivery is at least once, and each accepted
   event counts exactly once.** The `worker` process takes pending events
   in batches of 500 with `FOR UPDATE SKIP LOCKED`. Adding a batch to the
   aggregates and marking it as processed happen in one transaction, so
   both happen or neither does. A consumer that stops before the commit
   leaves its batch pending for another one.
   Tests: `TestSeveralConsumersCountEachEventOnce` and
   `TestAggregateUpsertsInKeyOrderDoNotDeadlock` in `internal/rollup`,
   against PostgreSQL; the failure tests `TestAConsumerStoppedMidBatch` and
   `TestADuplicatedEvent` in `cmd/corinto`.

5. **An event that keeps failing is dead-lettered, never dropped.** An
   event has five attempts. After a failed attempt it waits 1 second, then
   5 seconds, 30 seconds and 2 minutes; after the fifth failure it moves to
   the dead-letter table with the reason of the last one. The operator can
   send a dead-lettered event back to the inbox, which gives it five
   attempts again. When a batch fails, its events are tried one by one, so
   one bad event does not hold the others back and only its own failures
   count as attempts. A failure is an answer of the database that it does
   not take the event. A database that is away, a deadlock or a batch that
   ran out of time are not: the event is tried again, with no attempt
   less.
   Tests: `TestAnEventThatExhaustsItsAttemptsIsDeadLettered`,
   `TestOneBadEventDoesNotHoldItsBatch` and
   `TestADeadLetteredEventCanBeReprocessed` in `internal/rollup`, against
   PostgreSQL.

6. **Order between events is not required.** Aggregates are sums, so any
   order of processing gives the same result.
   Test: `TestSeveralConsumersCountEachEventOnce`, which compares the
   aggregates with the events whatever order the consumers took them in.

7. **Metrics are eventually consistent, and every response says how far
   they reach.** A metrics response carries the instant up to which every
   accepted event has been processed or dead-lettered: the acceptance time
   of the oldest pending event, or the time of the response when none is
   pending. The instant is of the whole inbox, not of a workspace or a
   link, and it is read before the figures, so the figures hold at least
   what it says. It refers to acceptance, not to the access. An event
   still in the buffer of `redirect`, or in an insert that has not ended,
   is not accepted yet, so it can belong to an hour the response already
   covers; while the database accepts writes that gap is at most one flush
   interval.
   Tests: `TestMetricsSayThroughWhenTheyAreProcessed` and
   `TestTheFiguresOfAnAnswerHoldWhatItSaysTheyReach` in `internal/api`,
   against PostgreSQL.

## Reconciliation

Two equalities hold for every UTC day, counted by the day of the access,
and the ingestion-status operation of the API returns their terms:

- served = accepted + lost
- accepted = processed + pending + dead-lettered

Served is counted in the memory of `redirect` and written to the database
at each flush, apart from the events, so that a batch that fails does not
take the count with it. Lost is never stored: it is always the difference.
Events still waiting in the buffer are part of that difference until they
are accepted, so the lost count of a period settles once the buffer of
that period has been written.

The terms of a day are counts, kept as long as its aggregates (PLAN.md
section 5): they still add up when the events of that day have been
deleted. An event that still waits is never deleted, so what a day shows as
pending is there.
Test: `TestTheReconciliationAddsUp` in `internal/ingest`, against
PostgreSQL, which drops events on purpose and reads both equalities.

The operation returns the terms of one workspace, read at one moment: the
second equality holds in every answer, also while events are being
processed. The events that wait are counted in the inbox, not worked out
from the other terms, which is what makes the equality worth reading. Lost
is the difference of the first, and is never shown below zero.
Test: `TestTheIngestionStatusAddsUpWhileEventsAreProcessed` in
`internal/api`, against PostgreSQL.

## When something fails

| What fails | What happens | Where it shows | Checked by |
| --- | --- | --- | --- |
| The database is down | Redirects continue from the replica. Events wait in the buffer; once it is full, new ones are dropped and counted when the database returns. The API answers `503` | Age of the replica; lost count | `TestTheDatabaseAbsent` in `cmd/corinto`; the full buffer, by statement 3 |
| `worker` is stopped | Accepted events stay pending. Nothing is lost | Pending count; the instant of statement 7 stops advancing | `TestAConsumerStoppedMidBatch` in `cmd/corinto` |
| `worker` hangs in the middle of a batch | The database ends its transaction after 30 seconds without a statement. Its events are pending, and the rows it held are free for the others | Pending count | `TestTheDatabaseEndsTheTransactionOfAConsumerThatHangs` in `internal/rollup` |
| The buffer is full | The new event is dropped and counted | Lost count | Statement 3 |
| The inbox refuses an event | It is dropped; the rest of its batch is accepted | Lost count; an error in the log | `TestOneRefusedEventDoesNotHoldItsBatch` in `internal/ingest` |
| `redirect` crashes | The events in its memory are lost and not counted, together with the served count not yet written | Nowhere: see the declared limits | None |
| A batch is retried, or an event arrives twice | The second copy is ignored by its identifier | Nothing to show | `TestADuplicatedEvent` in `cmd/corinto` |
| An event cannot be processed | It is retried, then dead-lettered with its reason | Dead-letter count | Statement 5 |

How `redirect` keeps resolving links while the database is down, and what
it does when the database is absent at start, is in PLAN.md section 3.

## Declared limits

- **Loss on a crash is not counted.** A `redirect` process that dies
  without flushing loses what it held in memory: at most one flush
  interval of events while the database was accepting them, and up to the
  whole buffer, 50,000 events, if the database was down. The served count
  of that same period dies with it, so the reconciliation does not show
  the loss. A clean stop flushes first, for at most 3 seconds: what the
  database has not taken by then is lost like the rest. ADR 0005 names
  what would remove this limit.
- **A served count can be written twice.** If the database commits the
  counts of a flush and its answer is lost, they are written again with
  the next one, and that day shows more served, and so more lost, than
  there was. The error is towards declaring loss. The accepted count
  cannot be written twice: the insert that counts it ignores an event that
  is already there.
- **A dead letter can be sent back only while it is kept.** A
  dead-lettered event is a raw event, and is deleted when its time is up,
  counted from the moment it was set aside (PLAN.md section 5). After that
  it cannot be processed. It stays counted as dead-lettered.
- **The dead letter of a demo workspace did not fail.** Nothing in the
  schema refuses an event that a consumer writes, so no event of the seed
  can use up its attempts. The seed sets one aside itself, counted as any
  other, so that the reconciliation of a demo workspace has one to show.
  Its reason names a constraint, `seed_example`, that exists nowhere. Sent
  back to the inbox, it is processed.
  Test: `TestAnEventOfADemoWorkspaceIsSetAsideAndTheReconciliationAddsUp`
  in `internal/ingest`.
- **Exactly once ends at the aggregates.** The guarantee of statement 4
  rests on one PostgreSQL transaction. Nothing outside the database is
  told about an event in S1; when something is, that step has its own
  statement here.
- **An outage longer than the buffer loses events.** The buffer holds
  about 69 minutes of the average design volume of PLAN.md section 15, and
  under three minutes of its burst.
- **Time is the server's.** An event carries the time of the process that
  served it. Two processes with different clocks can place events of the
  same instant in different hours.

## Parameters

| Parameter | Value |
| --- | --- |
| Buffer | 50,000 events |
| Flush | Every second, or every 500 events |
| Last flush when the process stops | At most 3 seconds |
| Consumer batch | 500 events |
| Consumer poll | Every second, and at once after a whole batch |
| Attempts per event | 5 |
| Waits between attempts | 1 s, 5 s, 30 s, 2 min |
| Idle transaction of a consumer | Ended after 30 seconds |

## Conversions

A conversion does not take the path above. A source reports it in a
request that it signs (PLAN.md section 6), and the `api` process counts it
while it answers: there is no buffer and no queue between the request and
the aggregate, and `worker` plays no part. The tolerance of the timestamp,
how long an identifier is remembered, the size of a body and the limit of
a source are in PLAN.md sections 6 and 9, their only source.

### Terms of a conversion

- **Reception**: a request to the endpoint of a source, whatever becomes
  of it.
- **Refused**: a reception answered with an error. Nothing of it is
  counted.
- **Accepted**: a reception with a valid signature, a timestamp within the
  tolerance and a valid payload, under an identifier that its source has
  not used in an accepted reception. Acceptance is the moment the
  conversion is durable and, unless it is not attributed, counted.
- **Duplicate**: a reception that would be accepted but for its
  identifier, which its source has used in an accepted reception.
- **Not attributed**: accepted, and naming a link that the workspace of
  the source does not have, or one that is deleted. It counts for no link.
- **Receipt**: the record of a reception: when it came, to which source,
  under which identifier, its size, what became of it and why. The receipt
  of an accepted reception also keeps what it reported: the link, the
  kind, the day and the count. No receipt keeps the body of a refused
  reception, or a signature.

A reception that is refused before its body is read leaves no receipt and
adds one to a count of its day: one to a source that does not exist or is
disabled, one whose body is over the limit, and one to a source that is
over its limit. The counts are taken in the memory of `api` and written
once a second. One reception is refused and not counted: the one from an
address that has asked too often for sources that do not exist. Its
address is refused before anything says which source it was for.

### Statements about conversions

They carry a letter before their number, so that a statement has one name
in the whole document.

**C1. A conversion is accepted and counted in one transaction.** The
reception writes its receipt and adds the conversion to the aggregate of
its link, day and kind in one transaction, and answers `202` after the
commit: both are there or neither is. Nothing waits to be processed, so
nothing is pending and nothing is tried again on this side. A queue
between the two would have one failure to handle, a link that the
workspace does not have, and no later attempt repairs that one. The answer
says that the conversion was accepted and no more, so a queue can be put
behind it with no change for a sender.
Test: `TestAReceptionThatCannotBeCountedLeavesNoReceipt` in
`internal/webhook`, against PostgreSQL, which makes the aggregate refuse a
conversion and finds neither.

**C2. Each conversion counts once, however many times it is sent.** A
sender delivers at least once: it sends a message again, under the same
identifier, until it is answered `2xx`. The pair of source and identifier
is unique among accepted receptions, by a constraint of the database. A
duplicate is answered `200` and counts nothing, also when it arrives while
the first copy is being accepted: one of the two waits for the other, and
is the duplicate.
Tests: `TestADuplicateIsAnsweredAndCountsNothing` and
`TestTwoReceptionsWithOneIdentifierAtOnceCountOnce` in `internal/webhook`,
against PostgreSQL.

**C3. A captured message cannot be counted again.** A message whose
timestamp is further from the clock of the server than the tolerance is
refused. Within the tolerance its identifier is still remembered, for far
longer than the tolerance lasts, so a copy of it is a duplicate. The
signature covers the identifier and the timestamp together with the body,
so neither can be changed to pass. The signature is checked before the
timestamp: a reception refused for its timestamp was signed with the
secret of its source, and is a late message or a clock that is off, not a
stranger.
Test: `TestACapturedMessageIsADuplicateAndThenRefused` in
`internal/webhook`, against PostgreSQL, with a clock that the test moves.

**C4. A refused reception counts nothing and takes no identifier.** A
reception refused for its headers, its signature, its timestamp or its
payload leaves a receipt with the reason, and its identifier stays free.
Someone without the secret cannot use up the identifier of a message that
has not arrived yet, and have the message taken for a duplicate when it
does.
Test: `TestARefusedReceptionDoesNotTakeItsIdentifier` in
`internal/webhook`, against PostgreSQL.

**C5. A conversion that names no link of its workspace is accepted and
counts for none.** It is answered `202` like any other, and its receipt
says that it was not attributed. Sending it again would change nothing,
and an error would make its sender do just that. A link of another
workspace is no different from one that does not exist.
Test: `TestAConversionForALinkTheWorkspaceLacksIsNotAttributed` in
`internal/webhook`, against PostgreSQL.

### Reconciliation of conversions

The conversions of a link that is not deleted, on a day and for each kind,
are the sum of the counts of the receipts attributed to it for that day and
kind, for as long as those receipts are kept, which is as long as their
identifiers are remembered. The day is the one the conversion occurred on,
in UTC, as its source says. The receipts of a source divide into accepted,
duplicate and refused, and the accepted into attributed and not attributed.

A link keeps 20 kinds for a day (PLAN.md section 5). The conversions of a
kind that comes after them are counted under `(other)`, and their receipts
keep the kind that was reported: for those kinds the sum above holds of
`(other)` and of their receipts together, and for the link and the day as a
whole it holds as it did.
Tests: `TestTheConversionsAddUpToTheirReceipts` and
`TestAKindPastTheOnesALinkKeepsForADayIsCountedWithTheOthers` in
`internal/webhook`, against PostgreSQL.

### When a reception fails

| What fails | What happens | Where it shows | Checked by |
| --- | --- | --- | --- |
| The database is down | The reception is answered `503` and nothing is accepted. The sender sends the message again, and it counts once | The log of the sender; an error in the log of `api`. No receipt can be written | `TestAReceptionWithoutTheDatabaseCountsOnceWhenSentAgain` in `cmd/corinto` |
| The answer to an accepted reception does not reach the sender | The sender sends the message again, and that one is a duplicate | The receipt of a duplicate | Statement C2 |
| `api` stops in the middle of a reception | Its transaction ends without a commit: no receipt and no count. The sender sends the message again | Nowhere | Statement C1 |
| The clock of the sender, or of the server, is off by more than the tolerance | The receptions are refused for their timestamp | Receipts with that reason | Statement C3 |
| A source is sent more than its limit | The receptions over it are answered `429` with `Retry-After` and leave no receipt | The count of the day | `TestReceptionsOverTheLimitOfASourceAreOnlyCounted` in `internal/api` |
| A sender keeps reporting to a source that was deleted | Its receptions are answered `404`. After ten in a minute its address is refused for the rest of that minute, `429` with `Retry-After`, at the endpoint of every source: the messages it sends to the sources that exist wait with the rest, and it sends them again | The count of the day, for the receptions answered `404`; the log of `api`, for the ones answered `429` | `TestAnAddressThatAsksForSourcesThatDoNotExistIsRefused` in `internal/api` |
| The secret of a source does not open under the key of the process | The reception is answered `500` and nothing is accepted. The key of the installation is not the one its sources were sealed under (PLAN.md section 6), and no message is verified until it is, or until the source is created again | An error in the log of `api`, which names the source | `TestASecretThatDoesNotOpenIsAFailureOfTheServer` in `internal/api` |
| `worker` is stopped | Nothing: a conversion does not pass through it | Nothing to show | None |

### Declared limits of conversions

- **A conversion is what its source says.** Nothing here checks that it
  happened, that it followed a click, or when. The day it is counted on is
  the one its source gives, within the bounds of PLAN.md section 6. The
  clock of the server decides only whether a message is within the
  tolerance.
- **What is not sent again is not counted.** A reception answered `503` or
  `429` that its sender gives up on is a conversion that was never here.
  Unlike an access, nothing on this side knows that it was owed, so there
  is no count of lost conversions.
- **Once, only while the identifier is remembered.** A message sent again
  under the same identifier after its receipt is deleted, with a new
  timestamp and signature, is accepted and counted again.
- **The limit of a source counts every request to its endpoint, signed or
  not.** That bounds what someone without the secret can make this side
  verify and write. It also lets someone who knows the address of a source
  use up its minute: the genuine receptions of that minute are answered
  `429`, and their sender sends them again.
- **The limits are of each process.** The limit of a source and the one
  of an address are counted in the memory of the `api` process that takes
  the request, like the ones of the keys. With more than one `api` process
  each allows as much, and a process that starts again has forgotten what
  it had counted.
- **A second of the counts can be lost.** The counts of what is refused
  before its body is read are written once a second, and once more when
  `api` stops, for at most 3 seconds. A process that is killed loses the
  ones it had not written, and so does one that stops while the database
  is down. A receipt and a conversion are never kept this way: the
  reception that answers `202` has written them.
- **The figures of a link can reach two different instants.** Its
  conversions are counted when they are accepted, and its clicks when
  `worker` processes their events (statement 7). A ratio of the two holds
  every conversion accepted so far over the clicks processed so far.
- **Deleting a link deletes its conversions, within a day.** The daily job
  that deletes what has been kept for its time erases the figures of the
  links that were deleted, their conversions among them (PLAN.md section
  5). Until it runs they are kept, and nothing reads them: the API answers
  `404` for a deleted link. A conversion reported for the link afterwards
  is not attributed (statement C5). The receipts of the messages that
  reported them are kept for their own time, which is why the
  reconciliation is of the links that are not deleted.

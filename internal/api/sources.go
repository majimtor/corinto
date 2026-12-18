package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/majimtor/corinto/internal/webhook"
)

// sources serves the operations on webhook sources. Every one of them acts
// in the workspace of the key of the request, and in no other.
type sources struct {
	store *webhook.Sources
	// received reads what the sources were sent.
	received *webhook.Receipts
}

// shownSource is a source as the contract shows it: everything a workspace
// reads of it, which is everything but its secret.
type shownSource struct {
	ID    string              `json:"id"`
	Name  string              `json:"name"`
	State webhook.SourceState `json:"state"`
	// ReceptionPath is where the source posts its messages. It is a path
	// and not an address: the server does not know the name it is reached
	// by.
	ReceptionPath string    `json:"reception_path"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// showSource writes a source as the contract shows it. Times are given in
// UTC, whatever zone the database connection answers in.
func showSource(stored webhook.Source) shownSource {
	return shownSource{
		ID: stored.ID, Name: stored.Name, State: stored.State, ReceptionPath: receptionPath(stored.ID),
		CreatedAt: stored.CreatedAt.UTC(), UpdatedAt: stored.UpdatedAt.UTC(),
	}
}

func (s sources) create(w http.ResponseWriter, r *http.Request) {
	var sent struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
		// The contract let the body through and it still cannot be read.
		writeRejected(w, rejection{In: inBody, Field: "", Code: ReasonInvalid})
		return
	}
	created, secret, err := s.store.Create(r.Context(), principalOf(r.Context()).WorkspaceID, sent.Name)
	if err != nil {
		refuse(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/webhook-sources/"+created.ID)
	// The one response that carries a secret: it is written here and kept
	// nowhere, and what is stored of it no operation of a workspace reads.
	writeJSON(w, http.StatusCreated, struct {
		shownSource
		Secret string `json:"secret"`
	}{showSource(created), secret.Text()})
}

func (s sources) list(w http.ResponseWriter, r *http.Request) {
	found, err := s.store.List(r.Context(), principalOf(r.Context()).WorkspaceID)
	if err != nil {
		refuse(w, r, err)
		return
	}
	// A workspace without sources has an empty list, never a null.
	list := struct {
		Items []shownSource `json:"items"`
	}{Items: make([]shownSource, len(found))}
	for i, stored := range found {
		list.Items[i] = showSource(stored)
	}
	writeJSON(w, http.StatusOK, list)
}

func (s sources) get(w http.ResponseWriter, r *http.Request) {
	found, err := s.store.Get(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id"))
	if err != nil {
		refuse(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, showSource(found))
}

func (s sources) disable(w http.ResponseWriter, r *http.Request) {
	s.switched(w, r, s.store.Disable)
}

func (s sources) enable(w http.ResponseWriter, r *http.Request) {
	s.switched(w, r, s.store.Enable)
}

// switched answers the two operations that move a source between its
// states.
func (s sources) switched(
	w http.ResponseWriter, r *http.Request,
	move func(ctx context.Context, workspaceID, id string) (webhook.Source, error),
) {
	moved, err := move(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id"))
	if err != nil {
		refuse(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, showSource(moved))
}

func (s sources) delete(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Delete(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id")); err != nil {
		refuse(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// shownReceipt is a receipt as the contract shows it. What an accepted
// message reported is there for an accepted one and null for any other,
// and so is the reason for a refused one.
type shownReceipt struct {
	ID         string          `json:"id"`
	ReceivedAt time.Time       `json:"received_at"`
	MessageID  *string         `json:"message_id"`
	BodyBytes  int             `json:"body_bytes"`
	Outcome    webhook.Outcome `json:"outcome"`
	Reason     *webhook.Reason `json:"reason"`
	Conversion *shownReported  `json:"conversion"`
}

type shownReported struct {
	LinkID     string `json:"link_id"`
	Kind       string `json:"kind"`
	Day        string `json:"day"`
	Count      int    `json:"count"`
	Attributed bool   `json:"attributed"`
}

func showReceipt(kept webhook.Receipt) shownReceipt {
	shown := shownReceipt{ID: kept.ID, ReceivedAt: kept.ReceivedAt.UTC(), BodyBytes: kept.BodyBytes, Outcome: kept.Outcome}
	if kept.MessageID != "" {
		shown.MessageID = &kept.MessageID
	}
	if kept.Reason != "" {
		shown.Reason = &kept.Reason
	}
	if reported := kept.Reported; reported != nil {
		shown.Conversion = &shownReported{
			LinkID: reported.LinkID, Kind: reported.Kind, Day: reported.Day.Format(time.DateOnly),
			Count: reported.Count, Attributed: reported.Attributed,
		}
	}
	return shown
}

func (s sources) receipts(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	// The validation of the contract has checked the limit and written the
	// default in its place when none was sent.
	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil {
		writeRejected(w, rejection{In: inQuery, Field: "limit", Code: ReasonInvalid})
		return
	}
	before, valid := position(query.Get("cursor"))
	if !valid {
		writeRejected(w, rejection{In: inQuery, Field: "cursor", Code: ReasonInvalid})
		return
	}
	found, more, err := s.received.List(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id"), before, limit)
	if errors.Is(err, webhook.ErrReceiptsPage) {
		// A cursor that reads as text and is not a position.
		writeRejected(w, rejection{In: inQuery, Field: "cursor", Code: ReasonInvalid})
		return
	}
	if err != nil {
		refuse(w, r, err)
		return
	}
	// A source without receipts has an empty list, never a null.
	page := struct {
		Items      []shownReceipt `json:"items"`
		NextCursor *string        `json:"next_cursor"`
	}{Items: make([]shownReceipt, len(found))}
	for i, kept := range found {
		page.Items[i] = showReceipt(kept)
	}
	if more {
		next := cursor(found[len(found)-1].ID)
		page.NextCursor = &next
	}
	writeJSON(w, http.StatusOK, page)
}

func (s sources) receptions(w http.ResponseWriter, r *http.Request) {
	// The validation of the contract has checked the number of days and
	// written the default in its place when none was sent.
	days, err := strconv.Atoi(r.URL.Query().Get("days"))
	if err != nil {
		writeRejected(w, rejection{In: inQuery, Field: "days", Code: ReasonInvalid})
		return
	}
	counted, err := s.received.Days(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id"), days)
	if err != nil {
		refuse(w, r, err)
		return
	}
	// Every reason is there, with zero when nothing was refused for it:
	// whoever reads a day does not have to know which may be missing.
	type shownRefused struct {
		Headers   int64 `json:"webhook_headers_invalid"`
		Signature int64 `json:"signature_invalid"`
		Timestamp int64 `json:"timestamp_out_of_tolerance"`
		Payload   int64 `json:"payload_invalid"`
	}
	type shownUnread struct {
		Disabled    int64 `json:"source_disabled"`
		TooLarge    int64 `json:"body_too_large"`
		RateLimited int64 `json:"rate_limited"`
	}
	type shownDay struct {
		Day           string       `json:"day"`
		Accepted      int64        `json:"accepted"`
		NotAttributed int64        `json:"not_attributed"`
		Duplicate     int64        `json:"duplicate"`
		Refused       shownRefused `json:"refused"`
		RefusedUnread shownUnread  `json:"refused_unread"`
	}
	shown := struct {
		Days []shownDay `json:"days"`
	}{make([]shownDay, len(counted))}
	for n, day := range counted {
		shown.Days[n] = shownDay{
			Day: day.Day.Format(time.DateOnly), Accepted: day.Accepted, NotAttributed: day.NotAttributed, Duplicate: day.Duplicate,
			Refused: shownRefused{
				Headers: day.Refused[webhook.ReasonHeaders], Signature: day.Refused[webhook.ReasonSignature],
				Timestamp: day.Refused[webhook.ReasonTimestamp], Payload: day.Refused[webhook.ReasonPayload],
			},
			RefusedUnread: shownUnread{
				Disabled: day.Unread[webhook.UnreadSourceDisabled], TooLarge: day.Unread[webhook.UnreadBodyTooLarge],
				RateLimited: day.Unread[webhook.UnreadRateLimited],
			},
		}
	}
	writeJSON(w, http.StatusOK, shown)
}
